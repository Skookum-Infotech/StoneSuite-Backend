package controllers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"stonesuite-backend/hubspot"
)

func TestHubSpotRecordStatusRejects(t *testing.T) {
	const id = "4318d1ba-a1b9-4d1d-9ce2-d1bc1cb48a18"
	tests := []struct {
		name, query string
		want        int
	}{
		{"no entity type", "?ids=" + id, http.StatusBadRequest},
		{"a type HubSpot does not sync", "?entityType=invoice&ids=" + id, http.StatusBadRequest},
		{"an id that is not one", "?entityType=lead&ids=" + id + ",7", http.StatusBadRequest},
		{"nobody signed in", "?entityType=lead&ids=" + id, http.StatusUnauthorized},
	}
	h := NewHubSpotOps(hubspot.NewService(hubspot.NewClient(hubspot.Config{}), nil))
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/tenant/integrations/hubspot/record-status"+tc.query, nil)
			w := httptest.NewRecorder()
			h.RecordStatus(w, r)
			assert.Equal(t, tc.want, w.Code)
		})
	}
}

func TestHubSpotRecordIDs(t *testing.T) {
	const a, b = "4318d1ba-a1b9-4d1d-9ce2-d1bc1cb48a18", "64bf8169-5708-40e9-8066-fb5826013bc6"
	ids, ok := hubspotRecordIDs(" " + a + ",," + b + "," + a)
	assert.True(t, ok)
	assert.Equal(t, []string{a, b}, ids, "blanks and repeats are dropped, order kept")

	ids, ok = hubspotRecordIDs("")
	assert.True(t, ok)
	assert.Empty(t, ids)
}
