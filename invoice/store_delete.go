package invoice

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/glpost"
)

// systemEmployeeID is the fallback actor for soft-delete columns that must
// never be NULL when their paired *_deleted_at timestamp is set (enforced by
// a CHECK constraint) — used when the caller has no resolvable employee id.
const systemEmployeeID = 1

// actorOrSystem returns actorEmployeeID, or systemEmployeeID if it's unset
// (0). Use this — never nullableInt — for any *_deleted_by column paired
// with a NOT NULL *_deleted_at via a CHECK constraint.
func actorOrSystem(actorEmployeeID int) int {
	if actorEmployeeID == 0 {
		return systemEmployeeID
	}
	return actorEmployeeID
}

// SoftDelete marks an invoice deleted (paired deleted_at/deleted_by). Blocked
// while the invoice is still on the general ledger (void it first), and
// (400-mapped ClientError) while any live payment_application OR
// credit_memo_application references it — the payment or credit memo must be
// unapplied (or voided, which cascades) first. This mirrors the guard
// payment.SoftDelete and creditmemo.SoftDelete each enforce on their own side
// (spec AD-11 / credit memo AD-16: every visible application row's parent must
// always be resolvable).
//
// The count and the delete run in one transaction holding the invoice's row
// lock. Payment and credit-memo apply take that same lock (LockForUpdate)
// before inserting an application, so an apply can no longer commit between
// the count and the delete and leave a deleted invoice with live money on it.
func SoftDelete(ctx context.Context, pool *pgxpool.Pool, id string, actorEmployeeID int) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin delete invoice: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	locked, err := LockForUpdate(ctx, tx, id)
	var ce ClientError
	if errors.As(err, &ce) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	liveApplications, liveCredits, err := liveSettlementCounts(ctx, tx, locked.InternalID)
	if err != nil {
		return err
	}
	if liveApplications > 0 {
		return ClientError{Msg: "Cannot delete an invoice with live payment applications; unapply them first."}
	}
	if liveCredits > 0 {
		return ClientError{Msg: "Cannot delete an invoice with live credit memo applications; unapply them first."}
	}
	// A void reverses the entry, so a voided invoice passes.
	posted, err := glpost.OnTheBooks(ctx, tx, id, glpost.SourceInvoice)
	if err != nil {
		return err
	}
	if posted {
		return ClientError{Msg: "Cannot delete an invoice that is in the accounts; void it first."}
	}

	before, err := getQ(ctx, tx, id)
	if err != nil {
		return err
	}
	deletedBy := actorOrSystem(actorEmployeeID)
	if _, err := tx.Exec(ctx, `
		UPDATE invoice
		SET invoice_deleted_at = NOW(), invoice_deleted_by = $1
		WHERE invoice_id = $2`,
		deletedBy, locked.InternalID); err != nil {
		return fmt.Errorf("delete invoice: %w", err)
	}
	if err := auditTx(ctx, tx, auditDelete, id, before, employeeExtra(actorEmployeeID)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit delete invoice: %w", err)
	}
	notifyDeleted(ctx, pool, id, locked.InternalID, actorEmployeeID)
	return nil
}
