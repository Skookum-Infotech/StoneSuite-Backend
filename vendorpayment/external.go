// vendorpayment/external.go — completing a payment an outside system has already made.
package vendorpayment

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/approvalchain"
	"stonesuite-backend/purchaseorder"
	"stonesuite-backend/vendorbill"
)

// CompleteExternal marks a payment PAID because the money has already moved elsewhere,
// so StoneSuite's approval chain has nothing left to decide. The bills it is applied to,
// their purchase orders and the ledger follow, as in Transition. Completing a PAID
// payment does nothing. It is only for integrations; nothing a user calls reaches it.
func CompleteExternal(ctx context.Context, pool *pgxpool.Pool, uuid string, actorEmployeeID int) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin external completion: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var internalID, curStatusID, typeID int
	var curStatusCode string
	err = tx.QueryRow(ctx, `
		SELECT vp.vendor_payment_id, vp.vendor_payment_status, vp.record_type, rs.record_status_code
		FROM vendor_payment vp JOIN lkp_record_status rs ON rs.record_status_id = vp.vendor_payment_status
		WHERE vp.vendor_payment_uuid = $1 AND vp.vendor_payment_deleted_at IS NULL
		FOR UPDATE OF vp`, uuid,
	).Scan(&internalID, &curStatusID, &typeID, &curStatusCode)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("load vendor payment for external completion: %w", err)
	}
	if curStatusCode == PaidStatusCode {
		return nil
	}
	if curStatusCode == "VOID" {
		return ClientError{Msg: "A voided vendor payment cannot be completed."}
	}
	toStatusID, err := statusIDByCode(ctx, pool, typeID, PaidStatusCode)
	if err != nil {
		return fmt.Errorf("resolve PAID status: %w", err)
	}
	billIDs, err := liveApplicationBillIDs(ctx, tx, internalID)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE vendor_payment SET vendor_payment_status = $1, vendor_payment_approval_status = $2, vendor_payment_approved_by = NULL,
			vendor_payment_updated_at = NOW(), vendor_payment_updated_by = $3, vendor_payment_record_version = vendor_payment_record_version + 1
		WHERE vendor_payment_id = $4`, toStatusID, approvalchain.StatusNone, nullableInt(actorEmployeeID), internalID); err != nil {
		return fmt.Errorf("complete vendor payment: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO vendor_payment_history (vendor_payment_id, from_status_id, to_status_id, action, actor_employee_id)
		VALUES ($1, $2, $3, 'transition', $4)`, internalID, curStatusID, toStatusID, nullableInt(actorEmployeeID)); err != nil {
		return fmt.Errorf("insert vendor payment completion history: %w", err)
	}
	if err := approvalchain.ClearRejection(ctx, tx, typeID, internalID); err != nil {
		return err
	}
	// billIDs is in vendor_bill_id order, the global lock order across bills.
	for _, billID := range billIDs {
		li, err := vendorbill.LockForUpdateByID(ctx, tx, billID)
		if err != nil {
			return err
		}
		if err := vendorbill.RecomputeBalance(ctx, tx, li, "apply", actorEmployeeID); err != nil {
			return err
		}
	}
	for _, billID := range billIDs {
		if err := purchaseorder.ApplyBillPaymentRollup(ctx, tx, billID, actorEmployeeID); err != nil {
			return err
		}
	}
	if err := syncLedger(ctx, tx, internalID, actorEmployeeID, curStatusCode); err != nil {
		return err
	}
	if err := auditTx(ctx, tx, auditTransition, uuid, nil, employeeExtra(actorEmployeeID)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit external completion: %w", err)
	}
	return nil
}
