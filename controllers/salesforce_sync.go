package controllers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"stonesuite-backend/authz"
	"stonesuite-backend/middleware"
	"stonesuite-backend/salesforce"
)

// salesforceSyncTimeout bounds one Sync now run (at most salesforce.MaxPushPerRun records).
const salesforceSyncTimeout = 10 * time.Minute

// salesforceSyncFail maps a sync error to an HTTP response. Salesforce refusing a call
// is a 502 whose detail is in the sync log.
func salesforceSyncFail(w http.ResponseWriter, r *http.Request, err error, serverMsg string) {
	var apiErr *salesforce.APIError
	if errors.As(err, &apiErr) {
		slog.Warn("salesforce sync rejected", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusBadGateway, "Salesforce rejected the request. See recent activity for details.")
		return
	}
	salesforceFail(w, r, err, serverMsg)
}

// Sync POST /api/tenant/integrations/salesforce/sync — pushes every lead,
// prospect and customer that changed since its last push (integration:configure).
func (h *SalesforceOps) Sync(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authSalesforce(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	// A run is not cut short when the browser drops the request (page closed or
	// reloaded): half a run is still correct, but finishing it saves a re-run.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), salesforceSyncTimeout)
	defer cancel()
	res, err := h.svc.SyncAll(ctx, pool)
	if err != nil {
		salesforceSyncFail(w, r, err, "Failed to sync with Salesforce.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "result": res})
}

// Pull POST /api/tenant/integrations/salesforce/pull?entityType= — brings in what
// changed in Salesforce. The app calls it when someone opens leads, prospects or
// customers, so it needs only permission to view them. It looks at Salesforce at most
// once every couple of minutes per tenant, and not at all while automatic sync is off;
// changed says whether the page should load its records again.
func (h *SalesforceOps) Pull(w http.ResponseWriter, r *http.Request) {
	pool, ok := crmViewer(w, r)
	if !ok {
		return
	}
	// As for Sync: moving to another page does not cut the look short.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), salesforceSyncTimeout)
	defer cancel()
	changed, err := h.svc.PullIfDue(ctx, pool)
	if err != nil {
		salesforceSyncFail(w, r, err, "Failed to look for changes in Salesforce.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "changed": changed})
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
	req.ID = strings.TrimSpace(req.ID)
	if !validUUID(req.ID) {
		fail(w, http.StatusBadRequest, "id must be a record id.")
		return
	}
	res, err := h.svc.SyncRecord(r.Context(), pool, req.ID)
	switch {
	case errors.Is(err, salesforce.ErrRecordNotFound):
		fail(w, http.StatusNotFound, "That record was not found.")
		return
	case errors.Is(err, salesforce.ErrNothingToSync):
		fail(w, http.StatusUnprocessableEntity, "Add an email or a name to this record before sending it to Salesforce.")
		return
	case err != nil:
		salesforceSyncFail(w, r, err, "Failed to sync this record with Salesforce.")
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

type salesforceAutoSyncRequest struct {
	Enabled *bool `json:"enabled"`
}

// SetAutoSync PUT /api/tenant/integrations/salesforce/auto-sync — switches
// automatic syncing on or off (integration:configure). Answers with the refreshed status.
func (h *SalesforceOps) SetAutoSync(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authSalesforce(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	var req salesforceAutoSyncRequest
	if _, ok := readJSONBody(w, r, &req); !ok {
		return
	}
	if req.Enabled == nil {
		fail(w, http.StatusBadRequest, "enabled is required.")
		return
	}
	if err := h.svc.SetAutoSync(r.Context(), pool, *req.Enabled); err != nil {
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
