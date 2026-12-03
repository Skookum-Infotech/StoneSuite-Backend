// quote/store_stale.go
package quote

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
)

// Stale-quote query tuning and the lkp codes it resolves.
const (
	// StaleSentMaxRows caps StaleSent results (also the default when limit <= 0).
	StaleSentMaxRows = 200
	staleCutoffSpan  = 24 * time.Hour
	recordTypeQuote  = "QUOT"
	statusSent       = "SENT"
)

// StaleQuote is a SENT, unconverted quote that has sat since SentAt.
type StaleQuote struct {
	ID           string
	Number       string
	CustomerUUID string
	CustomerName string
	SentAt       time.Time
	GrandTotal   float64
}

// clampStaleLimit applies the StaleSent row cap.
func clampStaleLimit(limit int) int {
	if limit <= 0 || limit > StaleSentMaxRows {
		return StaleSentMaxRows
	}
	return limit
}

// staleUpperBound is the exclusive sent-at bound: cutoff is an inclusive day.
func staleUpperBound(cutoff time.Time) time.Time {
	return cutoff.Add(staleCutoffSpan)
}

// StaleSent lists SENT quotes whose latest move to SENT is before cutoff+1 day
// and that were never converted, under the caller's read scope, stalest first.
func StaleSent(ctx context.Context, pool *pgxpool.Pool, scope, actorIdentityID string, cutoff time.Time, limit int) ([]StaleQuote, error) {
	args := []any{recordTypeQuote, statusSent, staleUpperBound(cutoff)}
	ownerClause := ""
	if scope != string(authz.ScopeAll) {
		empID, found := employeeIDByIdentity(ctx, pool, actorIdentityID)
		if !found {
			return []StaleQuote{}, nil
		}
		args = append(args, empID)
		ownerClause = fmt.Sprintf(" AND qt.quote_owner_id = $%d", len(args))
	}
	args = append(args, clampStaleLimit(limit))
	limitIdx := len(args)

	q := fmt.Sprintf(`
		SELECT qt.quote_uuid::text, COALESCE(qt.quote_number,''), c.customer_uuid::text, c.customer_name,
		       sent.sent_at, qt.quote_grand_total
		FROM quote qt
		JOIN lkp_record_status rs ON rs.record_status_id = qt.quote_status
		JOIN lkp_record_type rt ON rt.record_type_id = rs.record_status_record_type
		JOIN customer c ON c.customer_id = qt.quote_customer_id
		JOIN LATERAL (
			SELECT MAX(h.at) AS sent_at FROM quote_history h
			WHERE h.quote_id = qt.quote_id AND h.to_status_id = qt.quote_status
		) sent ON sent.sent_at IS NOT NULL
		WHERE qt.quote_deleted_at IS NULL AND c.customer_deleted_at IS NULL
		  AND rt.record_type_code = $1 AND rs.record_status_code = $2
		  AND sent.sent_at < $3
		  AND NOT EXISTS (SELECT 1 FROM quote_conversion qc WHERE qc.quote_id = qt.quote_id)%s
		ORDER BY sent.sent_at ASC, qt.quote_id ASC
		LIMIT $%d`, ownerClause, limitIdx)

	rows, err := pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("stale sent quotes: %w", err)
	}
	defer rows.Close()
	out := []StaleQuote{}
	for rows.Next() {
		var s StaleQuote
		if err := rows.Scan(&s.ID, &s.Number, &s.CustomerUUID, &s.CustomerName, &s.SentAt, &s.GrandTotal); err != nil {
			return nil, fmt.Errorf("scan stale quote: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("stale sent quotes: %w", err)
	}
	return out, nil
}
