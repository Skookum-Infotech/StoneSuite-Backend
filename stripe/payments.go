package stripe

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/invoice"
	"stonesuite-backend/payment"
	"stonesuite-backend/services"
)

const (
	// idempotencyPrefix keys a recorded payment on Stripe's payment intent, so a
	// redelivered event records nothing.
	idempotencyPrefix = "stripe:"
	methodCard        = "CC__"
	methodBankDebit   = "ACH_"
	paymentMemo       = "Paid online through Stripe"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Receipt says what handling an event did.
type Receipt struct {
	InvoiceID  string // the invoice concerned, "" when the event was not for one
	PaymentID  string
	CustomerID string
	Recorded   bool // a new payment was recorded now
}

// VerifyWebhook checks a delivery against this tenant's signing secret.
func (s *Service) VerifyWebhook(ctx context.Context, pool *pgxpool.Pool, body []byte, header string) error {
	conn, ok, err := loadConnection(ctx, pool)
	if err != nil {
		return err
	}
	if !ok || conn.WebhookSecretEnc == "" {
		return ErrNotConnected
	}
	signing, err := s.decrypt(conn.WebhookSecretEnc)
	if err != nil {
		return err
	}
	return VerifySignature(body, header, signing, s.now())
}

// invoiceFor is the invoice a checkout session paid, or "" for a sale StoneSuite did
// not set up (the tenant's Stripe account may take other payments).
func invoiceFor(ctx context.Context, pool *pgxpool.Pool, sess Session) (string, error) {
	var id string
	err := pool.QueryRow(ctx, `SELECT invoice_uuid::text FROM stripe_payment_link WHERE link_id = $1`,
		sess.PaymentLink).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("stripe: find payment link: %w", err)
	}
	if meta := sess.Metadata[metaInvoiceID]; uuidPattern.MatchString(meta) {
		return meta, nil
	}
	return "", nil
}

// HandleEvent records what a verified event reports. An error means "deliver it again";
// something a retry cannot fix is raised with the administrators instead.
func (s *Service) HandleEvent(ctx context.Context, pool *pgxpool.Pool, ev Event) (Receipt, error) {
	conn, ok, err := loadConnection(ctx, pool)
	if err != nil || !ok {
		return Receipt{}, err
	}
	if _, err := pool.Exec(ctx, `UPDATE stripe_connection SET webhook_event_at = NOW() WHERE id = 1`); err != nil {
		return Receipt{}, fmt.Errorf("stripe: note event: %w", err)
	}
	if ev.Livemode != (conn.Mode == ModeLive) || (!ev.Paid() && ev.Type != EventAsyncFailed) {
		return Receipt{}, nil
	}
	sess := ev.Session
	invoiceID, err := invoiceFor(ctx, pool, sess)
	if err != nil || invoiceID == "" {
		return Receipt{}, err
	}
	receipt := Receipt{InvoiceID: invoiceID}
	if ev.Type == EventAsyncFailed {
		// The one-payment link is used up; retiring it lets a new one be made.
		return receipt, markLinkInactive(ctx, pool, sess.PaymentLink)
	}
	if sess.PaymentIntent == "" || sess.AmountTotal <= 0 {
		return receipt, nil
	}
	o, err := loadOwed(ctx, pool, invoiceID)
	if errors.Is(err, ErrInvoiceNotFound) || (err == nil && o.Deleted) {
		s.flagPayment(ctx, pool, conn.TenantID, sess, "It was for an invoice that no longer exists, so it was not recorded.")
		return Receipt{}, nil
	}
	if err != nil {
		return receipt, err
	}
	if !strings.EqualFold(sess.Currency, o.Currency) {
		s.flagPayment(ctx, pool, conn.TenantID, sess, fmt.Sprintf(
			"Invoice %s is now in another currency, so it was not recorded.", o.Number))
		return receipt, nil
	}
	// Money against an emailed invoice means it was sent, even if the status never moved.
	// If the move fails the payment is still recorded, unapplied.
	if o.StatusCode == statusApproved {
		if _, err := invoice.Transition(ctx, pool, invoiceID, statusSent, 0); err != nil {
			slog.WarnContext(ctx, "stripe: paid invoice not marked sent", "invoice", invoiceID, "err", err)
		}
	}
	method := methodCard
	if ev.Type == EventAsyncSucceeded {
		method = methodBankDebit
	}
	amount := FromMinor(sess.AmountTotal, o.Currency)
	res, err := payment.RecordExternal(ctx, pool, payment.ExternalReceipt{
		InvoiceUUID: invoiceID, Amount: amount, Reference: sess.PaymentIntent,
		IdempotencyKey: idempotencyPrefix + sess.PaymentIntent, MethodCode: method, Memo: paymentMemo,
	})
	if err != nil {
		return receipt, fmt.Errorf("stripe: record payment %s: %w", sess.PaymentIntent, err)
	}
	receipt.PaymentID, receipt.CustomerID, receipt.Recorded = res.PaymentUUID, o.CustomerID, !res.Duplicate
	if err := markLinkInactive(ctx, pool, sess.PaymentLink); err != nil {
		slog.WarnContext(ctx, "stripe: paid link not retired", "err", err)
	}
	if !res.Duplicate && ToMinor(res.Applied, o.Currency) < sess.AmountTotal {
		s.flagPayment(ctx, pool, conn.TenantID, sess, fmt.Sprintf(
			"It was more than invoice %s still owed. The extra is unapplied on the payment.", o.Number))
	}
	return receipt, nil
}

// flagPayment tells the administrators about money that needs a person.
func (s *Service) flagPayment(ctx context.Context, pool *pgxpool.Pool, tenantID string, sess Session, why string) {
	slog.WarnContext(ctx, "stripe payment needs attention", "payment_intent", sess.PaymentIntent, "why", why)
	s.alertAdmins(ctx, pool, tenantID, services.NotificationRequest{
		EventType: eventPayment, ResourceID: sess.PaymentIntent, Title: "A Stripe payment needs your attention",
		Body: "Stripe payment " + sess.PaymentIntent + ": " + why, Link: settingsLink,
		IdempotencyKey: idempotencyPrefix + sess.PaymentIntent,
	})
}
