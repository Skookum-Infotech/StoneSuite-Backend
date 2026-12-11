package connhealth

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A refused app (deleted, or its secret rotated) must not read as a tenant
// disconnect, and a tenant disconnect must not read as a refused app.
func TestRefusesApp(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"oauth bad client", http.StatusUnauthorized, `{"error":"invalid_client"}`, true},
		{"401 without a body", http.StatusUnauthorized, ``, true},
		{"salesforce bad client secret", http.StatusBadRequest, `{"error":"invalid_client","error_description":"invalid client credentials"}`, true},
		{"salesforce unknown client id", http.StatusBadRequest, `{"error":"invalid_client_id","error_description":"client identifier invalid"}`, true},
		{"hubspot unknown client id", http.StatusBadRequest, `{"status":"BAD_CLIENT_ID","message":"missing or unknown client id"}`, true},
		{"revoked grant", http.StatusBadRequest, `{"error":"invalid_grant"}`, false},
		{"hubspot revoked refresh token", http.StatusBadRequest, `{"status":"BAD_REFRESH_TOKEN"}`, false},
		{"ramp revoked refresh token", http.StatusBadRequest, `{"error_v2":{"error_code":"DEVELOPER_7012","message":"grant or refresh token is invalid"}}`, false},
		{"forbidden", http.StatusForbidden, `{}`, false},
		{"server error", http.StatusInternalServerError, `oops`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, RefusesApp(tt.status, []byte(tt.body)))
		})
	}
}
