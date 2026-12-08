package stripe

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sign(secret string, at time.Time, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = fmt.Fprintf(mac, "%d.", at.Unix()) // hash writes never fail
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestVerifySignature(t *testing.T) {
	const secret = "whsec_unit_test"
	now := time.Unix(1_800_000_000, 0)
	body := []byte(`{"id":"evt_1"}`)
	header := func(at time.Time, sigs ...string) string {
		h := fmt.Sprintf("t=%d", at.Unix())
		for _, s := range sigs {
			h += ",v1=" + s
		}
		return h
	}
	good := sign(secret, now, body)
	cases := []struct {
		name   string
		header string
		secret string
		ok     bool
	}{
		{"valid", header(now, good), secret, true},
		{"valid among several signatures", header(now, "00ff", good), secret, true},
		{"wrong secret", header(now, good), "whsec_other", false},
		{"tampered body signature", header(now, sign(secret, now, []byte(`{}`))), secret, false},
		{"too old", header(now.Add(-10*time.Minute), sign(secret, now.Add(-10*time.Minute), body)), secret, false},
		{"no timestamp", "v1=" + good, secret, false},
		{"empty header", "", secret, false},
		{"empty secret never passes", header(now, sign("", now, body)), "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := VerifySignature(body, c.header, c.secret, now)
			if c.ok {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, ErrBadSignature)
			}
		})
	}
}

func TestParseEvent(t *testing.T) {
	body := []byte(`{"id":"evt_1","type":"checkout.session.completed","livemode":false,
		"data":{"object":{"id":"cs_1","object":"checkout.session","payment_status":"paid","payment_intent":"pi_1",
		"amount_total":12550,"currency":"usd","payment_link":"plink_1","metadata":{"erp_invoice_id":"inv-uuid"}}}}`)
	ev, err := ParseEvent(body)
	require.NoError(t, err)
	assert.Equal(t, "evt_1", ev.ID)
	assert.Equal(t, EventSessionCompleted, ev.Type)
	assert.Equal(t, "pi_1", ev.Session.PaymentIntent)
	assert.Equal(t, int64(12550), ev.Session.AmountTotal)
	assert.Equal(t, "plink_1", ev.Session.PaymentLink)
	assert.Equal(t, "inv-uuid", ev.Session.Metadata[metaInvoiceID])

	_, err = ParseEvent([]byte(`not json`))
	assert.Error(t, err)
	_, err = ParseEvent([]byte(`{"data":{}}`))
	assert.Error(t, err, "an event without a type is unusable")
}

func TestEventMovesMoney(t *testing.T) {
	cases := []struct {
		name, eventType, paymentStatus string
		want                           bool
	}{
		{"card paid", EventSessionCompleted, "paid", true},
		{"bank debit still pending", EventSessionCompleted, "unpaid", false},
		{"bank debit cleared", EventAsyncSucceeded, "paid", true},
		{"bank debit failed", EventAsyncFailed, "unpaid", false},
		{"unrelated event", "invoice.paid", "paid", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ev := Event{Type: c.eventType, Session: Session{PaymentStatus: c.paymentStatus}}
			assert.Equal(t, c.want, ev.Paid())
		})
	}
}
