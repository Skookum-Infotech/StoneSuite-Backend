//go:build dbtest

package ramp

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// When Ramp refuses StoneSuite's own app (deleted, or its secret rotated), the
// tenant did nothing and reconnecting cannot help: the status must say the app was
// refused, not that the tenant disconnected, and clear itself once Ramp accepts
// the app again.
func TestARefusedAppIsKeptApartFromADisconnect(t *testing.T) {
	e := newEnv(t)
	var refused atomic.Bool
	refused.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case tokenPath:
			if refused.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"fresh","refresh_token":"tok2","expires_in":3600}`))
		case apiPrefix + "/business":
			_, _ = w.Write([]byte(`{"id":"biz"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	e.svc.client.base = server.URL
	e.exec(`UPDATE ramp_connection SET access_expires_at = NOW() - INTERVAL '1 minute'`)

	e.svc.Verify(e.ctx, e.pool)
	st, err := e.svc.Status(e.ctx, e.pool)
	require.NoError(t, err)
	assert.NotNil(t, st.AppRefusedAt, "the app is marked refused")
	assert.Nil(t, st.LostAt, "the tenant is not told to reconnect")

	refused.Store(false) // the new secret reached the config
	e.exec(`UPDATE ramp_connection SET checked_at = NULL`)
	e.svc.Verify(e.ctx, e.pool)
	st, err = e.svc.Status(e.ctx, e.pool)
	require.NoError(t, err)
	assert.Nil(t, st.AppRefusedAt, "a working check clears it by itself")
	assert.Nil(t, st.LostAt)
}
