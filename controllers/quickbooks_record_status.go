package controllers

import (
	"net/http"
	"strings"

	"stonesuite-backend/authz"
	"stonesuite-backend/middleware"
	"stonesuite-backend/quickbooks"
	"stonesuite-backend/tenancy"
)

// recordStatusResources maps a QuickBooks entity type to the permission resource a
// person needs to see the records of that type. The badge on a record's page is part
// of viewing the record, so it follows that grant rather than integration:read, which
// most people who work with invoices do not hold.
var recordStatusResources = map[string]authz.Resource{
	quickbooks.EntityCustomer:   authz.ResourceCustomer,
	quickbooks.EntityItem:       authz.ResourceInventoryItem,
	quickbooks.EntityInvoice:    authz.ResourceInvoice,
	quickbooks.EntityPayment:    authz.ResourcePayment,
	quickbooks.EntityCreditMemo: authz.ResourceCreditMemo,
	quickbooks.EntityRefund:     authz.ResourceRefund,
}

// RecordStatus GET /api/tenant/integrations/quickbooks/record-status?entityType=&ids=
//
// Where each named record stands with QuickBooks, for the sync badge. ids is a
// comma-separated list of StoneSuite record ids (at most MaxRecordStatusIDs). It
// answers connected=false, with no records, while QuickBooks is not connected, so the
// page can hide the badge without a second call.
//
// The ids are ones the caller already holds from a scoped list or detail response and
// cannot be guessed, so the lookup adds no per-record scope check of its own: it
// reveals only whether a record the caller named has a QuickBooks link.
func (h *QuickBooksOps) RecordStatus(w http.ResponseWriter, r *http.Request) {
	entityType := strings.TrimSpace(r.URL.Query().Get("entityType"))
	resource, known := recordStatusResources[entityType]
	if !known {
		fail(w, http.StatusBadRequest, "entityType must be one of customer, item, invoice, payment, credit_memo or refund.")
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
		qboFail(w, r, err, "Failed to load QuickBooks status.")
		return
	}
	if !st.Connected {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "connected": false, "records": []quickbooks.RecordStatus{}})
		return
	}
	records, err := quickbooks.RecordStatuses(r.Context(), pool, entityType, strings.Split(r.URL.Query().Get("ids"), ","))
	if err != nil {
		qboFail(w, r, err, "Failed to load QuickBooks sync status.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "connected": true, "records": records})
}
