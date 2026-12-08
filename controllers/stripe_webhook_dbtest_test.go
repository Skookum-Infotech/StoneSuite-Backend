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
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/secret"
	"stonesuite-backend/stripe"
	"stonesuite-backend/tenancy"
)

type oneStripeTenant struct{ id string }

func (o oneStripeTenant) TenantByID(_ context.Context, id string) (*tenancy.Tenant, error) {
	if id != o.id {
		return nil, tenancy.ErrTenantNotFound
	}
	return &tenancy.Tenant{ID: o.id, Status: tenancy.StatusActive, MigrationStatus: tenancy.MigrationOK, DBName: "x"}, nil
}

func TestStripeWebhook_Receive_DB(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB-backed test")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	const tenantID, signing = "stripe-webhook-tenant", "whsec_handler_test"
	cipher, err := secret.New(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	require.NoError(t, err)
	enc, err := cipher.Encrypt(signing)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM stripe_connection`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO stripe_connection (id, tenant_id, secret_key_enc, mode, webhook_secret_enc)
		VALUES (1, $1, 'unused', 'test', $2)`, tenantID, enc)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM stripe_connection`) })

	h := NewStripeWebhookOps(stripe.NewService(stripe.NewClient(stripe.Config{}), cipher), nil,
		oneStripeTenant{tenantID},
		func(context.Context, *tenancy.Tenant) (*pgxpool.Pool, error) { return pool, nil }, nil)

	// A sale StoneSuite did not set up: accepted, nothing to record.
	body := `{"id":"evt_1","type":"checkout.session.completed","data":{"object":{"id":"cs_1",
		"payment_status":"paid","payment_intent":"pi_1","amount_total":100,"currency":"usd"}}}`
	signed := func(secretValue string) string {
		at := time.Now().Unix()
		mac := hmac.New(sha256.New, []byte(secretValue))
		fmt.Fprintf(mac, "%d.%s", at, body)
		return fmt.Sprintf("t=%d,v1=%s", at, hex.EncodeToString(mac.Sum(nil)))
	}
	cases := []struct {
		name, tenant, signature string
		want                    int
	}{
		{"signed by the tenant's Stripe", tenantID, signed(signing), http.StatusOK},
		{"signed by someone else", tenantID, signed("whsec_other"), http.StatusUnauthorized},
		{"unsigned", tenantID, "", http.StatusUnauthorized},
		{"unknown tenant", "nobody", signed(signing), http.StatusNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, stripe.WebhookPathPrefix+c.tenant, strings.NewReader(body))
			r.SetPathValue("tenant", c.tenant)
			r.Header.Set(stripe.SignatureHeader, c.signature)
			w := httptest.NewRecorder()
			h.Receive(w, r)
			assert.Equal(t, c.want, w.Code, w.Body.String())
		})
	}
}
