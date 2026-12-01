package controllers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/quickbooks"
	"stonesuite-backend/tenancy"
)

const webhookVerifier = "test-verifier-token"

// fakeRealmTenants is a tenant registry that owns no QuickBooks company, so the
// handler takes the "not ours" path without needing a database.
type fakeRealmTenants struct {
	listCalls int
	tenants   []tenancy.Tenant
}

func (f *fakeRealmTenants) TenantByID(context.Context, string) (*tenancy.Tenant, error) {
	return nil, tenancy.ErrTenantNotFound
}

func (f *fakeRealmTenants) ListTenants(context.Context) ([]tenancy.Tenant, error) {
	f.listCalls++
	return f.tenants, nil
}

func (f *fakeRealmTenants) TenantIDForQBORealm(context.Context, string) (string, error) {
	return "", tenancy.ErrRealmNotLinked
}

func (f *fakeRealmTenants) LinkQBORealm(context.Context, string, string, string) error { return nil }

func noPool(context.Context, *tenancy.Tenant) (*pgxpool.Pool, error) { return nil, nil }

func newTestWebhookOps(t *testing.T, token string) (*QuickBooksWebhookOps, *fakeRealmTenants) {
	t.Helper()
	tenants := &fakeRealmTenants{}
	svc := quickbooks.NewService(quickbooks.NewClient(quickbooks.Config{}), nil)
	return NewQuickBooksWebhookOps(svc, token, tenants, noPool), tenants
}

func postWebhook(h *QuickBooksWebhookOps, body, signature string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, QuickBooksWebhookPath, strings.NewReader(body))
	r.Header.Set(quickbooks.SignatureHeader, signature)
	w := httptest.NewRecorder()
	h.Receive(w, r)
	return w
}

func sign(token, body string) string {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte(body))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

const sampleNotification = `{"eventNotifications":[{"realmId":"93414","dataChangeEvent":{"entities":[` +
	`{"name":"Invoice","id":"149","operation":"Update","lastUpdated":"2026-12-01T10:00:00Z"}]}}]}`

func TestWebhookRejectsAnythingNotSignedByIntuit(t *testing.T) {
	h, _ := newTestWebhookOps(t, webhookVerifier)
	tests := []struct {
		name      string
		signature string
	}{
		{name: "no signature", signature: ""},
		{name: "a signature made with another token", signature: sign("not-our-token", sampleNotification)},
		{name: "a signature for a different body", signature: sign(webhookVerifier, "{}")},
		{name: "a header that is not base64", signature: "%%%"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := postWebhook(h, sampleNotification, tt.signature)
			assert.Equal(t, http.StatusUnauthorized, w.Code)
		})
	}
}

func TestWebhookIsOffWithoutAVerifierToken(t *testing.T) {
	h, _ := newTestWebhookOps(t, "")
	assert.False(t, h.Enabled())
	w := postWebhook(h, sampleNotification, sign(webhookVerifier, sampleNotification))
	// 503 and not 401: Intuit retries, and the events arrive once the secret is set.
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestWebhookAcknowledgesACompanyNobodyOwns(t *testing.T) {
	h, tenants := newTestWebhookOps(t, webhookVerifier)
	w := postWebhook(h, sampleNotification, sign(webhookVerifier, sampleNotification))
	// 200, so Intuit stops retrying a company we will never have.
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 1, tenants.listCalls, "an unknown realm rebuilds the index once")
}

func TestWebhookRebuildIsRateLimited(t *testing.T) {
	h, tenants := newTestWebhookOps(t, webhookVerifier)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }

	signature := sign(webhookVerifier, sampleNotification)
	require.Equal(t, http.StatusOK, postWebhook(h, sampleNotification, signature).Code)
	require.Equal(t, 1, tenants.listCalls)

	// A second unknown realm inside the cooldown must not open every tenant database again.
	now = now.Add(rebuildCooldown / 2)
	require.Equal(t, http.StatusOK, postWebhook(h, sampleNotification, signature).Code)
	assert.Equal(t, 1, tenants.listCalls)

	now = now.Add(rebuildCooldown)
	require.Equal(t, http.StatusOK, postWebhook(h, sampleNotification, signature).Code)
	assert.Equal(t, 2, tenants.listCalls, "the cooldown has passed, so one more rebuild is allowed")
}

func TestWebhookAnswerIsCompleteWithAContentLength(t *testing.T) {
	// A flushed body with no Content-Length is chunked, and a client may then wait
	// for the final chunk, which only goes out when the handler returns. Over a
	// real server, check the answer declares its own length.
	h, _ := newTestWebhookOps(t, webhookVerifier)
	body := `{"eventNotifications":[{"realmId":"nobody","dataChangeEvent":{"entities":[` +
		`{"name":"Invoice","id":"1","operation":"Update"}]}}]}`
	srv := httptest.NewServer(http.HandlerFunc(h.Receive))
	t.Cleanup(srv.Close)

	req, err := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set(quickbooks.SignatureHeader, sign(webhookVerifier, body))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Positive(t, resp.ContentLength, "an explicit Content-Length, not a chunked body")
	assert.Empty(t, resp.TransferEncoding)
}

func TestWebhookAcknowledgesABodyItCannotRead(t *testing.T) {
	h, _ := newTestWebhookOps(t, webhookVerifier)
	body := "this is not json"
	w := postWebhook(h, body, sign(webhookVerifier, body))
	// Signed by Intuit but unreadable; retrying would not help, so it is accepted.
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestWebhookAcknowledgesEntitiesWeDoNotSync(t *testing.T) {
	h, tenants := newTestWebhookOps(t, webhookVerifier)
	body := `{"eventNotifications":[{"realmId":"93414","dataChangeEvent":{"entities":[` +
		`{"name":"Estimate","id":"7","operation":"Create"}]}}]}`
	w := postWebhook(h, body, sign(webhookVerifier, body))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Zero(t, tenants.listCalls, "nothing to do, so the tenant registry is never opened")
}
