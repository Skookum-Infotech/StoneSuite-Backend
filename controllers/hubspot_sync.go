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
	"stonesuite-backend/hubspot"
	"stonesuite-backend/middleware"
)

// hubspotSyncTimeout bounds one Sync now run (at most hubspot.MaxPushPerRun records).
const hubspotSyncTimeout = 10 * time.Minute

// hubspotSyncFail maps a sync error to an HTTP response. HubSpot refusing a call
// is a 502 whose detail is in the sync log.
func hubspotSyncFail(w http.ResponseWriter, r *http.Request, err error, serverMsg string) {
	var apiErr *hubspot.APIError
	if errors.As(err, &apiErr) {
		slog.Warn("hubspot sync rejected", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusBadGateway, "HubSpot rejected the request. See recent activity for details.")
		return
	}
	hubspotFail(w, r, err, serverMsg)
}

// Sync POST /api/tenant/integrations/hubspot/sync (integration:configure).
// Pushes every lead, prospect and customer that changed since its last push, at
// most hubspot.MaxPushPerRun per call. Per-record problems do not fail the request;
// they are counted in the result and written to the sync log.
func (h *HubSpotOps) Sync(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authHubSpot(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	// A run is not cut short when the browser drops the request (page closed or
	// reloaded): half a run is still correct, but finishing it saves a re-run.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), hubspotSyncTimeout)
	defer cancel()
	res, err := h.svc.SyncAll(ctx, pool)
	if err != nil {
		hubspotSyncFail(w, r, err, "Failed to sync with HubSpot.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "result": res})
}

type hubspotAutoSyncRequest struct {
	Enabled *bool `json:"enabled"`
}

// SetAutoSync PUT /api/tenant/integrations/hubspot/auto-sync  body {"enabled":bool}
// (integration:configure). Switches automatic pushing on or off and answers with
// the refreshed connection status.
func (h *HubSpotOps) SetAutoSync(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authHubSpot(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	var req hubspotAutoSyncRequest
	if _, ok := readJSONBody(w, r, &req); !ok {
		return
	}
	if req.Enabled == nil {
		fail(w, http.StatusBadRequest, "enabled is required.")
		return
	}
	if err := h.svc.SetAutoSync(r.Context(), pool, *req.Enabled); err != nil {
		hubspotFail(w, r, err, "Failed to change automatic HubSpot sync.")
		return
	}
	st, err := h.svc.Status(r.Context(), pool)
	if err != nil {
		hubspotFail(w, r, err, "Failed to load HubSpot status.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": st})
}

type hubspotRecordSyncRequest struct {
	ID string `json:"id"`
}

// SyncRecord POST /api/tenant/integrations/hubspot/sync/record body {"id":"<uuid>"}
// (integration:configure). Pushes one lead, prospect or customer now, changed or not.
func (h *HubSpotOps) SyncRecord(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authHubSpot(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	var req hubspotRecordSyncRequest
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
	case errors.Is(err, hubspot.ErrRecordNotFound):
		fail(w, http.StatusNotFound, "Record not found.")
	case errors.Is(err, hubspot.ErrNothingToSync):
		fail(w, http.StatusUnprocessableEntity, "Add an email or a name to this record before sending it to HubSpot.")
	case err != nil:
		hubspotSyncFail(w, r, err, "Failed to sync this record with HubSpot.")
	default:
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "result": res})
	}
}

// Log GET /api/tenant/integrations/hubspot/log?limit=N (integration:read).
// The newest sync attempts, newest first.
func (h *HubSpotOps) Log(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authHubSpot(w, r, authz.ActionRead)
	if !ok {
		return
	}
	limit := 0
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			fail(w, http.StatusBadRequest, "limit must be a positive number.")
			return
		}
		limit = n
	}
	entries, err := hubspot.RecentLog(r.Context(), pool, limit)
	if err != nil {
		hubspotFail(w, r, err, "Failed to load HubSpot activity.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "entries": entries})
}
