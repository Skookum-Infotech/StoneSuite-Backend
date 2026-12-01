package quickbooks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/refund"
)

// StoneSuite refund status codes the sync keys on.
const (
	refundStatusPending  = "PEND"
	refundStatusApproved = "APPV"
	refundStatusSent     = "SENT"
	// refundStatusSteps bounds the moves from Pending to Sent (Pending, Approved, Sent).
	refundStatusSteps = 3
	// importedRefundReason is the reason an imported refund gets when QuickBooks gave none.
	importedRefundReason = "Imported from QuickBooks"
)

// refundSyncStatuses are the refund statuses that go to QuickBooks: only a refund whose
// money has been sent back. A pending, approved or voided one has not paid anything out.
var refundSyncStatuses = map[string]bool{refundStatusSent: true}

// localRefund is a StoneSuite refund as the sync sees it.
type localRefund struct {
	ID           int
	UUID         string
	Number       string
	Status       string
	CustomerUUID string
	Date         string
	Ref          string
	Reason       string
	Memo         string
	MethodName   string
	Amount       float64
	UpdatedAt    time.Time
}

// fields reduces the refund to the compared fields, the customer as a QuickBooks id.
// The string says why it cannot be sent ("" when it can).
func (l localRefund) fields(customers *mappingIndex) (RefundFields, string) {
	custQBO := customers.byLocal[l.CustomerUUID].QBOID
	if custQBO == "" {
		return RefundFields{}, reasonNoCustomer
	}
	return RefundFields{Customer: custQBO, Date: l.Date, Ref: l.Ref, Reason: l.Reason, Memo: l.Memo, TotalCents: toCents(l.Amount)}.normalized(), ""
}

const localRefundSelect = `
	SELECT r.refund_id, r.refund_uuid::text, COALESCE(r.refund_number, ''), rs.record_status_code,
	       c.customer_uuid::text, to_char(r.refund_date, 'YYYY-MM-DD'), r.refund_reference_number,
	       r.refund_reason, r.refund_memo, COALESCE(m.payment_method_name, ''), r.refund_amount, r.refund_updated_at
	FROM refund r
	JOIN lkp_record_status rs ON rs.record_status_id = r.refund_status
	JOIN customer c ON c.customer_id = r.refund_customer_id
	LEFT JOIN lkp_payment_method m ON m.payment_method_id = r.refund_method
	WHERE r.refund_deleted_at IS NULL`

func scanLocalRefund(row pgx.Row) (localRefund, error) {
	var l localRefund
	err := row.Scan(&l.ID, &l.UUID, &l.Number, &l.Status, &l.CustomerUUID, &l.Date, &l.Ref, &l.Reason, &l.Memo,
		&l.MethodName, &l.Amount, &l.UpdatedAt)
	return l, err
}

// localRefunds lists every live refund.
func localRefunds(ctx context.Context, pool *pgxpool.Pool) ([]localRefund, error) {
	rows, err := pool.Query(ctx, localRefundSelect+` ORDER BY r.refund_id`)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: list refunds: %w", err)
	}
	defer rows.Close()
	var out []localRefund
	for rows.Next() {
		l, err := scanLocalRefund(rows)
		if err != nil {
			return nil, fmt.Errorf("quickbooks: scan refund: %w", err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// localRefundByUUID re-reads one refund; ok is false when it is gone.
func localRefundByUUID(ctx context.Context, pool *pgxpool.Pool, uuid string) (localRefund, bool, error) {
	l, err := scanLocalRefund(pool.QueryRow(ctx, localRefundSelect+` AND r.refund_uuid = $1::uuid`, uuid))
	if errors.Is(err, pgx.ErrNoRows) {
		return l, false, nil
	}
	if err != nil {
		return l, false, fmt.Errorf("quickbooks: read refund: %w", err)
	}
	return l, true, nil
}

// applyPulledRefund writes QuickBooks' date, reference, reason and memo onto the linked
// StoneSuite refund through the normal update path. The amount and the payment or credit
// memo it was drawn from are not touched: they cannot change once a refund is created.
func applyPulledRefund(ctx context.Context, pool *pgxpool.Pool, cur localRefund, f RefundFields) error {
	r, err := refund.Get(ctx, pool, cur.UUID)
	if err != nil {
		return fmt.Errorf("quickbooks: read refund: %w", err)
	}
	date := r.RefundDate.Time
	if d, perr := time.Parse(dateLayout, f.Date); perr == nil {
		date = d
	}
	in := refund.UpdateRefundInput{
		MethodID: r.MethodID, ReferenceNumber: f.Ref, RefundDate: &date, CurrencyID: r.CurrencyID, OwnerEmployeeID: r.OwnerEmployeeID,
		Reason: f.Reason, Memo: f.Memo, InternalNotes: r.InternalNotes, CustomFields: r.CustomFields,
	}
	_, err = refund.Update(ctx, pool, cur.UUID, in, 0)
	return err
}

// createImportedRefund creates a StoneSuite refund for a QuickBooks refund receipt,
// through the normal create path, then moves it on to Sent as the money has already gone
// out. It is not drawn from any payment or credit memo: a receipt names none. When
// approvals are configured it stops where they require; the status reached is returned.
func createImportedRefund(ctx context.Context, pool *pgxpool.Pool, q qboRefund, f RefundFields, customerUUID string, methodID int) (uuid, status string, err error) {
	ref := f.Ref
	if ref == "" {
		ref = q.DocNumber
	}
	reason := f.Reason
	if reason == "" {
		reason = importedRefundReason
	}
	date, perr := time.Parse(dateLayout, f.Date)
	if perr != nil {
		return "", "", fmt.Errorf("quickbooks: refund date %q: %w", f.Date, perr)
	}
	created, err := refund.Create(ctx, pool, refund.CreateRefundInput{
		CustomerUUID: customerUUID, MethodID: methodID, ReferenceNumber: clipRunes(strings.TrimSpace(ref), maxLocalReference),
		RefundDate: &date, Amount: fromCents(f.TotalCents), Reason: clipRunes(reason, maxLocalRefundReason), Memo: f.Memo,
	}, 0)
	if err != nil {
		return "", "", err
	}
	status = created.StatusCode
	for step := 0; step < refundStatusSteps && status != refundStatusSent; step++ {
		next := refundStatusSent
		if status == refundStatusPending {
			next = refundStatusApproved
		}
		moved, merr := refund.Transition(ctx, pool, created.ID, next, 0)
		if merr != nil {
			break // it exists where approvals stopped it; the caller notes why
		}
		status = moved.StatusCode
	}
	return created.ID, status, nil
}

// isRefundClientError reports whether err is a StoneSuite validation refusal and returns its message.
func isRefundClientError(err error) (string, bool) {
	var ce refund.ClientError
	if errors.As(err, &ce) {
		return ce.Msg, true
	}
	return "", false
}
