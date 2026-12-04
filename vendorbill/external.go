// vendorbill/external.go — status copied from an outside accounts-payable system.
package vendorbill

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/approvalchain"
	"stonesuite-backend/purchaseorder"
)

// externalMoves are the status copies SetExternalStatus allows. Settlement statuses
// are never set here: they only follow from payments (RecomputeBalance).
var externalMoves = map[string]map[string]bool{
	"DRFT": {"PAPV": true, "APPV": true, "VOID": true},
	"PAPV": {"DRFT": true, "APPV": true, "VOID": true},
	"APPV": {"VOID": true},
	"ODUE": {"VOID": true},
}

// externalApproval is the approval status a copied bill status carries.
var externalApproval = map[string]string{"PAPV": "pending", "APPV": "approved"}

// SetExternalStatus gives a live bill the status it holds in the system it was made in,
// without StoneSuite's approver chain: that system approved (or rejected) it. History,
// the purchase order rollup, the ledger and the audit row move with it, as in Transition.
// It is only for integrations; nothing a user calls reaches it.
func SetExternalStatus(ctx context.Context, pool *pgxpool.Pool, uuid, toStatusCode string, actorEmployeeID int) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin external status: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var internalID, curStatusID int
	var curStatusCode string
	var settled float64
	err = tx.QueryRow(ctx, `
		SELECT vb.vendor_bill_id, vb.vendor_bill_status, rs.record_status_code,
		       vb.vendor_bill_amount_paid + vb.vendor_bill_credit_total
		FROM vendor_bill vb JOIN lkp_record_status rs ON rs.record_status_id = vb.vendor_bill_status
		WHERE vb.vendor_bill_uuid = $1 AND vb.vendor_bill_deleted_at IS NULL
		FOR UPDATE OF vb`, uuid,
	).Scan(&internalID, &curStatusID, &curStatusCode, &settled)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("load vendor bill for external status: %w", err)
	}
	if curStatusCode == toStatusCode {
		return nil
	}
	if !externalMoves[curStatusCode][toStatusCode] || settled > 0.005 {
		return ErrInvalidTransition
	}
	recordTypeID, err := recordTypeIDByCode(ctx, tx, vbilRecordTypeCode)
	if err != nil {
		return fmt.Errorf("resolve VBIL record type: %w", err)
	}
	toStatusID, err := statusIDByCode(ctx, tx, recordTypeID, toStatusCode)
	if err != nil {
		return fmt.Errorf("resolve %s status: %w", toStatusCode, err)
	}
	approval := externalApproval[toStatusCode]
	if approval == "" {
		approval = approvalchain.StatusNone
	}
	if _, err := tx.Exec(ctx, `
		UPDATE vendor_bill SET vendor_bill_status = $2, vendor_bill_approval_status = $3, vendor_bill_approved_by = NULL,
			vendor_bill_updated_at = NOW(), vendor_bill_updated_by = $4,
			vendor_bill_record_version = vendor_bill_record_version + 1
		WHERE vendor_bill_id = $1`, internalID, toStatusID, approval, nullableInt(actorEmployeeID)); err != nil {
		return fmt.Errorf("copy vendor bill status: %w", err)
	}
	writeHistory(ctx, tx, internalID, "transition", &curStatusID, &toStatusID, actorEmployeeID)
	if err := purchaseorder.ApplyBillPaymentRollup(ctx, tx, internalID, actorEmployeeID); err != nil {
		return err
	}
	if err := approvalchain.ClearRejection(ctx, tx, recordTypeID, internalID); err != nil {
		return err
	}
	if err := syncLedger(ctx, tx, internalID, actorEmployeeID, curStatusCode); err != nil {
		return err
	}
	if err := auditTx(ctx, tx, auditTransition, uuid, nil, nil); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit external status: %w", err)
	}
	return nil
}
