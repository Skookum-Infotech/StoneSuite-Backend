package controllers

import (
	"net/http"

	"stonesuite-backend/salesforce"
)

// RecordStatus GET /api/tenant/integrations/salesforce/record-status?entityType=&ids=
//
// Where each named lead, prospect or customer stands with Salesforce, for the sync
// badge. ids is a comma-separated list of record ids (at most
// salesforce.MaxRecordStatusIDs). It answers connected=false, with no records, while
// Salesforce is not connected, so the page can hide the badge without a second call.
func (h *SalesforceOps) RecordStatus(w http.ResponseWriter, r *http.Request) {
	pool, ids, ok := crmRecordStatusRequest(w, r, salesforce.MaxRecordStatusIDs)
	if !ok {
		return
	}
	st, err := h.svc.Status(r.Context(), pool)
	if err != nil {
		salesforceFail(w, r, err, "Failed to load Salesforce status.")
		return
	}
	if !st.Connected {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "connected": false, "records": []salesforce.RecordStatus{}})
		return
	}
	records, err := salesforce.RecordStatuses(r.Context(), pool, ids)
	if err != nil {
		salesforceFail(w, r, err, "Failed to load Salesforce sync status.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "connected": true, "instanceUrl": st.InstanceURL, "records": records})
}
