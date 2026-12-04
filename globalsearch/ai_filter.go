package globalsearch

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/crmstore"
	"stonesuite-backend/query"
)

// AIFilterMaxRows caps how many rows an AIFilterFunc returns; past it `more`
// is true and the caller answers "more than N" instead of a wrong number.
const AIFilterMaxRows = 500

// AIFilter date selectors.
const (
	AIFilterDateCreated = "created"
	AIFilterDateDue     = "due"
)

// ErrFilterUnsupported means the module cannot express the requested filter
// (e.g. Overdue on a quote); the router falls through to the existing path.
var ErrFilterUnsupported = errors.New("filter not supported for this module")

const (
	aiDayLayout     = "2006-01-02"
	fieldGrandTotal = "grand_total"
	fieldCreatedAt  = "created_at"
	fieldBalanceDue = "balance_due"
	fieldStatus     = "status"
	fieldStatusCode = "status_code"
	statusTypeSQL   = `SELECT s.record_status_id::text FROM lkp_record_status s
		JOIN lkp_record_type t ON t.record_type_id = s.record_status_record_type
		WHERE t.record_type_code = $1 AND s.record_status_code = ANY($2)`
	hoursPerDay = 24
)

// aiFilterSpec holds one module's resolver keys for the pure filter mapping.
type aiFilterSpec struct {
	// statusKey is "status_code" (matched on codes) or "status" (matched on
	// the numeric lkp_record_status id, which needs statusIDs resolved).
	statusKey   string
	customerKey string // "" when the module has no customer
	vendorKey   string // "" when the module has no vendor
	dueKey      string
	owed        bool // invoice-only: supports Unpaid and Overdue
}

// aiFilterClauses maps an AIFilter to query clauses on the module's own
// resolver keys. statusIDs are the resolved ids for f.StatusCodes, used only
// when spec.statusKey is "status". It is pure so it is table-testable.
func aiFilterClauses(spec aiFilterSpec, f AIFilter, statusIDs []string) ([]query.Clause, error) {
	var cl []query.Clause
	if len(f.StatusCodes) > 0 {
		vals := f.StatusCodes
		if spec.statusKey == fieldStatus {
			vals = statusIDs
			if len(vals) == 0 {
				return nil, ErrFilterUnsupported
			}
		}
		cl = append(cl, query.Clause{Field: spec.statusKey, Op: query.OpIn, Value: toAnyStrings(vals)})
	}
	if f.CustomerID != "" {
		if spec.customerKey == "" {
			return nil, ErrFilterUnsupported
		}
		cl = append(cl, query.Clause{Field: spec.customerKey, Op: query.OpEq, Value: f.CustomerID})
	}
	if f.VendorUUID != "" {
		if spec.vendorKey == "" {
			return nil, ErrFilterUnsupported
		}
		cl = append(cl, query.Clause{Field: spec.vendorKey, Op: query.OpEq, Value: f.VendorUUID})
	}
	if f.AmountMin != nil {
		cl = append(cl, query.Clause{Field: fieldGrandTotal, Op: query.OpGte, Value: *f.AmountMin})
	}
	if f.AmountMax != nil {
		cl = append(cl, query.Clause{Field: fieldGrandTotal, Op: query.OpLte, Value: *f.AmountMax})
	}
	dateCl, err := aiDateClauses(spec, f)
	if err != nil {
		return nil, err
	}
	cl = append(cl, dateCl...)
	if (f.Unpaid || f.Overdue) && !spec.owed {
		return nil, ErrFilterUnsupported
	}
	if f.Overdue {
		if f.Today.IsZero() {
			return nil, ErrFilterUnsupported
		}
		cl = append(cl, query.Clause{Field: spec.dueKey, Op: query.OpLt, Value: f.Today.Format(aiDayLayout)})
	}
	if f.Unpaid || f.Overdue {
		cl = append(cl, query.Clause{Field: fieldBalanceDue, Op: query.OpGt, Value: float64(0)})
	}
	return cl, nil
}

