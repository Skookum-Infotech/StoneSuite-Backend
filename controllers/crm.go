package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/ai/index"
	"stonesuite-backend/authz"
	"stonesuite-backend/crmstore"
	"stonesuite-backend/duplicate"
	"stonesuite-backend/middleware"
	"stonesuite-backend/models"
	"stonesuite-backend/portal"
	"stonesuite-backend/query"
	"stonesuite-backend/services"
	"stonesuite-backend/tenancy"
	"stonesuite-backend/workflow"
)

// CRMOps handles the unified CRM endpoints for Lead, Prospect, and Customer.
// All three are one logical entity distinguished by the workflowKey path
// segment. Persistence is delegated to a crmstore.Store chosen per request from
// the tenant's design_version, so the same endpoints serve either database
// design (v1 JSONB workflow_records or v2 relational crm_record) identically.
//
// Routes:
//
//	GET    /api/tenant/crm/statuses                         — all CRM statuses
//	GET    /api/tenant/crm/{workflowKey}/statuses           — create-form statuses
//	GET    /api/tenant/crm/{workflowKey}/records            — list records
//	POST   /api/tenant/crm/{workflowKey}/records            — create record
//	GET    /api/tenant/crm/records/{id}                     — get record
//	PATCH  /api/tenant/crm/records/{id}                     — update record
//	DELETE /api/tenant/crm/records/{id}                     — delete record
//	GET    /api/tenant/crm/records/{id}/transitions         — edit-form statuses
//	POST   /api/tenant/crm/records/{id}/transition          — apply a transition
//	POST   /api/tenant/crm/records/{id}/convert             — convert to next stage
//	POST   /api/tenant/crm/records/{id}/approve             — sign off on a record pending approval
//	POST   /api/tenant/crm/records/{id}/reject              — reject a record pending approval, with a reason
//	GET    /api/tenant/crm/{workflowKey}/approvals/pending  — caller's approval queue
//	GET    /api/tenant/crm/records/{id}/activities          — list activity log (CRMActivityOps)
//	POST   /api/tenant/crm/records/{id}/activities          — log an activity (CRMActivityOps)
type CRMOps struct {
	// customerChanged, when set, is told after a customer is approved or changes
	// status, so QuickBooks can be brought up to date (see quickbooks.AutoSyncTrigger).
	customerChanged func(pool *pgxpool.Pool)
	// recordChanged, when set, is told after a lead, prospect or customer is
	// created, edited, converted, approved, rejected or changes status, so HubSpot
	// can be brought up to date (see hubspot.AutoSyncTrigger).
	recordChanged func(pool *pgxpool.Pool)
}

// NewCRMOps constructs the handler group.
func NewCRMOps() *CRMOps { return &CRMOps{} }

// WithCustomerChangeHook returns h set to call fn after a customer is approved or
// moved to another status. fn must return quickly; it runs in the request.
func (h *CRMOps) WithCustomerChangeHook(fn func(pool *pgxpool.Pool)) *CRMOps {
	h.customerChanged = fn
	return h
}

// WithRecordChangeHook returns h set to call fn after a lead, prospect or customer
// changes. fn must return quickly; it runs in the request.
func (h *CRMOps) WithRecordChangeHook(fn func(pool *pgxpool.Pool)) *CRMOps {
	h.recordChanged = fn
	return h
}

// notifyRecordChanged calls the record-change hook for a lead, prospect or customer.
func (h *CRMOps) notifyRecordChanged(pool *pgxpool.Pool, workflowKey string) {
	if h.recordChanged == nil {
		return
	}
	switch workflowKey {
	case "lead", "prospect", crmCustomerKey:
		h.recordChanged(pool)
	}
}

// crmCustomerKey is the CRM workflow key of the customer stage.
const crmCustomerKey = "customer"

// notifyCustomerChanged calls the customer-change hook for a customer record.
func (h *CRMOps) notifyCustomerChanged(pool *pgxpool.Pool, workflowKey string) {
	if h.customerChanged != nil && workflowKey == crmCustomerKey {
		h.customerChanged(pool)
	}
}

