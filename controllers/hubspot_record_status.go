package controllers

import (
	"net/http"
	"strings"

	"stonesuite-backend/authz"
	"stonesuite-backend/hubspot"
	"stonesuite-backend/middleware"
	"stonesuite-backend/tenancy"
)

// hubspotRecordResources maps a record type to the permission needed to see it. The
// badge is part of viewing the record, so it follows that grant rather than
// integration:read, which most people who work with leads do not hold.
var hubspotRecordResources = map[string]authz.Resource{
	"lead":     authz.ResourceLead,
	"prospect": authz.ResourceProspect,
	"customer": authz.ResourceCustomer,
}

// hubspotRecordIDs reads the comma-separated ids: blanks and repeats are dropped and
// the list is capped. ok is false when one is not a record id.
func hubspotRecordIDs(raw string) (ids []string, ok bool) {
	seen := map[string]bool{}
	for _, id := range strings.Split(raw, ",") {
		id = strings.ToLower(strings.TrimSpace(id))
		if id == "" || seen[id] {
			continue
		}
		if !validUUID(id) {
			return nil, false
		}
		seen[id] = true
		if ids = append(ids, id); len(ids) == hubspot.MaxRecordStatusIDs {
			break
		}
	}
	return ids, true
}

// RecordStatus GET /api/tenant/integrations/hubspot/record-status?entityType=&ids=
//
// Where each named lead, prospect or customer stands with HubSpot, for the sync
// badge. ids is a comma-separated list of record ids (at most
// hubspot.MaxRecordStatusIDs). It answers connected=false, with no records, while
// HubSpot is not connected, so the page can hide the badge without a second call.
//
// As for QuickBooks (QuickBooksOps.RecordStatus), the ids come from a scoped response
// the caller already holds, so no per-record scope check is added here.
func (h *HubSpotOps) RecordStatus(w http.ResponseWriter, r *http.Request) {
	resource, known := hubspotRecordResources[strings.TrimSpace(r.URL.Query().Get("entityType"))]
	if !known {
		fail(w, http.StatusBadRequest, "entityType must be one of lead, prospect or customer.")
		return
	}
	ids, valid := hubspotRecordIDs(r.URL.Query().Get("ids"))
	if !valid {
		fail(w, http.StatusBadRequest, "ids must be record ids.")
		return
	}
	payload, err := middleware.GetUserFromContext(r.Context())
	if err != nil || payload.ID == "" {
		fail(w, http.StatusUnauthorized, "Authentication required.")
		return
	}
	pool, err := tenancy.PoolFromContext(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant database not resolved.")
		return
	}
	decision, err := authz.Check(r.Context(), pool, payload.ID, resource, authz.ActionRead)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return
	}
	if !decision.Allowed {
		logSecurityEvent(r, "permission_denied", "resource", string(resource), "action", string(authz.ActionRead))
		fail(w, http.StatusForbidden, "You do not have permission to view these records.")
		return
	}

	st, err := h.svc.Status(r.Context(), pool)
	if err != nil {
		hubspotFail(w, r, err, "Failed to load HubSpot status.")
		return
	}
	if !st.Connected {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "connected": false, "records": []hubspot.RecordStatus{}})
		return
	}
	records, err := hubspot.RecordStatuses(r.Context(), pool, ids)
	if err != nil {
		hubspotFail(w, r, err, "Failed to load HubSpot sync status.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "connected": true, "hubId": st.HubID, "records": records})
}
