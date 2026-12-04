package controllers

import (
	"net/http"

	"stonesuite-backend/hubspot"
)

// RecordStatus GET /api/tenant/integrations/hubspot/record-status?entityType=&ids=
//
// Where each named lead, prospect or customer stands with HubSpot, for the sync
// badge. ids is a comma-separated list of record ids (at most
// hubspot.MaxRecordStatusIDs). It answers connected=false, with no records, while
// HubSpot is not connected, so the page can hide the badge without a second call.
func (h *HubSpotOps) RecordStatus(w http.ResponseWriter, r *http.Request) {
	pool, ids, ok := crmRecordStatusRequest(w, r, hubspot.MaxRecordStatusIDs)
	if !ok {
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
