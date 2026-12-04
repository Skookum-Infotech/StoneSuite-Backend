package controllers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"stonesuite-backend/hubspot"
	"stonesuite-backend/salesforce"
)

func TestCRMRecordStatusRejects(t *testing.T) {
	const id = "4318d1ba-a1b9-4d1d-9ce2-d1bc1cb48a18"
	tests := []struct {
		name, query string
		want        int
	}{
		{"no entity type", "?ids=" + id, http.StatusBadRequest},
		{"a type the CRMs do not sync", "?entityType=invoice&ids=" + id, http.StatusBadRequest},
		{"an id that is not one", "?entityType=lead&ids=" + id + ",7", http.StatusBadRequest},
		{"nobody signed in", "?entityType=lead&ids=" + id, http.StatusUnauthorized},
	}
	handlers := map[string]http.HandlerFunc{
		"hubspot":    NewHubSpotOps(hubspot.NewService(hubspot.NewClient(hubspot.Config{}), nil)).RecordStatus,
		"salesforce": NewSalesforceOps(salesforce.NewService(salesforce.NewClient(salesforce.Config{}), nil)).RecordStatus,
	}
	for crm, handler := range handlers {
		for _, tc := range tests {
			t.Run(crm+" "+tc.name, func(t *testing.T) {
				r := httptest.NewRequest(http.MethodGet, "/api/tenant/integrations/"+crm+"/record-status"+tc.query, nil)
				w := httptest.NewRecorder()
				handler(w, r)
				assert.Equal(t, tc.want, w.Code)
			})
		}
	}
}

func TestSalesforcePullRejects(t *testing.T) {
	handler := NewSalesforceOps(salesforce.NewService(salesforce.NewClient(salesforce.Config{}), nil)).Pull
	for query, want := range map[string]int{
		"":                    http.StatusBadRequest,
		"?entityType=invoice": http.StatusBadRequest,
		"?entityType=lead":    http.StatusUnauthorized,
	} {
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodPost, "/api/tenant/integrations/salesforce/pull"+query, nil))
		assert.Equal(t, want, w.Code, query)
	}
}

func TestCRMRecordIDs(t *testing.T) {
	const a, b = "4318d1ba-a1b9-4d1d-9ce2-d1bc1cb48a18", "64bf8169-5708-40e9-8066-fb5826013bc6"
	ids, ok := crmRecordIDs(" "+a+",,"+b+","+a, 100)
	assert.True(t, ok)
	assert.Equal(t, []string{a, b}, ids, "blanks and repeats are dropped, order kept")

	ids, ok = crmRecordIDs("", 100)
	assert.True(t, ok)
	assert.Empty(t, ids)

	ids, ok = crmRecordIDs(strings.ToUpper(a)+","+b, 1)
	assert.True(t, ok)
	assert.Equal(t, []string{a}, ids, "cut at the limit")
}

func TestSalesforceFail(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"another sync is running", salesforce.ErrSyncInProgress, http.StatusConflict},
		{"Salesforce refused", &salesforce.APIError{}, http.StatusBadGateway},
		{"not connected", salesforce.ErrNotConnected, http.StatusNotFound},
		{"anything else", assert.AnError, http.StatusInternalServerError},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			salesforceSyncFail(w, httptest.NewRequest(http.MethodPost, "/", nil), tc.err, "no")
			assert.Equal(t, tc.want, w.Code)
		})
	}
}
