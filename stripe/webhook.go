package stripe

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// WebhookPathPrefix is where Stripe posts a tenant's events; the tenant's id follows it.
// main.go spells the route out (cmd/gen-apidocs reads it), so keep the two in step.
const WebhookPathPrefix = "/api/webhooks/stripe/"

const (
	// SignatureHeader carries Stripe's signature of the raw body.
	SignatureHeader = "Stripe-Signature"
	// MaxWebhookBodyBytes bounds an event body.
	MaxWebhookBodyBytes = 1 << 20
	// signatureTolerance rejects a replayed delivery older than this.
	signatureTolerance = 5 * time.Minute
)

// The events StoneSuite subscribes to. A bank debit completes the checkout before the
// money moves, so it is reported again when it clears or fails.
const (
	EventSessionCompleted = "checkout.session.completed"
	EventAsyncSucceeded   = "checkout.session.async_payment_succeeded"
	EventAsyncFailed      = "checkout.session.async_payment_failed"
)

var webhookEvents = []string{EventSessionCompleted, EventAsyncSucceeded, EventAsyncFailed}

// Metadata keys on a payment link; Stripe copies them to each checkout session.
const (
	metaInvoiceID  = "erp_invoice_id"
	metaCustomerID = "erp_customer_id"
)

const paymentStatusPaid = "paid"

// ErrBadSignature means the event was not signed with this tenant's signing secret.
var ErrBadSignature = errors.New("stripe: webhook signature does not match")

// Session is the part of a checkout session StoneSuite reads.
type Session struct {
	ID            string            `json:"id"`
	PaymentStatus string            `json:"payment_status"`
	PaymentIntent string            `json:"payment_intent"`
	AmountTotal   int64             `json:"amount_total"`
	Currency      string            `json:"currency"`
	PaymentLink   string            `json:"payment_link"`
	Metadata      map[string]string `json:"metadata"`
}

// Event is one webhook delivery.
type Event struct {
	ID       string
	Type     string
	Livemode bool
	Session  Session
}

// Paid reports whether this event says money has actually been received.
func (e Event) Paid() bool {
	return (e.Type == EventSessionCompleted || e.Type == EventAsyncSucceeded) &&
		e.Session.PaymentStatus == paymentStatusPaid
}

// ParseEvent reads a delivery's body.
func ParseEvent(body []byte) (Event, error) {
	var raw struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Livemode bool   `json:"livemode"`
		Data     struct {
			Object json.RawMessage `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return Event{}, fmt.Errorf("stripe: decode event: %w", err)
	}
	if raw.Type == "" {
		return Event{}, errors.New("stripe: event without a type")
	}
	ev := Event{ID: raw.ID, Type: raw.Type, Livemode: raw.Livemode}
	// Other event types carry other objects; only checkout sessions are read.
	if strings.HasPrefix(raw.Type, "checkout.session.") {
		if err := json.Unmarshal(raw.Data.Object, &ev.Session); err != nil {
			return Event{}, fmt.Errorf("stripe: decode checkout session: %w", err)
		}
	}
	return ev, nil
}

// VerifySignature checks header ("t=<unix>,v1=<hex>,...") against body: an HMAC-SHA256
// of "<t>.<body>" with the endpoint's signing secret.
func VerifySignature(body []byte, header, secret string, now time.Time) error {
	if secret == "" {
		return ErrBadSignature
	}
	var timestamp string
	var signatures []string
	for _, part := range strings.Split(header, ",") {
		key, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch key {
		case "t":
			timestamp = value
		case "v1":
			signatures = append(signatures, value)
		}
	}
	unix, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || now.Sub(time.Unix(unix, 0)).Abs() > signatureTolerance {
		return ErrBadSignature
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "."))
	mac.Write(body)
	want := mac.Sum(nil)
	for _, s := range signatures {
		got, err := hex.DecodeString(s)
		if err == nil && hmac.Equal(got, want) {
			return nil
		}
	}
	return ErrBadSignature
}
