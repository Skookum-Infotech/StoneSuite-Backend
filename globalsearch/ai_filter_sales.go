package globalsearch

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/invoice"
	"stonesuite-backend/query"
	"stonesuite-backend/quote"
	"stonesuite-backend/salesorder"
)

// Record-type codes (lkp_record_type) used to resolve status ids.
const (
	aiRecTypeInvoice = "INVC"
	aiRecTypeQuote   = "QUOT"
)

var (
	invoiceFilterSpec = aiFilterSpec{statusKey: fieldStatus, customerKey: "customer_id", dueKey: "due_date", owed: true}
	quoteFilterSpec   = aiFilterSpec{statusKey: fieldStatus, customerKey: "customer_id", dueKey: "valid_until"}
	orderFilterSpec   = aiFilterSpec{statusKey: fieldStatusCode, customerKey: "customer_id", dueKey: "payment_due_date"}
)

// aiStatusIDsFor resolves status ids only when the spec matches on ids.
func aiStatusIDsFor(ctx context.Context, pool *pgxpool.Pool, spec aiFilterSpec, recType string, f AIFilter) ([]string, error) {
	if spec.statusKey != fieldStatus || len(f.StatusCodes) == 0 {
		return nil, nil
	}
	return aiStatusIDs(ctx, pool, recType, f.StatusCodes)
}

// owedStatusCodes narrows codes to the invoice statuses that still owe money
// (all of them when codes is empty). An empty result means nothing can match.
func owedStatusCodes(codes []string) []string {
	owed := invoice.OutstandingStatusCodes()
	if len(codes) == 0 {
		return owed
	}
	var out []string
	for _, c := range codes {
		if slices.Contains(owed, c) {
			out = append(out, c)
		}
	}
	return out
}

func aiFilterInvoice(ctx context.Context, pool *pgxpool.Pool, scope authz.Scope, identityID string, f AIFilter, limit int) ([]AIFilterRow, bool, error) {
	if f.Unpaid || f.Overdue {
		if f.StatusCodes = owedStatusCodes(f.StatusCodes); len(f.StatusCodes) == 0 {
			return nil, false, nil
		}
	}
	ids, err := aiStatusIDsFor(ctx, pool, invoiceFilterSpec, aiRecTypeInvoice, f)
	if err != nil {
		return nil, false, err
	}
	cl, err := aiFilterClauses(invoiceFilterSpec, f, ids)
	if err != nil {
		return nil, false, err
	}
	return aiFilterRun(ctx, cl, limit, func(ctx context.Context, req query.Request) ([]AIFilterRow, string, bool, error) {
		page, err := invoice.Search(ctx, pool, string(scope), identityID, req)
		if err != nil {
			return nil, "", false, fmt.Errorf("filter invoices: %w", err)
		}
		rows := make([]AIFilterRow, len(page.Records))
		for i, r := range page.Records {
			rows[i] = AIFilterRow{ID: r.ID, Number: r.Number, Party: r.Customer.Name, PartyID: r.Customer.ID, StatusCode: r.StatusCode,
				Total: r.GrandTotal, Balance: r.BalanceDue, Date: r.CreatedAt}
		}
		return rows, page.NextCursor, page.HasMore, nil
	})
}

func aiFilterQuote(ctx context.Context, pool *pgxpool.Pool, scope authz.Scope, identityID string, f AIFilter, limit int) ([]AIFilterRow, bool, error) {
	ids, err := aiStatusIDsFor(ctx, pool, quoteFilterSpec, aiRecTypeQuote, f)
	if err != nil {
		return nil, false, err
	}
	cl, err := aiFilterClauses(quoteFilterSpec, f, ids)
	if err != nil {
		return nil, false, err
	}
	return aiFilterRun(ctx, cl, limit, func(ctx context.Context, req query.Request) ([]AIFilterRow, string, bool, error) {
		page, err := quote.Search(ctx, pool, string(scope), identityID, req)
		if err != nil {
			return nil, "", false, fmt.Errorf("filter quotes: %w", err)
		}
		rows := make([]AIFilterRow, len(page.Records))
		for i, r := range page.Records {
			rows[i] = AIFilterRow{ID: r.ID, Number: r.Number, Party: r.Customer.Name, PartyID: r.Customer.ID, StatusCode: r.StatusCode,
				Total: r.GrandTotal, Date: r.CreatedAt}
		}
		return rows, page.NextCursor, page.HasMore, nil
	})
}

func aiFilterSalesOrder(ctx context.Context, pool *pgxpool.Pool, scope authz.Scope, identityID string, f AIFilter, limit int) ([]AIFilterRow, bool, error) {
	cl, err := aiFilterClauses(orderFilterSpec, f, nil)
	if err != nil {
		return nil, false, err
	}
	return aiFilterRun(ctx, cl, limit, func(ctx context.Context, req query.Request) ([]AIFilterRow, string, bool, error) {
		page, err := salesorder.Search(ctx, pool, string(scope), identityID, req)
		if err != nil {
			return nil, "", false, fmt.Errorf("filter sales orders: %w", err)
		}
		rows := make([]AIFilterRow, len(page.Records))
		for i, r := range page.Records {
			rows[i] = AIFilterRow{ID: r.ID, Number: r.Number, Party: r.Customer.Name, PartyID: r.Customer.ID, StatusCode: r.StatusCode,
				Total: r.GrandTotal, Date: r.CreatedAt}
		}
		return rows, page.NextCursor, page.HasMore, nil
	})
}