// resourceForKey maps a workflow key to the RBAC resource used for auth.
func resourceForKey(key string) authz.Resource {
	switch key {
	case "lead":
		return authz.ResourceLead
	case "prospect":
		return authz.ResourceProspect
	case "customer":
		return authz.ResourceCustomer
	case "estimate":
		return authz.ResourceEstimate
	case "quote":
		return authz.ResourceQuote
	case "sales_order":
		return authz.ResourceSalesOrder
	case "installation":
		return authz.ResourceInstallation
	case "invoice":
		return authz.ResourceInvoice
	case "payment":
		return authz.ResourcePayment
	case "credit_memo":
		return authz.ResourceCreditMemo
	case "refund":
		return authz.ResourceRefund
	case "vendor":
		return authz.ResourceVendor
	case "requisition":
		return authz.ResourceRequisition
	case "purchase_order":
		return authz.ResourcePurchaseOrder
	case "item_receipt":
		return authz.ResourceItemReceipt
	case "vendor_bill":
		return authz.ResourceVendorBill
	case "vendor_payment":
		return authz.ResourceVendorPayment
	case "vendor_credit":
		return authz.ResourceVendorCredit
	case "expense":
		return authz.ResourceExpense
	case "cash_transfer":
		return authz.ResourceCashTransfer
	default:
		return authz.ResourceRecord
	}
}

// storeFromContext returns the CRM store for the request's tenant design
// version, wrapped so every successful write enqueues a RAG index job
// (near-real-time vector freshness; see ai/index.Queue).
func storeFromContext(r *http.Request) (crmstore.Store, *pgxpool.Pool, error) {
	t, err := tenancy.TenantFromContext(r.Context())
	if err != nil {
		return nil, nil, err
	}
	pool, err := tenancy.PoolFromContext(r.Context())
	if err != nil {
		return nil, nil, err
	}
	inner := crmstore.For(t.DesignVersion)
	return crmstore.NewIndexingStore(inner, index.NewQueue(pool)), pool, nil
}

// authCRM resolves JWT + tenant store/pool + RBAC for a CRM request, deriving
// the resource from the workflowKey. Returns store, pool, identityID, scope, ok.
func (h *CRMOps) authCRM(w http.ResponseWriter, r *http.Request,
	workflowKey string, action authz.Action) (crmstore.Store, *pgxpool.Pool, string, authz.Scope, bool) {

	payload, err := middleware.GetUserFromContext(r.Context())
	if err != nil || payload.ID == "" {
		fail(w, http.StatusUnauthorized, "Authentication required.")
		return nil, nil, "", "", false
	}
	st, pool, err := storeFromContext(r)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant database not resolved.")
		return nil, nil, "", "", false
	}
	resource := resourceForKey(workflowKey)
	decision, err := authz.Check(r.Context(), pool, payload.ID, resource, action)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return nil, nil, "", "", false
	}
	if !decision.Allowed {
		fail(w, http.StatusForbidden,
			"You do not have permission to "+string(action)+" "+workflowKey+".")
		return nil, nil, "", "", false
	}
	return st, pool, payload.ID, decision.Scope, true
}

// authCRMAny resolves JWT + tenant store/pool + RBAC for a CRM request that
// aggregates data across multiple workflow keys, allowing the request through
// if the caller holds the action on at least one of them. Used by endpoints
// like the combined status list so a caller with only e.g. prospect:read
// isn't blocked from data covering lead/prospect/customer together.
func (h *CRMOps) authCRMAny(w http.ResponseWriter, r *http.Request,
	action authz.Action, workflowKeys ...string) (crmstore.Store, *pgxpool.Pool, bool) {

	payload, err := middleware.GetUserFromContext(r.Context())
	if err != nil || payload.ID == "" {
		fail(w, http.StatusUnauthorized, "Authentication required.")
		return nil, nil, false
	}
	st, pool, err := storeFromContext(r)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant database not resolved.")
		return nil, nil, false
	}
	resources := make([]authz.Resource, len(workflowKeys))
	for i, key := range workflowKeys {
		resources[i] = resourceForKey(key)
	}
	decision, err := authz.CheckAny(r.Context(), pool, payload.ID, resources, action)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return nil, nil, false
	}
	if !decision.Allowed {
		fail(w, http.StatusForbidden, "You do not have permission to "+string(action)+" CRM records.")
		return nil, nil, false
	}
	return st, pool, true
}

