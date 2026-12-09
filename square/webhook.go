package square

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
)

// WebhookPathPrefix is where Square posts a tenant's events; the tenant's id follows it.
// main.go spells the route out (cmd/gen-apidocs reads it), so keep the two in step.
const WebhookPathPrefix = "/api/webhooks/square/"

const (
	// SignatureHeader carries Square's signature of notification URL + raw body.
	SignatureHeader = "x-square-hmacsha256-signature"
	// MaxWebhookBodyBytes bounds an event body.
	MaxWebhookBodyBytes = 1 << 20

	// EventPaymentUpdated fires several times in a payment's life; only COMPLETED counts.
	EventPaymentUpdated = "payment.updated"
	paymentCompleted    = "COMPLETED"
)

var webhookEvents = []string{EventPaymentUpdated}

// ErrBadSignature means the event was not signed with this tenant's signature key.
var ErrBadSignature = errors.New("square: webhook signature does not match")

// Money is an amount in the currency's smallest unit.
type Money struct {
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
}

// Payment is the part of a Square payment StoneSuite reads.
type Payment struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	OrderID     string `json:"order_id"`
	LocationID  string `json:"location_id"`
	AmountMoney Money  `json:"amount_money"`
	TotalMoney  Money  `json:"total_money"`
}

// Total is what the payer was charged, tip included.
func (p Payment) Total() Money {
	if p.TotalMoney.Amount > 0 {
		return p.TotalMoney
	}
	return p.AmountMoney
}

// Event is one webhook delivery.
type Event struct {
	ID      string
	Type    string
	Payment Payment
}

// Paid reports whether this event says money has actually been received.
func (e Event) Paid() bool {
	return e.Type == EventPaymentUpdated && e.Payment.Status == paymentCompleted && e.Payment.ID != ""
}

// ParseEvent reads a delivery's body.
func ParseEvent(body []byte) (Event, error) {
	var raw struct {
		EventID string `json:"event_id"`
		Type    string `json:"type"`
		Data    struct {
			Object struct {
				Payment Payment `json:"payment"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return Event{}, fmt.Errorf("square: decode event: %w", err)
	}
	if raw.Type == "" {
		return Event{}, errors.New("square: event without a type")
	}
	return Event{ID: raw.EventID, Type: raw.Type, Payment: raw.Data.Object.Payment}, nil
}

// VerifySignature checks header against body: the base64 HMAC-SHA256, keyed with the
// subscription's signature key, of the notification URL followed by the raw body.
func VerifySignature(body []byte, notificationURL, header, key string) error {
	if key == "" || header == "" || notificationURL == "" {
		return ErrBadSignature
	}
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(notificationURL))
	mac.Write(body)
	want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(header)) {
		return ErrBadSignature
	}
	return nil
}