// aiDateClauses maps From/To onto the created or due field. created_at is a
// timestamp, so an inclusive To becomes "< To + 1 day"; due columns are DATEs.
func aiDateClauses(spec aiFilterSpec, f AIFilter) ([]query.Clause, error) {
	if f.From == nil && f.To == nil {
		return nil, nil
	}
	var cl []query.Clause
	switch f.DateField {
	case AIFilterDateCreated:
		if f.From != nil {
			cl = append(cl, query.Clause{Field: fieldCreatedAt, Op: query.OpGte, Value: f.From.Format(aiDayLayout)})
		}
		if f.To != nil {
			next := f.To.Add(hoursPerDay * time.Hour).Format(aiDayLayout)
			cl = append(cl, query.Clause{Field: fieldCreatedAt, Op: query.OpLt, Value: next})
		}
	case AIFilterDateDue:
		if spec.dueKey == "" {
			return nil, ErrFilterUnsupported
		}
		if f.From != nil {
			cl = append(cl, query.Clause{Field: spec.dueKey, Op: query.OpGte, Value: f.From.Format(aiDayLayout)})
		}
		if f.To != nil {
			cl = append(cl, query.Clause{Field: spec.dueKey, Op: query.OpLte, Value: f.To.Format(aiDayLayout)})
		}
	default:
		return nil, ErrFilterUnsupported
	}
	return cl, nil
}

func toAnyStrings(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

// aiStatusIDs resolves lkp_record_status codes of one record type (e.g.
// "QUOT") to their numeric ids as text, with a parameterised query.
func aiStatusIDs(ctx context.Context, pool *pgxpool.Pool, recordTypeCode string, codes []string) ([]string, error) {
	rows, err := pool.Query(ctx, statusTypeSQL, recordTypeCode, codes)
	if err != nil {
		return nil, fmt.Errorf("resolve status ids %s: %w", recordTypeCode, err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan status id %s: %w", recordTypeCode, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("resolve status ids %s: %w", recordTypeCode, err)
	}
	return ids, nil
}

// aiPageFetch runs one keyset page of a module's Search and maps its records.
type aiPageFetch func(ctx context.Context, req query.Request) (rows []AIFilterRow, nextCursor string, hasMore bool, err error)

// aiFilterRun builds the request (newest first), pages through fetch in
// query.MaxLimit pages until limit rows are collected, and reports whether
// more rows remain. limit is clamped to 1..AIFilterMaxRows.
func aiFilterRun(ctx context.Context, clauses []query.Clause, limit int, fetch aiPageFetch) ([]AIFilterRow, bool, error) {
	if limit <= 0 || limit > AIFilterMaxRows {
		limit = AIFilterMaxRows
	}
	req := query.Request{
		Filters: clauses,
		Sort:    []query.SortKey{{Field: fieldCreatedAt, Dir: query.DirDesc}},
		Limit:   query.MaxLimit,
	}
	var out []AIFilterRow
	for {
		rows, next, more, err := fetch(ctx, req)
		if err != nil {
			return nil, false, err
		}
		out = append(out, rows...)
		if len(out) > limit {
			return out[:limit], true, nil
		}
		if !more || next == "" {
			return out, false, nil
		}
		req.Cursor = next
	}
}

// ResolveCustomerInternalID is the AIFilterCustomerKey step: the customer
// provider's Result.ID is the customer uuid, while invoice, quote and sales
// order key on the internal customer id. The caller resolves the name under
// the caller's own read scope first, then passes that uuid here; the returned
// id goes into AIFilter.CustomerID. Never pass a client-supplied value. A
// missing or deleted customer returns crmstore.ErrRecordNotFound.
func ResolveCustomerInternalID(ctx context.Context, pool *pgxpool.Pool, customerRef string) (string, error) {
	id, err := crmstore.CustomerInternalID(ctx, pool, customerRef)
	if err != nil {
		return "", fmt.Errorf("resolve customer: %w", err)
	}
	return id, nil
}