// authCRMByRecordID resolves auth for record-level actions where the workflow
// key is not in the path. It derives the key from the record, then checks RBAC.
func (h *CRMOps) authCRMByRecordID(w http.ResponseWriter, r *http.Request,
	recordID string, action authz.Action) (crmstore.Store, *pgxpool.Pool, string, string, bool) {

	payload, err := middleware.GetUserFromContext(r.Context())
	if err != nil || payload.ID == "" {
		fail(w, http.StatusUnauthorized, "Authentication required.")
		return nil, nil, "", "", false
	}
	st, pool, err := storeFromContext(r)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant database not resolved.")
		return nil, nil, "", "", false
	}
	key, err := st.KeyForRecord(r.Context(), pool, recordID)
	if errors.Is(err, crmstore.ErrRecordNotFound) {
		fail(w, http.StatusNotFound, "Record not found.")
		return nil, nil, "", "", false
	}
	if err != nil {
		failLoad(w, err, "Failed to load record.")
		return nil, nil, "", "", false
	}
	resource := resourceForKey(key)
	decision, err := authz.Check(r.Context(), pool, payload.ID, resource, action)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return nil, nil, "", "", false
	}
	if !decision.Allowed {
		fail(w, http.StatusForbidden,
			"You do not have permission to "+string(action)+" "+key+".")
		return nil, nil, "", "", false
	}

	// Row-level (ownership) enforcement — the IDOR guard. Holding the permission
	// is not enough when the grant is scoped to own/team: the caller may only act
	// on records they own (or, for team scope, records on their team). Without
	// this, an own-scoped user could read/modify any record by guessing its id.
	if decision.Scope != authz.ScopeAll {
		rec, gerr := st.GetRecord(r.Context(), pool, recordID)
		if errors.Is(gerr, crmstore.ErrRecordNotFound) {
			fail(w, http.StatusNotFound, "Record not found.")
			return nil, nil, "", "", false
		}
		if gerr != nil {
			failLoad(w, gerr, "Failed to load record.")
			return nil, nil, "", "", false
		}
		allowed, aerr := recordInScope(r.Context(), pool, decision.Scope, payload.ID, rec.OwnerUserID)
		if aerr != nil {
			fail(w, http.StatusInternalServerError, "Permission check failed.")
			return nil, nil, "", "", false
		}
		if !allowed {
			logSecurityEvent(r, "idor_denied",
				"identity", payload.ID, "record", recordID, "resource", key,
				"action", string(action), "scope", string(decision.Scope))
			// 404 (not 403) so callers cannot enumerate which record ids exist
			// outside their scope.
			fail(w, http.StatusNotFound, "Record not found.")
			return nil, nil, "", "", false
		}
	}
	return st, pool, key, payload.ID, true
}

// crmFail maps a store error to an HTTP response (400 for client errors).
func crmFail(w http.ResponseWriter, err error, serverMsg string) {
	if dup, ok := duplicate.As(err); ok {
		writeDuplicate(w, dup)
		return
	}
	switch {
	case errors.Is(err, crmstore.ErrRecordNotFound):
		fail(w, http.StatusNotFound, "Record not found.")
	case errors.Is(err, crmstore.ErrNotApprover):
		fail(w, http.StatusForbidden, "You are not authorized to approve this document. Only the assigned approver(s) can approve it.")
	case errors.Is(err, crmstore.ErrAlreadyApproved):
		fail(w, http.StatusConflict, "This document has already been approved.")
	case errors.Is(err, crmstore.ErrNoApproverConfigured):
		fail(w, http.StatusConflict, "No approver is configured for this workflow. Please contact your administrator.")
	case errors.Is(err, crmstore.ErrAlreadyApprovedByYou):
		fail(w, http.StatusConflict, "You have already approved this document. Waiting on the other assigned approver.")
	case errors.Is(err, crmstore.ErrApprovalRequired):
		fail(w, http.StatusConflict, "This record must be approved before it can leave its current status.")
	case errors.Is(err, crmstore.ErrLockedPendingApproval):
		fail(w, http.StatusConflict, "This record is awaiting approval and cannot be edited until it is approved or resubmitted.")
	case errors.Is(err, crmstore.ErrNotRejectable):
		fail(w, http.StatusConflict, "This record is not pending approval.")
	case crmstore.IsClientError(err):
		fail(w, http.StatusBadRequest, err.Error())
	default:
		var ife *query.InvalidFilterError
		if errors.As(err, &ife) {
			fail(w, http.StatusBadRequest, ife.Error())
			return
		}
		fail(w, http.StatusInternalServerError, serverMsg)
	}
}

