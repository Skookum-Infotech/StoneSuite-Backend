package controllers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"stonesuite-backend/quickbooks"
)

func TestRecordStatusRejectsAnUnknownEntityType(t *testing.T) {
	h := NewQuickBooksOps(quickbooks.NewService(quickbooks.NewClient(quickbooks.Config{}), nil))
	for _, query := range []string{"", "?entityType=", "?entityType=estimate", "?entityType=credit_application"} {
		t.Run(query, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/tenant/integrations/quickbooks/record-status"+query, nil)
			w := httptest.NewRecorder()
			h.RecordStatus(w, r)
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}

func TestRecordStatusNeedsASignedInUser(t *testing.T) {
	h := NewQuickBooksOps(quickbooks.NewService(quickbooks.NewClient(quickbooks.Config{}), nil))
	r := httptest.NewRequest(http.MethodGet, "/api/tenant/integrations/quickbooks/record-status?entityType=invoice&ids=1", nil)
	w := httptest.NewRecorder()
	h.RecordStatus(w, r)
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

// Every entity type the sync handles as a record has a permission to gate on, so a
// new one added to the sync cannot quietly be served with no grant check.
func TestRecordStatusResourcesCoverEveryRecordEntity(t *testing.T) {
	for _, et := range []string{
		quickbooks.EntityCustomer, quickbooks.EntityItem, quickbooks.EntityInvoice,
		quickbooks.EntityPayment, quickbooks.EntityCreditMemo, quickbooks.EntityRefund,
	} {
		assert.True(t, quickbooks.IsRecordEntity(et), et)
		_, ok := recordStatusResources[et]
		assert.True(t, ok, "%s has no permission resource", et)
	}
	assert.Len(t, recordStatusResources, 6)
}

func TestSyncRecordNeedsASignedInUser(t *testing.T) {
	h := NewQuickBooksOps(quickbooks.NewService(quickbooks.NewClient(quickbooks.Config{}), nil))
	r := httptest.NewRequest(http.MethodPost, "/api/tenant/integrations/quickbooks/sync/record", nil)
	w := httptest.NewRecorder()
	h.SyncRecord(w, r)
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestMatchedAccountsNeedsASignedInUser(t *testing.T) {
	h := NewQuickBooksOps(quickbooks.NewService(quickbooks.NewClient(quickbooks.Config{}), nil))
	r := httptest.NewRequest(http.MethodGet, "/api/tenant/integrations/quickbooks/accounts", nil)
	w := httptest.NewRecorder()
	h.MatchedAccounts(w, r)
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestClearAttentionNeedsASignedInUser(t *testing.T) {
	h := NewQuickBooksOps(quickbooks.NewService(quickbooks.NewClient(quickbooks.Config{}), nil))
	r := httptest.NewRequest(http.MethodPost, "/api/tenant/integrations/quickbooks/sync-log/clear", nil)
	w := httptest.NewRecorder()
	h.ClearAttention(w, r)
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}
