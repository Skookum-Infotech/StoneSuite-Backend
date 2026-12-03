package controllers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"stonesuite-backend/hubspot"
	"stonesuite-backend/tenancy"
)

const (
	hubspotHookPath = "/api/webhooks/hubspot"
	hubspotHookBase = "https://api.test"
	hubspotHookBody = `[{"portalId":33,"objectId":5,"subscriptionType":"contact.propertyChange","propertyName":"phone"}]`
)

// fakeHubTenants owns no HubSpot account, or fails with err.
type fakeHubTenants struct {
	err    error
	looked []int64
}

func (f *fakeHubTenants) TenantByID(context.Context, string) (*tenancy.Tenant, error) {
	return nil, tenancy.ErrTenantNotFound
}

func (f *fakeHubTenants) TenantIDForHubSpotHub(_ context.Context, hubID int64) (string, error) {
	f.looked = append(f.looked, hubID)
	if f.err != nil {
		return "", f.err
	}
	return "", tenancy.ErrHubNotLinked
}

func TestHubSpotWebhookReceive(t *testing.T) {
	configured := hubspot.Config{ClientID: "id", ClientSecret: "sec", RedirectURI: "https://app.test/cb"}
	tests := []struct {
		name       string
		cfg        hubspot.Config
		body       string
		secret     string
		lookupErr  error
		wantStatus int
		wantLooked []int64
	}{
		{"not configured", hubspot.Config{}, hubspotHookBody, "sec", nil, http.StatusServiceUnavailable, nil},
		{"not signed by HubSpot", configured, hubspotHookBody, "other", nil, http.StatusUnauthorized, nil},
		{"an account nobody owns is acknowledged", configured, hubspotHookBody, "sec", nil, http.StatusOK, []int64{33}},
		{"an unreadable body is acknowledged", configured, `{`, "sec", nil, http.StatusOK, nil},
		{"a failed lookup is retried by HubSpot", configured, hubspotHookBody, "sec", errors.New("db down"),
			http.StatusInternalServerError, []int64{33}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tenants := &fakeHubTenants{err: tc.lookupErr}
			h := NewHubSpotWebhookOps(hubspot.NewService(hubspot.NewClient(tc.cfg), nil), hubspotHookBase+"/", tenants, noPool)
			ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
			r := httptest.NewRequest(http.MethodPost, hubspotHookPath, strings.NewReader(tc.body))
			r.Header.Set(hubspot.TimestampHeader, ts)
			r.Header.Set(hubspot.SignatureHeader, sign(tc.secret, http.MethodPost+hubspotHookBase+hubspotHookPath+tc.body+ts))
			w := httptest.NewRecorder()
			h.Receive(w, r)
			assert.Equal(t, tc.wantStatus, w.Code)
			assert.Equal(t, tc.wantLooked, tenants.looked)
		})
	}
}