// ---- status endpoints -------------------------------------------------------

// AllStatuses GET /api/tenant/crm/statuses
func (h *CRMOps) AllStatuses(w http.ResponseWriter, r *http.Request) {
	st, pool, ok := h.authCRMAny(w, r, authz.ActionRead, "lead", "prospect", "customer")
	if !ok {
		return
	}
	statuses, err := st.AllStatuses(r.Context(), pool)
	if err != nil {
		crmFail(w, err, "Failed to load CRM statuses.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "statuses": statuses})
}

// WorkflowStatuses GET /api/tenant/crm/{workflowKey}/statuses
// Returns the statuses shown on the CREATE form for the workflow (its own stage).
func (h *CRMOps) WorkflowStatuses(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("workflowKey")
	st, pool, _, _, ok := h.authCRM(w, r, key, authz.ActionRead)
	if !ok {
		return
	}
	statuses, err := st.Statuses(r.Context(), pool, key)
	if err != nil {
		crmFail(w, err, "Failed to load statuses.")
		return
	}
	resp := map[string]any{"success": true, "statuses": statuses}
	// Include workflow metadata for the UI envelope when available (both designs
	// keep the workflows table seeded).
	if wf, werr := workflow.GetWorkflowByKey(r.Context(), pool, key); werr == nil {
		if code, ok := crmstore.RecordTypeCodeForKey(key); ok {
			if ids, aerr := activeApproverUserIDs(r.Context(), pool, code); aerr == nil {
				wf.ApproverUserIds = ids
			}
		}
		resp["workflow"] = wf
	} else {
		resp["workflow"] = map[string]any{"key": key}
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---- record list / create ---------------------------------------------------

// ListRecords GET /api/tenant/crm/{workflowKey}/records
func (h *CRMOps) ListRecords(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("workflowKey")
	st, pool, identityID, scope, ok := h.authCRM(w, r, key, authz.ActionRead)
	if !ok {
		return
	}
	records, err := st.ListRecords(r.Context(), pool, key, string(scope), identityID, workflow.MaxListRecords)
	if err != nil {
		log.Printf("crm: ListRecords(%s, scope=%s): %v", key, scope, err)
		crmFail(w, err, "Failed to list records.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":   true,
		"scope":     scope,
		"records":   records,
		"truncated": len(records) == workflow.MaxListRecords,
	})
}

// SearchRecords POST /api/tenant/crm/{workflowKey}/records/search — server-side
// filter + sort + keyset pagination, composed onto the caller's RBAC scope.
func (h *CRMOps) SearchRecords(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("workflowKey")
	st, pool, identityID, scope, ok := h.authCRM(w, r, key, authz.ActionRead)
	if !ok {
		return
	}
	var req query.Request
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			fail(w, http.StatusBadRequest, "Invalid request body.")
			return
		}
	}
	page, err := st.SearchRecords(r.Context(), pool, key, string(scope), identityID, req)
	if err != nil {
		crmFail(w, err, "Failed to search records.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":    true,
		"scope":      scope,
		"records":    page.Records,
		"nextCursor": page.NextCursor,
		"hasMore":    page.HasMore,
	})
}

type crmCreateRequest struct {
	OwnerUserID  string         `json:"ownerUserId"`
	TeamID       string         `json:"teamId"`
	CoreFields   map[string]any `json:"coreFields"`
	CustomFields map[string]any `json:"customFields"`
}

// CreateRecord POST /api/tenant/crm/{workflowKey}/records
// A prospect or customer may be created directly without a prior lead/prospect.
// The record starts in its stage's initial status (Lead New, Prospect New,
// Customer Draft) — the request cannot choose one.
func (h *CRMOps) CreateRecord(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("workflowKey")
	st, pool, identityID, _, ok := h.authCRM(w, r, key, authz.ActionCreate)
	if !ok {
		return
	}
	var req crmCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "Invalid request body.")
		return
	}
	rec, err := st.CreateRecord(r.Context(), pool, key, crmstore.CreateInput{
		ActorIdentityID: identityID,
		OwnerUserID:     req.OwnerUserID,
		TeamID:          req.TeamID,
		CoreFields:      req.CoreFields,
		CustomFields:    req.CustomFields,
	})
	if err != nil {
		crmFail(w, err, "Failed to create record.")
		return
	}
	auditCRM(r, pool, identityID, "create", key, rec.ID, nil, rec)
	h.notifyRecordChanged(pool, key)
	if key == "customer" {
		notifyCustomerWelcome(r.Context(), services.SendNotification, rec)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"success": true, "record": rec})
}

