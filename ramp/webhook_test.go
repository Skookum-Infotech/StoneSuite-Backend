package ramp

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sign(secret string, body []byte) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return mac.Sum(nil)
}

func TestSignatureMatches(t *testing.T) {
	body := []byte(`{"id":"evt_1","type":"bills.paid","object":{"id":"b1"}}`)
	sum := sign("whsec", body)
	cases := []struct {
		name      string
		secret    string
		signature string
		want      bool
	}{
		{"hex", "whsec", hex.EncodeToString(sum), true},
		{"hex with spaces", "whsec", " " + hex.EncodeToString(sum) + " ", true},
		{"base64", "whsec", base64.StdEncoding.EncodeToString(sum), true},
		{"sha256= prefix", "whsec", "sha256=" + hex.EncodeToString(sum), true},
		{"other secret", "other", hex.EncodeToString(sum), false},
		{"other body", "whsec", hex.EncodeToString(sign("whsec", []byte("{}"))), false},
		{"empty signature", "whsec", "", false},
		{"no secret", "", hex.EncodeToString(sum), false},
		{"garbage", "whsec", "not-a-signature", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, signatureMatches(c.secret, body, c.signature))
		})
	}
}

func TestParseWebhook(t *testing.T) {
	e, err := ParseWebhook([]byte(`{"id":"evt_1","type":"bills.paid","business_id":"biz","created_at":"2026-12-08T10:00:00Z","object":{"id":"b1"}}`))
	require.NoError(t, err)
	assert.Equal(t, "evt_1", e.ID)
	assert.Equal(t, "bills.paid", e.Type)
	assert.Equal(t, "biz", e.BusinessID)
	assert.Equal(t, "b1", e.Object.ID)
	assert.False(t, e.IsVerification())

	v, err := ParseWebhook([]byte(`{"type":"webhooks.verification","challenge":"ramp_challenge_x"}`))
	require.NoError(t, err)
	assert.True(t, v.IsVerification())
	assert.Equal(t, "ramp_challenge_x", v.Challenge)

	_, err = ParseWebhook([]byte(`{"id":"evt_2"}`))
	assert.Error(t, err, "an event without a type")
	_, err = ParseWebhook([]byte(`not json`))
	assert.Error(t, err)
}

func TestWebhookURL(t *testing.T) {
	cases := []struct {
		base, tenant, want string
	}{
		{"https://stonesuite-backend.fly.dev", "t-1", "https://stonesuite-backend.fly.dev/api/webhooks/ramp/t-1"},
		{"https://x.trycloudflare.com/", "t-1", "https://x.trycloudflare.com/api/webhooks/ramp/t-1"},
		{"http://stonesuite-backend.fly.dev", "t-1", ""}, // Ramp only calls HTTPS
		{"https://localhost:8080", "t-1", ""},
		{"https://127.0.0.1", "t-1", ""},
		{"https://api.localhost", "t-1", ""},
		{"", "t-1", ""},
		{"https://stonesuite-backend.fly.dev", "", ""},
	}
	for _, c := range cases {
		s := NewService(NewClient(Config{WebhookBaseURL: c.base}), nil)
		assert.Equal(t, c.want, s.webhookURL(c.tenant), "%q %q", c.base, c.tenant)
	}
}
