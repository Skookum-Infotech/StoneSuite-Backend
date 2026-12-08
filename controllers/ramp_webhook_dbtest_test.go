//go:build dbtest

package controllers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/ramp"
	"stonesuite-backend/secret"
	"stonesuite-backend/tenancy"
)

type oneRampTenant struct{ tenant *tenancy.Tenant }

func (o oneRampTenant) TenantByID(_ context.Context, id string) (*tenancy.Tenant, error) {
	if id != o.tenant.ID {
		return nil, tenancy.ErrTenantNotFound
	}
	return o.tenant, nil
}

// The public route: only the tenant's own signed events are stored.
func TestRampWebhookReceive(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB-backed test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	cipher, err := secret.New(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	require.NoError(t, err)
	secretEnc, err := cipher.Encrypt("whsec")
	require.NoError(t, err)
	// Automatic sync off: the event is stored and nothing calls Ramp.
	for _, q := range []string{`DELETE FROM ramp_webhook_event`, `DELETE FROM ramp_connection`} {
		_, err = pool.Exec(ctx, q)
		require.NoError(t, err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO ramp_connection (id, business_id, entity_id, access_token_enc, refresh_token_enc,
		access_expires_at, auto_sync, webhook_id, webhook_secret_enc)
		VALUES (1, 'biz', 'ent', 'x', 'x', NOW(), FALSE, 'wh-1', $1)`, secretEnc)
	require.NoError(t, err)

	tenant := &tenancy.Tenant{ID: "t-1", Status: tenancy.StatusActive, MigrationStatus: tenancy.MigrationOK, DBName: "db"}
	h := NewRampWebhookOps(ramp.NewService(ramp.NewClient(ramp.Config{}), cipher), oneRampTenant{tenant},
		func(context.Context, *tenancy.Tenant) (*pgxpool.Pool, error) { return pool, nil })
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/webhooks/ramp/{tenant}", h.Receive)

	post := func(tenantID, body, signature string) int {
		r := httptest.NewRequest(http.MethodPost, "/api/webhooks/ramp/"+tenantID, strings.NewReader(body))
		r.Header.Set(ramp.SignatureHeader, signature)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code
	}
	signed := func(body string) string {
		mac := hmac.New(sha256.New, []byte("whsec"))
		mac.Write([]byte(body))
		return hex.EncodeToString(mac.Sum(nil))
	}
	stored := func() (n int) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM ramp_webhook_event`).Scan(&n))
		return n
	}

	event := fmt.Sprintf(`{"id":"evt-%s","type":"bills.paid","business_id":"biz","object":{"id":"b1"}}`,
		strconv.FormatInt(time.Now().UnixNano(), 36))
	assert.Equal(t, http.StatusNotFound, post("someone-else", event, signed(event)))
	assert.Equal(t, http.StatusUnauthorized, post("t-1", event, "deadbeef"))
	assert.Equal(t, http.StatusUnauthorized, post("t-1", event, ""))
	assert.Equal(t, http.StatusBadRequest, post("t-1", "not json", signed("not json")))
	assert.Zero(t, stored(), "nothing unsigned is stored")

	assert.Equal(t, http.StatusOK, post("t-1", event, signed(event)))
	assert.Equal(t, http.StatusOK, post("t-1", event, signed(event)), "a retry is acknowledged")
	assert.Equal(t, 1, stored())

	tenant.Status = "suspended"
	assert.Equal(t, http.StatusNotFound, post("t-1", event, signed(event)))
}