// ---- single record CRUD -----------------------------------------------------

// GetRecord GET /api/tenant/crm/records/{id}
func (h *CRMOps) GetRecord(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	st, pool, _, identityID, ok := h.authCRMByRecordID(w, r, id, authz.ActionRead)
	if !ok {
		return
	}
	rec, err := st.GetRecord(r.Context(), pool, id)
	if err != nil {
		crmFail(w, err, "Failed to load record.")
		return
	}
	isSuperAdmin, err := authz.IsSuperAdmin(r.Context(), pool, identityID)
	if err != nil {
		crmFail(w, err, "Failed to load record.")
		return
	}
	approval, err := st.GetApprovalInfo(r.Context(), pool, id, identityID, isSuperAdmin)
	if err != nil {
		crmFail(w, err, "Failed to load record.")
		return
	}
	// canApprove is kept alongside the richer `approval` object for backward
	// compatibility with any caller still reading the flat field.
	resp := map[string]any{"success": true, "record": rec, "canApprove": approval.CanApprove, "approval": approval}
	writeJSON(w, http.StatusOK, resp)
}

type crmUpdateRequest struct {
	CoreFields   map[string]any `json:"coreFields"`
	CustomFields map[string]any `json:"customFields"`
}

// UpdateRecord PATCH /api/tenant/crm/records/{id}
func (h *CRMOps) UpdateRecord(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	st, pool, key, identityID, ok := h.authCRMByRecordID(w, r, id, authz.ActionUpdate)
	if !ok {
		return
	}
	var req crmUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "Invalid request body.")
		return
	}
	before, err := st.GetRecord(r.Context(), pool, id)
	if err != nil {
		log.Printf("warn: could not fetch record for audit pre-image: %v", err)
	}
	if err := st.UpdateRecord(r.Context(), pool, id, req.CoreFields, req.CustomFields); err != nil {
		crmFail(w, err, "Failed to update record.")
		return
	}
	after, _ := st.GetRecord(r.Context(), pool, id)
	auditCRM(r, pool, identityID, "update", key, id, before, after)
	h.notifyRecordChanged(pool, key)
	writeJSON(w, http.StatusOK, models.APIResponse{Success: true, Message: "Record updated."})
}

