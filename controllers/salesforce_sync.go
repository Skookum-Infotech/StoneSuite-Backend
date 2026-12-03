package controllers

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"stonesuite-backend/authz"
	"stonesuite-backend/middleware"
	"stonesuite-backend/salesforce"
)

// Sync POST /api/tenant/integrations/salesforce/sync — pushes every lead,
// prospect and customer that changed since its last push (integration:configure).
func (h *SalesforceOps) Sync(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authSalesforce(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	res, err := h.svc.SyncAll(r.Context(), pool)
	if err != nil {
		salesforceFail(w, r, err, "Failed to sync with Salesforce.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "result": res})
}

type salesforceSyncRecordRequest struct {
	ID string `json:"id"`
}

// SyncRecord POST /api/tenant/integrations/salesforce/sync/record — pushes one
// record now (integration:configure).
func (h *SalesforceOps) SyncRecord(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authSalesforce(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	var req salesforceSyncRecordRequest
	if _, ok := readJSONBody(w, r, &req); !ok {
		return
	}
	if req.ID == "" {
		fail(w, http.StatusBadRequest, "id is required.")
		return
	}
	res, err := h.svc.SyncRecord(r.Context(), pool, req.ID)
	switch {
	case errors.Is(err, salesforce.ErrRecordNotFound):
		fail(w, http.StatusNotFound, "That record was not found.")
		return
	case errors.Is(err, salesforce.ErrNothingToSync):
		fail(w, http.StatusBadRequest, "This record has no email or name to sync.")
		return
	case err != nil:
		salesforceFail(w, r, err, "Failed to sync this record with Salesforce.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "result": res})
}

// Log GET /api/tenant/integrations/salesforce/log — recent sync activity (integration:read).
func (h *SalesforceOps) Log(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authSalesforce(w, r, authz.ActionRead)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	entries, err := salesforce.RecentLog(r.Context(), pool, limit)
	if err != nil {
		slog.Error("salesforce log load failed", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusInternalServerError, "Failed to load the Salesforce sync log.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "entries": entries})
}

// SetAutoSync PUT /api/tenant/integrations/salesforce/auto-sync — switches
// automatic syncing on or off (integration:configure). Answers with the refreshed status.
func (h *SalesforceOps) SetAutoSync(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authSalesforce(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if _, ok := readJSONBody(w, r, &req); !ok {
		return
	}
	if err := h.svc.SetAutoSync(r.Context(), pool, req.Enabled); err != nil {
		salesforceFail(w, r, err, "Failed to change automatic syncing.")
		return
	}
	st, err := h.svc.Status(r.Context(), pool)
	if err != nil {
		salesforceFail(w, r, err, "Failed to load Salesforce status.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": st})
}
