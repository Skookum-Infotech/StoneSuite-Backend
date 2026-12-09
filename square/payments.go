package square

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/invoice"
	"stonesuite-backend/payment"
	"stonesuite-backend/payonline"
	"stonesuite-backend/services"
)

const (
	// idempotencyPrefix keys a recorded payment on Square's payment id, so a
	// redelivered event records nothing.
	idempotencyPrefix = "square:"
	methodCard        = "CC__"
	paymentMemo       = "Paid online through Square"
)

// Receipt says what handling an event did.
type Receipt struct {
	InvoiceID  string // the invoice concerned, "" when the event was not for one
	PaymentID  string
	CustomerID string
	Recorded   bool // a new payment was recorded now
}

// VerifyWebhook checks a delivery against this tenant's signature key. Square signs the
// URL it posted to, so every address the request could have come in on is tried: the
// configured one, and (for a hand-registered tunnel) the one the request was sent to.
func (s *Service) VerifyWebhook(ctx context.Context, pool *pgxpool.Pool, body []byte, header string, urls ...string) error {
	conn, ok, err := loadConnection(ctx, pool)
	if err != nil {
		return err
	}
	if !ok || conn.WebhookKeyEnc == "" {
		return ErrNotConnected
	}
	key, err := s.decrypt(conn.WebhookKeyEnc)
	if err != nil {
		return err
	}
	configured, _ := s.webhookAddress(conn.TenantID)
	for _, u := range append([]string{configured}, urls...) {
		if VerifySignature(body, u, header, key) == nil {
			return nil
		}
	}
	return ErrBadSignature
}

// invoiceFor is the invoice a Square order was made for, or "" for a sale StoneSuite did
// not set up (the tenant's Square account may take other payments).
func invoiceFor(ctx context.Context, pool *pgxpool.Pool, orderID string) (string, error) {
	if orderID == "" {
		return "", nil
	}
	var id string
	err := pool.QueryRow(ctx, `SELECT invoice_uuid::text FROM square_payment_link WHERE order_id = $1`,
		orderID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("square: find payment link: %w", err)
	}
	return id, nil
}

// HandleEvent records what a verified event reports. An error means "deliver it again";
// something a retry cannot fix is raised with the administrators instead.
func (s *Service) HandleEvent(ctx context.Context, pool *pgxpool.Pool, ev Event) (Receipt, error) {
	conn, ok, err := loadConnection(ctx, pool)
	if err != nil || !ok {
		return Receipt{}, err
	}
	if _, err := pool.Exec(ctx, `UPDATE square_connection SET webhook_event_at = NOW() WHERE id = 1`); err != nil {
		return Receipt{}, fmt.Errorf("square: note event: %w", err)
	}
	if !ev.Paid() {
		return Receipt{}, nil
	}
	pay := ev.Payment
	if conn.LocationID != "" && pay.LocationID != "" && pay.LocationID != conn.LocationID {
		return Receipt{}, nil
	}
	invoiceID, err := invoiceFor(ctx, pool, pay.OrderID)
	if err != nil || invoiceID == "" {
		return Receipt{}, err
	}
	receipt := Receipt{InvoiceID: invoiceID}
	total := pay.Total()
	if total.Amount <= 0 {
		return receipt, nil
	}
	o, err := payonline.LoadOwed(ctx, pool, invoiceID)
	if errors.Is(err, payonline.ErrInvoiceNotFound) || (err == nil && o.Deleted) {
		s.flagPayment(ctx, pool, conn.TenantID, pay, "It was for an invoice that no longer exists, so it was not recorded.")
		return Receipt{}, nil
	}
	if err != nil {
		return receipt, err
	}
	if !strings.EqualFold(total.Currency, o.Currency) {
		s.flagPayment(ctx, pool, conn.TenantID, pay, fmt.Sprintf(
			"Invoice %s is now in another currency, so it was not recorded.", o.Number))
		return receipt, nil
	}
	// Money against an emailed invoice means it was sent, even if the status never moved.
	// If the move fails the payment is still recorded, unapplied.
	if o.StatusCode == payonline.StatusApproved {
		if _, err := invoice.Transition(ctx, pool, invoiceID, payonline.StatusSent, 0); err != nil {
			slog.WarnContext(ctx, "square: paid invoice not marked sent", "invoice", invoiceID, "err", err)
		}
	}
	res, err := payment.RecordExternal(ctx, pool, payment.ExternalReceipt{
		InvoiceUUID: invoiceID, Amount: payonline.FromMinor(total.Amount, o.Currency), Reference: pay.ID,
		IdempotencyKey: idempotencyPrefix + pay.ID, MethodCode: methodCard, Memo: paymentMemo,
	})
	if err != nil {
		return receipt, fmt.Errorf("square: record payment %s: %w", pay.ID, err)
	}
	receipt.PaymentID, receipt.CustomerID, receipt.Recorded = res.PaymentUUID, o.CustomerID, !res.Duplicate
	// The link is taken down by the follow-up sync (it deletes the link at Square), so
	// the customer cannot pay the same invoice twice.
	if !res.Duplicate && payonline.ToMinor(res.Applied, o.Currency) < total.Amount {
		s.flagPayment(ctx, pool, conn.TenantID, pay, fmt.Sprintf(
			"It was more than invoice %s still owed. The extra is unapplied on the payment.", o.Number))
	}
	return receipt, nil
}

// flagPayment tells the administrators about money that needs a person.
func (s *Service) flagPayment(ctx context.Context, pool *pgxpool.Pool, tenantID string, pay Payment, why string) {
	slog.WarnContext(ctx, "square payment needs attention", "payment", pay.ID, "why", why)
	s.alertAdmins(ctx, pool, tenantID, services.NotificationRequest{
		EventType: eventPayment, ResourceID: pay.ID, Title: "A Square payment needs your attention",
		Body: "Square payment " + pay.ID + ": " + why, Link: settingsLink,
		IdempotencyKey: idempotencyPrefix + pay.ID,
	})
}