// DeleteRecord DELETE /api/tenant/crm/records/{id}
func (h *CRMOps) DeleteRecord(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	st, pool, key, identityID, ok := h.authCRMByRecordID(w, r, id, authz.ActionDelete)
	if !ok {
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	// A customer record must not be deleted while it still has a portal login
	// that can sign in. The soft-delete here would orphan the customer_portal_user
	// row (and its control-plane link, invites and refresh tokens); staff must
	// revoke portal access first, which tears all of that down together.
	if resourceForKey(key) == authz.ResourceCustomer {
		live, err := portal.HasLivePortalUsers(r.Context(), pool, id)
		if err != nil {
			fail(w, http.StatusInternalServerError, "Failed to check portal access.")
			return
		}
		if live {
			fail(w, http.StatusConflict,
				"This customer has portal logins that can still access the workspace. "+
					"Revoke their portal access before deleting this record.")
			return
		}
	}

	before, _ := st.GetRecord(r.Context(), pool, id)
	if err := st.DeleteRecord(r.Context(), pool, id); err != nil {
		crmFail(w, err, "Failed to delete record.")
		return
	}
	auditCRMDelete(r, pool, identityID, key, id, body.Reason, before)
	writeJSON(w, http.StatusOK, models.APIResponse{Success: true, Message: "Record deleted."})
}

// ---- transitions ------------------------------------------------------------

// AvailableTransitions GET /api/tenant/crm/records/{id}/transitions
// Returns the statuses shown on the EDIT form (forward-stage statuses).
func (h *CRMOps) AvailableTransitions(w http.ResponseWriter, r *http.Request) {
	st, pool, _, _, ok := h.authCRMByRecordID(w, r, r.PathValue("id"), authz.ActionRead)
	if !ok {
		return
	}
	transitions, err := st.AvailableTransitions(r.Context(), pool, r.PathValue("id"))
	if err != nil {
		crmFail(w, err, "Failed to load transitions.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":     true,
		"recordId":    r.PathValue("id"),
		"transitions": transitions,
	})
}

// TransitionRecord POST /api/tenant/crm/records/{id}/transition  body {"toStateId":"..."}
func (h *CRMOps) TransitionRecord(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	st, pool, key, identityID, ok := h.authCRMByRecordID(w, r, id, authz.ActionTransition)
	if !ok {
		return
	}
	var req struct {
		ToStateID string `json:"toStateId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ToStateID == "" {
		fail(w, http.StatusBadRequest, "toStateId is required.")
		return
	}
	before, _ := st.GetRecord(r.Context(), pool, id)
	updated, err := st.TransitionRecord(r.Context(), pool, id, req.ToStateID, identityID)
	if err != nil {
		crmFail(w, err, "Failed to apply transition.")
		return
	}
	auditCRM(r, pool, identityID, "transition", key, id, before, updated)
	h.notifyCustomerChanged(pool, key)
	h.notifyRecordChanged(pool, key)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "record": updated})
}

// ---- conversion (lead → prospect → customer) --------------------------------

type convertRequest struct {
	TargetWorkflowKey string         `json:"targetWorkflowKey"` // "prospect" or "customer"
	CoreFields        map[string]any `json:"coreFields"`
	CustomFields      map[string]any `json:"customFields"`
	TeamID            string         `json:"teamId"`
}

// ConvertRecord POST /api/tenant/crm/records/{id}/convert
//
// Creates a record in a later stage as a copy of the source, in that stage's
// initial status: a Qualified Lead becomes a Prospect (New) and a Prospect in
// Pending Conversion becomes a Customer (Draft). Idempotent: converting a source
// that was already converted returns the record made from it with 200 and
// "created": false instead of a duplicate — but only if the caller could read
// that record anyway; otherwise 409, which says the conversion happened
// without saying which record it produced.
func (h *CRMOps) ConvertRecord(w http.ResponseWriter, r *http.Request) {
	st, pool, sourceKey, identityID, ok := h.authCRMByRecordID(w, r, r.PathValue("id"), authz.ActionCreate)
	if !ok {
		return
	}
	var req convertRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.TargetWorkflowKey == "" {
		fail(w, http.StatusBadRequest, "targetWorkflowKey is required.")
		return
	}
	// Converting mints a record of the TARGET workflow, so the caller must hold
	// create on the target resource — authCRMByRecordID above only checked
	// create on the SOURCE. Without this a caller with lead:create but no
	// customer:create could mint a customer by converting a lead they own.
	targetResource := resourceForKey(req.TargetWorkflowKey)
	targetDecision, err := authz.Check(r.Context(), pool, identityID, targetResource, authz.ActionCreate)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return
	}
	if !targetDecision.Allowed {
		logSecurityEvent(r, "permission_denied",
			"identity", identityID, "resource", string(targetResource),
			"action", string(authz.ActionCreate), "source_record", r.PathValue("id"))
		fail(w, http.StatusForbidden,
			"You do not have permission to create "+req.TargetWorkflowKey+".")
		return
	}
	newRec, sourceID, created, err := st.ConvertRecord(r.Context(), pool, r.PathValue("id"),
		req.TargetWorkflowKey, req.CoreFields, req.CustomFields, identityID)
	if err != nil {
		crmFail(w, err, "Failed to convert record.")
		return
	}
	if !created {
		// Replay: newRec is the record an earlier conversion made, possibly
		// owned by someone else. Hand it back only if the caller holds read on
		// its resource and, when that grant is scoped, it is in scope.
		readDecision, err := authz.Check(r.Context(), pool, identityID, resourceForKey(newRec.WorkflowID), authz.ActionRead)
		if err != nil {
			fail(w, http.StatusInternalServerError, "Permission check failed.")
			return
		}
		visible := readDecision.Allowed
		if visible && readDecision.Scope != authz.ScopeAll {
			visible, err = recordInScope(r.Context(), pool, readDecision.Scope, identityID, newRec.OwnerUserID)
			if err != nil {
				fail(w, http.StatusInternalServerError, "Permission check failed.")
				return
			}
		}
		if !visible {
			fail(w, http.StatusConflict, "This "+sourceKey+" has already been converted.")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"success":        true,
			"record":         newRec,
			"sourceRecordId": sourceID,
			"created":        false,
		})
		return
	}
	auditCRM(r, pool, identityID, "convert", req.TargetWorkflowKey, newRec.ID, nil, newRec)
	h.notifyRecordChanged(pool, req.TargetWorkflowKey)
	if req.TargetWorkflowKey == "customer" {
		notifyCustomerWelcome(r.Context(), services.SendNotification, newRec)
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"success":        true,
		"record":         newRec,
		"sourceRecordId": sourceID,
		"created":        true,
	})
}

// notifyCustomerWelcome best-effort-emails a newly minted customer record's
// contact a branded welcome message (see
// welcomeEmail). Fire-and-forget: the customer record has already been
// created by the time this runs, and a Notify outage must never undo that —
// same reasoning as documents.go's notifyOwnerOfSend. No-ops silently if the
// record has no contact email (CreateInput only requires one for a CUST
// record minted directly via CreateRecord; a converted lead/prospect may
// still lack one if the source record never collected it).
func notifyCustomerWelcome(
	ctx context.Context,
	notify func(context.Context, services.NotificationRequest) error,
	rec *workflow.Record,
) {
	email, _ := rec.CoreFields["customer_contact_email"].(string)
	if email == "" {
		return
	}
	tenant, err := tenancy.TenantFromContext(ctx)
	if err != nil {
		slog.WarnContext(ctx, "crm: tenant not resolved for customer welcome email", "record_id", rec.ID, "error", err)
		return
	}
	name, _ := rec.CoreFields["customer_name"].(string)
	err = notify(ctx, customerWelcomeRequest(tenant.ID, tenant.DisplayName, rec.ID, email, name))
	if err != nil {
		slog.WarnContext(ctx, "crm: welcome email for new customer failed", "record_id", rec.ID, "error", err)
	}
}

// customerWelcomeRequest builds the Notify request for a new customer's
// welcome email, addressed to the record's contact email.
func customerWelcomeRequest(tenantID, tenantName, recordID, email, customerName string) services.NotificationRequest {
	return services.NotificationRequest{
		TenantID:   tenantID,
		Recipients: []services.RecipientTarget{{Email: email}},
		EventType:  "customer.welcome",
		Resource:   "customer",
		ResourceID: recordID,
		Title:      "Welcome to " + tenantName + "!",
		Body:       "Welcome email sent to " + email + ".",
		Email:      welcomeEmail(tenantName, customerName),
		Channels:   []string{"email"},
	}
}

// welcomeEmail is the content of the welcome message sent to a new customer's
// contact; it renders through the shared template like every other email.
func welcomeEmail(tenantName, customerName string) *services.Email {
	return &services.Email{
		Preheader:     "Welcome to " + tenantName + ".",
		Badge:         "Welcome",
		Icon:          services.IconWave,
		Heading:       "Welcome to",
		HeadingAccent: tenantName + ".",
		Subtitle:      "We're glad to have you.",
		Greet:         true,
		RecipientName: customerName,
		Paragraphs: []services.Paragraph{{
			services.Text("Thank you for choosing "), services.Bold(tenantName),
			services.Text(". Your customer portal is where you can view your sales orders, invoices, payments and refunds, and send notes to our team."),
		}},
		ActionURL:   services.PortalURL(),
		ActionLabel: "Go to portal",
		Reason:      "you're a customer of " + tenantName + ".",
	}
}

// ---- approval ---------------------------------------------------------------

// ApproveRecord POST /api/tenant/crm/records/{id}/approve
// Approves a record awaiting approval if the caller is a configured approver (a
// customer then becomes Active). Only
// supported on the v2 design; v1 returns 400 (not supported).
func (h *CRMOps) ApproveRecord(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	st, pool, key, identityID, ok := h.authCRMByRecordID(w, r, id, authz.ActionUpdate)
	if !ok {
		return
	}
	isSuperAdmin, err := authz.IsSuperAdmin(r.Context(), pool, identityID)
	if err != nil {
		crmFail(w, err, "Failed to approve record.")
		return
	}
	before, _ := st.GetRecord(r.Context(), pool, id)
	rec, err := st.Approve(r.Context(), pool, id, identityID, isSuperAdmin)
	if errors.Is(err, crmstore.ErrNotSupported) {
		fail(w, http.StatusBadRequest, "Approval is not available for this workspace's design.")
		return
	}
	if errors.Is(err, crmstore.ErrNotApprover) {
		logSecurityEvent(r, "approval_denied", "identity", identityID, "record", id)
	}
	if err != nil {
		crmFail(w, err, "Failed to approve record.")
		return
	}
	// Portal access is a deliberate, staff-initiated action (Portal Access
	// tab / PortalAccessOps.CreatePortalUser) — approving a customer record no
	// longer auto-grants it or emails an invite. Approving is a CRM decision;
	// deciding who gets an external login is a separate one, made per
	// customer rather than for every approved record.
	auditCRM(r, pool, identityID, "approve", key, id, before, rec)
	h.notifyCustomerChanged(pool, key)
	h.notifyRecordChanged(pool, key)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "record": rec})
}

// RejectRecord POST /api/tenant/crm/{workflowKey}/records/{id}/reject  body {"reason":"..."}
// Rejects a record pending approval if the caller is a configured approver
// (or a super admin). A veto, not a vote — one rejection is decisive; it
// doesn't wait on other configured approvers the way Approve's quorum does.
func (h *CRMOps) RejectRecord(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	st, pool, key, identityID, ok := h.authCRMByRecordID(w, r, id, authz.ActionUpdate)
	if !ok {
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Reason == "" {
		fail(w, http.StatusBadRequest, "reason is required.")
		return
	}
	isSuperAdmin, err := authz.IsSuperAdmin(r.Context(), pool, identityID)
	if err != nil {
		crmFail(w, err, "Failed to reject record.")
		return
	}
	before, _ := st.GetRecord(r.Context(), pool, id)
	rec, err := st.Reject(r.Context(), pool, id, identityID, req.Reason, isSuperAdmin)
	if errors.Is(err, crmstore.ErrNotSupported) {
		fail(w, http.StatusBadRequest, "Rejection is not available for this workspace's design.")
		return
	}
	if errors.Is(err, crmstore.ErrNotApprover) {
		logSecurityEvent(r, "approval_denied", "identity", identityID, "record", id)
	}
	if err != nil {
		crmFail(w, err, "Failed to reject record.")
		return
	}
	auditCRM(r, pool, identityID, "reject", key, id, before, rec)
	h.notifyRecordChanged(pool, key)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "record": rec})
}

// PendingApprovals GET /api/tenant/crm/{workflowKey}/approvals/pending
// Lists customer records where the caller is a configured approver who has
// not yet approved — the caller's own approval queue. A record drops off this
// list as soon as the caller approves it, even if it's still awaiting the
// other assigned approver.
func (h *CRMOps) PendingApprovals(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("workflowKey")
	st, pool, identityID, _, ok := h.authCRM(w, r, key, authz.ActionRead)
	if !ok {
		return
	}
	records, err := st.PendingApprovals(r.Context(), pool, identityID)
	if err != nil {
		crmFail(w, err, "Failed to load pending approvals.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "records": records})
}
