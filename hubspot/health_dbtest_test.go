//go:build dbtest

package hubspot

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/connhealth"
)

// After an uninstall HubSpot still honours the cached access token but refuses the
// refresh token. Check must notice: it refreshes instead of trusting the cache.
func TestCheckNoticesAnUninstallWhileTheCachedTokenStillWorks(t *testing.T) {
	e := newPullEnv(t)
	var refused atomic.Bool
	e.svc = NewService(testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == tokenPath {
			if refused.Load() {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"status":"BAD_REFRESH_TOKEN"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"fresh","refresh_token":"tok","expires_in":1800}`))
			return
		}
		w.WriteHeader(http.StatusOK) // the cached token is still accepted for reads
		_, _ = w.Write([]byte(`{"results":[]}`))
	}), e.svc.cipher)

	require.NoError(t, e.svc.Check(e.ctx, e.pool))
	st, err := e.svc.Status(e.ctx, e.pool)
	require.NoError(t, err)
	assert.Nil(t, st.LostAt)

	refused.Store(true) // the app was uninstalled in HubSpot
	assert.ErrorIs(t, e.svc.Check(e.ctx, e.pool), ErrReauthRequired)
	st, err = e.svc.Status(e.ctx, e.pool)
	require.NoError(t, err)
	assert.NotNil(t, st.LostAt, "the connection is marked lost straight away")
}

// A deleted app or a rotated secret is StoneSuite's to fix: Check reports it as a
// refused app, the connection is not marked lost (Reconnect would fail), and the
// mark clears by itself once HubSpot accepts the app again.
func TestCheckKeepsARefusedAppApartFromAnUninstall(t *testing.T) {
	e := newPullEnv(t)
	var refused atomic.Bool
	refused.Store(true)
	e.svc = NewService(testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == tokenPath {
			if refused.Load() {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"status":"BAD_CLIENT_ID"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":"fresh","refresh_token":"tok","expires_in":1800}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[]}`))
	}), e.svc.cipher)

	assert.ErrorIs(t, e.svc.Check(e.ctx, e.pool), connhealth.ErrAppRefused)
	st, err := e.svc.Status(e.ctx, e.pool)
	require.NoError(t, err)
	assert.NotNil(t, st.AppRefusedAt)
	assert.Nil(t, st.LostAt, "the tenant is not told to reconnect")

	refused.Store(false)
	e.svc.Verify(e.ctx, e.pool) // never checked before, so a check is due
	st, err = e.svc.Status(e.ctx, e.pool)
	require.NoError(t, err)
	assert.Nil(t, st.AppRefusedAt, "a working check clears it by itself")
	assert.Nil(t, st.LostAt)
}
