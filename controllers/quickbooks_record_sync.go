package controllers

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"stonesuite-backend/authz"
	"stonesuite-backend/middleware"
	"stonesuite-backend/quickbooks"
)

type qboRecordSyncRequest struct {
	EntityType string `json:"entityType"`
	ID         string `json:"id"`
}

// SyncRecord POST /api/tenant/integrations/quickbooks/sync/record
// body {"entityType":"invoice","id":"<uuid>"} (integration:configure).
//
// Syncs that one record with QuickBooks, linking whatever it points at that QuickBooks
// does not have yet first (an invoice's customer and items, say). It answers with what
// the run did and where the record stands afterwards, so the page can say "Synced" or
// give the reason it was not sent. A record that cannot be sent is not an error: it is
// answered with its state and reason, like any other sync.
func (h *QuickBooksOps) SyncRecord(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authQBO(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	payload, err := middleware.GetUserFromContext(r.Context())
	if err != nil || payload.ID == "" {
		fail(w, http.StatusUnauthorized, "Authentication required.")
		return
	}
	var req qboRecordSyncRequest
	if _, ok := readJSONBody(w, r, &req); !ok {
		return
	}
	req.EntityType, req.ID = strings.TrimSpace(req.EntityType), strings.TrimSpace(req.ID)
	if !quickbooks.IsRecordEntity(req.EntityType) {
		fail(w, http.StatusBadRequest, "entityType must be one of customer, item, invoice, payment, credit_memo or refund.")
		return
	}
	if req.ID == "" {
		fail(w, http.StatusBadRequest, "id is required.")
		return
	}

	res, err := h.svc.SyncRecord(r.Context(), pool, req.EntityType, req.ID, payload.ID)
	if err != nil {
		var apiErr *quickbooks.APIError
		switch {
		case errors.Is(err, quickbooks.ErrRecordNotFound):
			fail(w, http.StatusNotFound, "Record not found.")
		case errors.As(err, &apiErr):
			slog.Warn("quickbooks record sync rejected", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
			fail(w, http.StatusBadGateway, "QuickBooks rejected the request. See recent activity for details.")
		default:
			qboFail(w, r, err, "Failed to sync this record with QuickBooks.")
		}
		return
	}
	statuses, err := quickbooks.RecordStatuses(r.Context(), pool, req.EntityType, []string{req.ID})
	if err != nil {
		qboFail(w, r, err, "Failed to load QuickBooks sync status.")
		return
	}
	var record *quickbooks.RecordStatus
	if len(statuses) > 0 {
		record = &statuses[0]
		if record.State == quickbooks.RecordNotSynced && record.Message == "" {
			why, err := quickbooks.WaitingReason(r.Context(), pool, req.EntityType, req.ID)
			if err != nil {
				qboFail(w, r, err, "Failed to load QuickBooks sync status.")
				return
			}
			record.Message = why
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "result": res, "record": record})
}
