package quickbooks

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testVerifier = "v3rifi3r-t0k3n"

// signWebhook is what Intuit does: base64 of HMAC-SHA256 over the raw body.
func signWebhook(t *testing.T, token string, body []byte) string {
	t.Helper()
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write(body)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func TestVerifyWebhookSignature(t *testing.T) {
	body := []byte(`{"eventNotifications":[]}`)
	good := signWebhook(t, testVerifier, body)

	tests := []struct {
		name     string
		token    string
		body     []byte
		header   string
		wantErr  error
	}{
		{name: "a signature Intuit made", token: testVerifier, body: body, header: good},
		{name: "spaces around the header are tolerated", token: testVerifier, body: body, header: "  " + good + "\n"},
		{name: "another token", token: "someone-else", body: body, header: good, wantErr: ErrBadSignature},
		{name: "a body changed in flight", token: testVerifier, body: []byte(`{"eventNotifications":[{}]}`), header: good, wantErr: ErrBadSignature},
		{name: "no header", token: testVerifier, body: body, header: "", wantErr: ErrBadSignature},
		{name: "a header that is not base64", token: testVerifier, body: body, header: "!!!not base64!!!", wantErr: ErrBadSignature},
		{name: "the right digest in the wrong encoding", token: testVerifier, body: body, header: "0123456789abcdef", wantErr: ErrBadSignature},
		{name: "no verifier token configured", token: "", body: body, header: good, wantErr: ErrNotConfigured},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := VerifyWebhookSignature(tt.token, tt.body, tt.header)
			if tt.wantErr == nil {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, tt.wantErr)
		})
	}
}

func TestParseWebhookReadsTheEntitiesWeSync(t *testing.T) {
	body := []byte(`{"eventNotifications":[{"realmId":"93414","dataChangeEvent":{"entities":[
		{"name":"Payment","id":"150","operation":"Create","lastUpdated":"2026-12-01T10:00:00-07:00"},
		{"name":"Customer","id":"58","operation":"Update","lastUpdated":"2026-12-01T09:00:00-07:00"},
		{"name":"Invoice","id":"149","operation":"Update","lastUpdated":"2026-12-01T09:30:00-07:00"}
	]}}]}`)

	events, err := ParseWebhook(body)
	require.NoError(t, err)
	require.Len(t, events, 3)

	// AutoSync's order: a customer before the invoice that names it, and the
	// payment that settles the invoice after it.
	assert.Equal(t, []string{EntityCustomer, EntityInvoice, EntityPayment},
		[]string{events[0].EntityType, events[1].EntityType, events[2].EntityType})
	assert.Equal(t, []string{"58", "149", "150"},
		[]string{events[0].QBOID, events[1].QBOID, events[2].QBOID})
	assert.Equal(t, "93414", events[0].RealmID)
	assert.Equal(t, "Update", events[0].Operation)
	assert.True(t, events[0].LastUpdated.Equal(time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC)))
}

func TestParseWebhookLeavesOutWhatWeCannotUse(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "an entity this integration does not sync", body: `{"eventNotifications":[{"realmId":"1","dataChangeEvent":{"entities":[{"name":"Estimate","id":"7","operation":"Create"}]}}]}`},
		{name: "an entity with no id", body: `{"eventNotifications":[{"realmId":"1","dataChangeEvent":{"entities":[{"name":"Invoice","id":"","operation":"Create"}]}}]}`},
		{name: "a notification with no realm", body: `{"eventNotifications":[{"realmId":"","dataChangeEvent":{"entities":[{"name":"Invoice","id":"3"}]}}]}`},
		{name: "no notifications at all", body: `{"eventNotifications":[]}`},
		{name: "a payload in a shape we do not know", body: `{"specversion":"1.0","type":"com.intuit.quickbooks.accounting"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			events, err := ParseWebhook([]byte(tt.body))
			assert.NoError(t, err, "an unusable notification is acknowledged, not an error")
			assert.Empty(t, events)
		})
	}
}

func TestParseWebhookRejectsUnreadableBody(t *testing.T) {
	_, err := ParseWebhook([]byte("not json at all"))
	assert.Error(t, err)
}

func TestParseWebhookOrdersSameEntityOldestEditFirst(t *testing.T) {
	body := []byte(`{"eventNotifications":[{"realmId":"1","dataChangeEvent":{"entities":[
		{"name":"Invoice","id":"20","operation":"Update","lastUpdated":"2026-12-01T12:00:00Z"},
		{"name":"Invoice","id":"10","operation":"Update","lastUpdated":"2026-12-01T11:00:00Z"}
	]}}]}`)
	events, err := ParseWebhook(body)
	require.NoError(t, err)
	assert.Equal(t, []string{"10", "20"}, []string{events[0].QBOID, events[1].QBOID})
}

func TestPullTargetIDClause(t *testing.T) {
	assert.Equal(t, "Id in ('130', '131')", pullTarget{"130", "131"}.idClause())
	assert.False(t, pullTarget(nil).targeted())
	assert.True(t, pullTarget{"1"}.targeted())
}

func TestPullTargetIDClauseEscapesQuotes(t *testing.T) {
	// Ids come from a signed Intuit payload, but the query is still built by
	// quoting rather than trusting them.
	assert.NotContains(t, pullTarget{`1' or '1'='1`}.idClause(), `'1'='1'`)
}

func TestPullTargetChunk(t *testing.T) {
	ids := make(pullTarget, maxPullTargetIDs+3)
	for i := range ids {
		ids[i] = "x"
	}
	chunks := ids.chunk()
	require.Len(t, chunks, 2)
	assert.Len(t, chunks[0], maxPullTargetIDs)
	assert.Len(t, chunks[1], 3)
	assert.Empty(t, pullTarget(nil).chunk())
}
