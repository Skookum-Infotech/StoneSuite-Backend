// payment/external.go — recording money an outside system has already collected.
package payment

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/approvalchain"
	"stonesuite-backend/invoice"
)

// externalAuditAction is the invoice audit action for an externally collected payment.
const externalAuditAction = "payment"

// ExternalReceipt is money already collected for an invoice.
type ExternalReceipt struct {
	InvoiceUUID    string
	Amount         float64
	Reference      string // the outside system's id, shown as the reference number
	IdempotencyKey string // the same key records nothing the second time
	MethodCode     string // lkp_payment_method code
	Memo           string
}

// ExternalResult is what RecordExternal did.
type ExternalResult struct {
	PaymentUUID string
	Applied     float64 // how much of the money went onto the invoice
	Duplicate   bool    // already recorded: nothing changed
}

// RecordExternal records a payment that has already happened, born Deposited, and puts
// as much of it on the invoice as the invoice still owes. Unlike QuickPay it never
// refuses the money: what the invoice cannot take (paid meanwhile, voided, overpaid)
// stays unapplied on the customer's payment. It is only for integrations; nothing a
// user calls reaches it.
func RecordExternal(ctx context.Context, pool *pgxpool.Pool, in ExternalReceipt) (ExternalResult, error) {
	var res ExternalResult
	if err := validateAmount("amount", in.Amount); err != nil {
		return res, err
	}
	if in.IdempotencyKey == "" {
		return res, errors.New("record external payment: an idempotency key is required")
	}
	var methodID int
	if err := pool.QueryRow(ctx, `SELECT payment_method_id FROM lkp_payment_method WHERE payment_method_code = $1`,
		in.MethodCode).Scan(&methodID); err != nil {
		return res, fmt.Errorf("resolve payment method %s: %w", in.MethodCode, err)
	}
	typeID, err := typeIDByCode(ctx, pool, "PYMT")
	if err != nil {
		return res, err
	}
	depositedID, err := statusIDByCode(ctx, pool, typeID, ledgerDeposited)
	if err != nil {
		return res, err
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return res, fmt.Errorf("begin external payment: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Locking the invoice first serializes redeliveries of the same payment.
	li, err := invoice.LockForUpdate(ctx, tx, in.InvoiceUUID)
	if err != nil {
		return res, err
	}
	err = tx.QueryRow(ctx, `SELECT payment_uuid::text FROM payment WHERE idempotency_invoice_id = $1 AND idempotency_key = $2`,
		li.InternalID, in.IdempotencyKey).Scan(&res.PaymentUUID)
	if err == nil {
		res.Duplicate = true
		return res, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return res, fmt.Errorf("check external payment key: %w", err)
	}

	var newID int
	err = tx.QueryRow(ctx, `
		INSERT INTO payment (
			record_type, payment_status, payment_approval_status, payment_customer_id,
			payment_method, payment_reference_number, payment_date, payment_currency,
			payment_memo, payment_internal_notes,
			payment_amount, payment_applied_total, payment_unapplied_amount,
			payment_custom_fields, idempotency_key, idempotency_invoice_id
		) VALUES (
			$1,$2,$3,$4, $5,LEFT($6,50),CURRENT_DATE,$7, $8,'',
			$9,0,$9,
			$10,$11,$12
		) RETURNING payment_id, payment_uuid`,
		typeID, depositedID, approvalchain.StatusApproved, li.CustomerID,
		methodID, in.Reference, li.CurrencyID, in.Memo,
		in.Amount,
		map[string]any{}, in.IdempotencyKey, li.InternalID,
	).Scan(&newID, &res.PaymentUUID)
	if err != nil {
		return res, fmt.Errorf("insert external payment: %w", err)
	}
	if _, err := assignNumber(ctx, tx, int64(newID)); err != nil {
		return res, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO payment_history (payment_id, from_status_id, to_status_id, action, actor_employee_id)
		VALUES ($1, NULL, $2, 'create', NULL)`, newID, depositedID); err != nil {
		return res, fmt.Errorf("insert external payment history: %w", err)
	}
	// Born Deposited: the receipt and the deposit go on the books with the payment.
	if err := syncLedger(ctx, tx, newID, 0, ""); err != nil {
		return res, err
	}
	if invoice.PayableStatuses[li.StatusCode] {
		res.Applied = round2(min(in.Amount, li.BalanceDue()))
		if res.Applied > 0 {
			if err := applyTx(ctx, tx, res.PaymentUUID, in.InvoiceUUID, res.Applied, 0); err != nil {
				return res, err
			}
			if err := invoice.AuditTxAs(ctx, tx, externalAuditAction, in.InvoiceUUID, 0); err != nil {
				return res, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return res, fmt.Errorf("commit external payment: %w", err)
	}
	notifyCreated(ctx, pool, res.PaymentUUID, newID, 0)
	return res, nil
}
