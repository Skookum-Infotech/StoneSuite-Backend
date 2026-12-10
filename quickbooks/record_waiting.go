package quickbooks

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Why "Sync this record" did nothing for a record QuickBooks does not take yet.
const (
	waitingDraftCustomer = "Draft customers are not sent to QuickBooks. Make the customer Active, then sync again"
	waitingUnsentInvoice = "QuickBooks gets invoices once they are Sent. Send the invoice, then sync again"
)

// WaitingReason says why a record that is not linked to QuickBooks is not sent
// yet, when its own status is the reason; "" when it is not (the sync log then
// has the reason, or there is none). Used so "Sync this record" never answers
// with silent zeros.
func WaitingReason(ctx context.Context, pool *pgxpool.Pool, entityType, localID string) (string, error) {
	var (
		sql  string
		why  func(status string) string
		code string
	)
	switch entityType {
	case EntityCustomer:
		sql = `SELECT cs.crm_status_code FROM customer c
			JOIN lkp_crm_status cs ON cs.crm_status_id = c.customer_crm_status
			WHERE c.customer_uuid::text = $1`
		why = func(s string) string {
			if s == statusDraft {
				return waitingDraftCustomer
			}
			return ""
		}
	case EntityInvoice:
		sql = `SELECT rs.record_status_code FROM invoice i
			JOIN lkp_record_status rs ON rs.record_status_id = i.invoice_status
			WHERE i.invoice_uuid::text = $1`
		why = func(s string) string {
			if !invoiceSyncStatuses[s] {
				return waitingUnsentInvoice
			}
			return ""
		}
	default:
		return "", nil
	}
	err := pool.QueryRow(ctx, sql, localID).Scan(&code)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("quickbooks: read %s status: %w", entityType, err)
	}
	return why(code), nil
}
