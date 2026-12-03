package hubspot

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testHookURL = "https://api.test/api/webhooks/hubspot"

func signHook(secret, method, url, body, ts string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(method + url + body + ts))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func TestVerifyWebhook(t *testing.T) {
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	svc := NewService(NewClient(Config{ClientID: "id", ClientSecret: "sec", RedirectURI: "https://app.test/cb"}), nil)
	svc.now = func() time.Time { return now }
	stamp := func(at time.Time) string { return strconv.FormatInt(at.UnixMilli(), 10) }
	body := `[{"portalId":1}]`

	tests := []struct {
		name string
		ts   string
		sig  string
		ok   bool
	}{
		{"signed by us", stamp(now), signHook("sec", http.MethodPost, testHookURL, body, stamp(now)), true},
		{"another secret", stamp(now), signHook("other", http.MethodPost, testHookURL, body, stamp(now)), false},
		{"another body", stamp(now), signHook("sec", http.MethodPost, testHookURL, "[]", stamp(now)), false},
		{"another url", stamp(now), signHook("sec", http.MethodPost, "https://evil.test/", body, stamp(now)), false},
		{"too old", stamp(now.Add(-6 * time.Minute)),
			signHook("sec", http.MethodPost, testHookURL, body, stamp(now.Add(-6*time.Minute))), false},
		{"no signature", stamp(now), "", false},
		{"not base64", stamp(now), "***", false},
		{"no timestamp", "", signHook("sec", http.MethodPost, testHookURL, body, ""), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// The second candidate is the one HubSpot signed, as behind a proxy.
			err := svc.VerifyWebhook(http.MethodPost, []string{"http://localhost:8080/api/webhooks/hubspot", testHookURL},
				[]byte(body), tc.ts, tc.sig)
			if tc.ok {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, ErrBadSignature)
			}
		})
	}
}

func TestParseWebhook(t *testing.T) {
	tests := []struct {
		name string
		body string
		want []WebhookEvent
	}{
		{"several properties of one contact are one event", `[
			{"portalId":33,"objectId":1246965,"subscriptionType":"contact.propertyChange","propertyName":"phone"},
			{"portalId":33,"objectId":1246965,"subscriptionType":"contact.propertyChange","propertyName":"city"}]`,
			[]WebhookEvent{{HubID: "33", HSID: "1246965"}}},
		{"the same id in two accounts is two events", `[
			{"portalId":33,"objectId":5,"subscriptionType":"contact.deletion"},
			{"portalId":44,"objectId":5,"subscriptionType":"contact.deletion"}]`,
			[]WebhookEvent{{HubID: "33", HSID: "5"}, {HubID: "44", HSID: "5"}}},
		{"newer event format", `[{"portalId":33,"objectId":5,"objectTypeId":"0-1","subscriptionType":"object.propertyChange"}]`,
			[]WebhookEvent{{HubID: "33", HSID: "5"}}},
		{"companies are ignored", `[
			{"portalId":33,"objectId":5,"subscriptionType":"company.propertyChange"},
			{"portalId":33,"objectId":5,"objectTypeId":"0-2","subscriptionType":"object.propertyChange"}]`, nil},
		{"merge into a new id", `[{"portalId":33,"subscriptionType":"contact.merge","primaryObjectId":1,"mergedObjectIds":[2],"newObjectId":9}]`,
			[]WebhookEvent{{HubID: "33", HSID: "1", MergedInto: "9"}, {HubID: "33", HSID: "2", MergedInto: "9"}, {HubID: "33", HSID: "9"}}},
		{"merge keeping the primary", `[{"portalId":33,"subscriptionType":"contact.merge","primaryObjectId":1,"mergedObjectIds":[1,2]}]`,
			[]WebhookEvent{{HubID: "33", HSID: "2", MergedInto: "1"}, {HubID: "33", HSID: "1"}}},
		{"an edit then a merge of one contact", `[
			{"portalId":33,"objectId":2,"subscriptionType":"contact.propertyChange"},
			{"portalId":33,"subscriptionType":"contact.merge","primaryObjectId":1,"mergedObjectIds":[2]}]`,
			[]WebhookEvent{{HubID: "33", HSID: "2", MergedInto: "1"}, {HubID: "33", HSID: "1"}}},
		{"no ids", `[{"subscriptionType":"contact.propertyChange"}]`, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseWebhook([]byte(tc.body))
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
	_, err := ParseWebhook([]byte(`{"not":"an array"}`))
	assert.Error(t, err)
}
