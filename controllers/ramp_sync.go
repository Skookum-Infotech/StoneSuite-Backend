package controllers

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/middleware"
	"stonesuite-backend/ramp"
	"stonesuite-backend/tenancy"
)

// rampSyncTimeout bounds one sync run.
const rampSyncTimeout = 10 * time.Minute

// rampRecordTypes maps ?entityType= to the permission needed and the Ramp object.
var rampRecordTypes = map[string]struct {
	resource authz.Resource
	object   string
}{
	"vendor":      {authz.ResourceVendor, ramp.ObjectVendor},
	"vendor_bill": {authz.ResourceVendorBill, ramp.ObjectBill},
}

// rampViewer checks that the caller may view the kind of record and returns the tenant
// database. It has already answered the request when ok is false.
func rampViewer(w http.ResponseWriter, r *http.Request, resource authz.Resource) (pool *pgxpool.Pool, ok bool) {
	payload, err := middleware.GetUserFromContext(r.Context())
	if err != nil || payload.ID == "" {
		fail(w, http.StatusUnauthorized, "Authentication required.")
		return nil, false
	}
	pool, err = tenancy.PoolFromContext(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant database not resolved.")
		return nil, false
	}
	decision, err := authz.Check(r.Context(), pool, payload.ID, resource, authz.ActionRead)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return nil, false
	}
	if !decision.Allowed {
		logSecurityEvent(r, "permission_denied", "resource", string(resource), "action", string(authz.ActionRead))
		fail(w, http.StatusForbidden, "You do not have permission to view these records.")
		return nil, false
	}
	return pool, true
}

// Sync POST /api/tenant/integrations/ramp/sync — brings in Ramp's changes and sends the
// approved vendor bills Ramp does not have (integration:configure).
func (h *RampOps) Sync(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	// A run is not cut short when the browser drops the request.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), rampSyncTimeout)
	defer cancel()
	res, err := h.svc.SyncAll(ctx, pool)
	if err != nil {
		rampFail(w, r, err, "Failed to sync with Ramp.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "result": res})
}

// Pull POST /api/tenant/integrations/ramp/pull — brings in what changed in Ramp. The app
// calls it when someone opens vendor bills, so it needs only permission to view them. It
// looks at Ramp at most once every couple of minutes per tenant.
func (h *RampOps) Pull(w http.ResponseWriter, r *http.Request) {
	pool, ok := rampViewer(w, r, authz.ResourceVendorBill)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), rampSyncTimeout)
	defer cancel()
	changed, err := h.svc.PullIfDue(ctx, pool)
	if err != nil {
		rampFail(w, r, err, "Failed to look for changes in Ramp.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "changed": changed})
}

type rampSyncRecordRequest struct {
	ID         string `json:"id"`
	EntityType string `json:"entityType"`
}

// SyncRecord POST /api/tenant/integrations/ramp/sync/record — syncs one vendor or vendor
// bill now (integration:configure).
func (h *RampOps) SyncRecord(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	var req rampSyncRecordRequest
	if _, ok := readJSONBody(w, r, &req); !ok {
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	kind, known := rampRecordTypes[req.EntityType]
	if !validUUID(req.ID) || !known {
		fail(w, http.StatusBadRequest, "id and entityType (vendor or vendor_bill) are required.")
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), rampSyncTimeout)
	defer cancel()
	sync := h.svc.SyncRecord
	if kind.object == ramp.ObjectVendor {
		sync = h.svc.SyncVendor
	}
	res, err := sync(ctx, pool, req.ID)
	if err != nil {
		rampFail(w, r, err, "Failed to sync this record with Ramp.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "result": res})
}

// Log GET /api/tenant/integrations/ramp/log — recent sync activity (integration:read).
func (h *RampOps) Log(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionRead)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	entries, err := ramp.RecentLog(r.Context(), pool, limit)
	if err != nil {
		slog.Error("ramp log load failed", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusInternalServerError, "Failed to load the Ramp sync log.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "entries": entries})
}

// RecordStatus GET /api/tenant/integrations/ramp/record-status?entityType=&ids=
//
// Where each named vendor or vendor bill stands with Ramp, for the sync badge. As for
// Salesforce, the ids come from a scoped response the caller already holds. It answers
// connected=false, with no records, while Ramp is not connected.
func (h *RampOps) RecordStatus(w http.ResponseWriter, r *http.Request) {
	kind, known := rampRecordTypes[strings.TrimSpace(r.URL.Query().Get("entityType"))]
	ids, valid := crmRecordIDs(r.URL.Query().Get("ids"), ramp.MaxRecordStatusIDs)
	if !known || !valid {
		fail(w, http.StatusBadRequest, "entityType (vendor or vendor_bill) and record ids are required.")
		return
	}
	pool, ok := rampViewer(w, r, kind.resource)
	if !ok {
		return
	}
	st, err := h.svc.Status(r.Context(), pool)
	if err != nil {
		rampFail(w, r, err, "Failed to load Ramp status.")
		return
	}
	records := []ramp.RecordStatus{}
	if st.Connected {
		if records, err = ramp.RecordStatuses(r.Context(), pool, kind.object, ids); err != nil {
			rampFail(w, r, err, "Failed to load Ramp sync status.")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "connected": st.Connected, "records": records})
}

type rampAutoSyncRequest struct {
	Enabled *bool `json:"enabled"`
}

// SetAutoSync PUT /api/tenant/integrations/ramp/auto-sync — switches automatic syncing
// on or off (integration:configure). Answers with the refreshed status.
func (h *RampOps) SetAutoSync(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	var req rampAutoSyncRequest
	if _, ok := readJSONBody(w, r, &req); !ok {
		return
	}
	if req.Enabled == nil {
		fail(w, http.StatusBadRequest, "enabled is required.")
		return
	}
	if err := h.svc.SetAutoSync(r.Context(), pool, *req.Enabled); err != nil {
		rampFail(w, r, err, "Failed to change automatic syncing.")
		return
	}
	st, err := h.svc.Status(r.Context(), pool)
	if err != nil {
		rampFail(w, r, err, "Failed to load Ramp status.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": st})
}
