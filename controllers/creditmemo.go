package controllers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/creditmemo"
	"stonesuite-backend/idempotency"
	"stonesuite-backend/invoice"
	"stonesuite-backend/middleware"
	"stonesuite-backend/models"
	"stonesuite-backend/payment"
	"stonesuite-backend/query"
	"stonesuite-backend/tenancy"
)

type CreditMemoOps struct {
	cp *tenancy.ControlPlane
	// creditMemoChanged, when set, is told after a credit memo is edited, approved,
	// applied, unapplied or changes status, so QuickBooks can be brought up to date
	// (see quickbooks.AutoSyncTrigger). It must return quickly.
	creditMemoChanged func(pool *pgxpool.Pool)
}

// WithCreditMemoChangeHook returns h set to call fn after a credit memo changes.
func (h *CreditMemoOps) WithCreditMemoChangeHook(fn func(pool *pgxpool.Pool)) *CreditMemoOps {
	h.creditMemoChanged = fn
	return h
}

// notifyCreditMemoChanged calls the credit-memo-change hook, if any.
func (h *CreditMemoOps) notifyCreditMemoChanged(pool *pgxpool.Pool) {
	if h.creditMemoChanged != nil {
		h.creditMemoChanged(pool)
	}
}

// NewCreditMemoOps constructs the handler group; cp resolves the customer's
// portal login for status emails.
func NewCreditMemoOps(cp *tenancy.ControlPlane) *CreditMemoOps { return &CreditMemoOps{cp: cp} }

func (h *CreditMemoOps) authCreditMemo(w http.ResponseWriter, r *http.Request, action authz.Action) (*pgxpool.Pool, string, authz.Scope, bool) {
	payload, err := middleware.GetUserFromContext(r.Context())
	if err != nil || payload.ID == "" {
		fail(w, http.StatusUnauthorized, "Authentication required.")
		return nil, "", "", false
	}
	pool, err := tenancy.PoolFromContext(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant database not resolved.")
		return nil, "", "", false
	}
	decision, err := authz.Check(r.Context(), pool, payload.ID, authz.ResourceCreditMemo, action)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return nil, "", "", false
	}
	if !decision.Allowed {
		logSecurityEvent(r, "permission_denied",
			"identity", payload.ID, "resource", string(authz.ResourceCreditMemo), "action", string(action))
		fail(w, http.StatusForbidden, "You do not have permission to "+string(action)+" credit memos.")
		return nil, "", "", false
	}
	return pool, payload.ID, decision.Scope, true
}

func (h *CreditMemoOps) authCreditMemoByUUID(w http.ResponseWriter, r *http.Request, uuid string, action authz.Action) (*pgxpool.Pool, string, authz.Scope, bool) {
	pool, identityID, scope, ok := h.authCreditMemo(w, r, action)
	if !ok {
		return nil, "", "", false
	}
	if scope == authz.ScopeAll {
		return pool, identityID, scope, true
	}
	cm, err := creditmemo.Get(r.Context(), pool, uuid)
	if errors.Is(err, creditmemo.ErrNotFound) {
		fail(w, http.StatusNotFound, "Credit memo not found.")
		return nil, "", "", false
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to load credit memo.")
		return nil, "", "", false
	}
	allowed, aerr := recordInScope(r.Context(), pool, scope, identityID, cm.OwnerUserID)
	if aerr != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return nil, "", "", false
	}
	if !allowed {
		logSecurityEvent(r, "idor_denied",
			"identity", identityID, "record", uuid, "resource", string(authz.ResourceCreditMemo),
			"action", string(action), "scope", string(scope))
		// 404, not 403: a 403 would confirm the id exists and let it be enumerated.
		fail(w, http.StatusNotFound, "Credit memo not found.")
		return nil, "", "", false
	}
	return pool, identityID, scope, true
}

// invoiceInScopeForUpdate checks the caller holds invoice:update and that the
// target invoice is within their scope, writing the response and returning
// false on denial (404 on scope denial, per the IDOR convention). Used by
// Apply/Unapply because those endpoints mutate an invoice's AR balance as a
// side effect of a credit-memo-side action.
func (h *CreditMemoOps) invoiceInScopeForUpdate(w http.ResponseWriter, r *http.Request, pool *pgxpool.Pool, identityID, invoiceUUID string) bool {
	decision, err := authz.Check(r.Context(), pool, identityID, authz.ResourceInvoice, authz.ActionUpdate)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return false
	}
	if !decision.Allowed {
		logSecurityEvent(r, "permission_denied",
			"identity", identityID, "resource", string(authz.ResourceInvoice), "action", string(authz.ActionUpdate))
		fail(w, http.StatusForbidden, "You do not have permission to update invoices.")
		return false
	}
	if decision.Scope == authz.ScopeAll {
		return true
	}
	inv, err := invoice.Get(r.Context(), pool, invoiceUUID)
	if errors.Is(err, invoice.ErrNotFound) {
		fail(w, http.StatusNotFound, "Invoice not found.")
		return false
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to load invoice.")
		return false
	}
	allowed, aerr := recordInScope(r.Context(), pool, decision.Scope, identityID, inv.OwnerUserID)
	if aerr != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return false
	}
	if !allowed {
		logSecurityEvent(r, "idor_denied",
			"identity", identityID, "record", invoiceUUID, "resource", string(authz.ResourceInvoice),
			"action", "update", "scope", string(decision.Scope))
		fail(w, http.StatusNotFound, "Invoice not found.")
		return false
	}
	return true
}

// paymentInScopeForUpdate checks the caller holds payment:update and that the
// payment a credit memo is being issued from is within their scope, writing the
// response and returning false on denial (404 on scope denial, per the IDOR
// convention). Issuing a memo from a payment consumes part of that payment's
// overpayment, so it changes the payment as a side effect of a credit-memo-side
// action -- the same reason invoiceInScopeForUpdate guards Apply/Unapply.
func (h *CreditMemoOps) paymentInScopeForUpdate(w http.ResponseWriter, r *http.Request, pool *pgxpool.Pool, identityID, paymentUUID string) bool {
	decision, err := authz.Check(r.Context(), pool, identityID, authz.ResourcePayment, authz.ActionUpdate)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return false
	}
	if !decision.Allowed {
		logSecurityEvent(r, "permission_denied",
			"identity", identityID, "resource", string(authz.ResourcePayment), "action", string(authz.ActionUpdate))
		fail(w, http.StatusForbidden, "You do not have permission to update payments.")
		return false
	}
	if decision.Scope == authz.ScopeAll {
		return true
	}
	pay, err := payment.Get(r.Context(), pool, paymentUUID)
	if errors.Is(err, payment.ErrNotFound) {
		fail(w, http.StatusNotFound, "Payment not found.")
		return false
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to load payment.")
		return false
	}
	allowed, aerr := recordInScope(r.Context(), pool, decision.Scope, identityID, pay.OwnerUserID)
	if aerr != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return false
	}
	if !allowed {
		logSecurityEvent(r, "idor_denied",
			"identity", identityID, "record", paymentUUID, "resource", string(authz.ResourcePayment),
			"action", "update", "scope", string(decision.Scope))
		fail(w, http.StatusNotFound, "Payment not found.")
		return false
	}
	return true
}

func (h *CreditMemoOps) Create(w http.ResponseWriter, r *http.Request) {
	pool, identityID, _, ok := h.authCreditMemo(w, r, authz.ActionCreate)
	if !ok {
		return
	}
	var in creditmemo.CreateCreditMemoInput
	raw, ok := readJSONBody(w, r, &in)
	if !ok {
		return
	}
	key, ok := idempotencyKeyFromRequest(w, r)
	if !ok {
		return
	}
	if key != "" {
		in.IdempotencyKey = callerIdempotencyKey(identityID, key)
		in.RequestHash = idempotency.HashRequest(raw)
	}
	// A new memo starts at DRFT and cannot move credit (spec AD-7), so Create
	// never applies. Reject rather than silently ignoring the field.
	if len(in.Applications) > 0 {
		fail(w, http.StatusBadRequest, "A new credit memo starts as a draft and cannot be applied; approve it first, then apply.")
		return
	}
	// Issuing from a payment consumes its overpayment, so the caller must be
	// allowed to change that payment and to see it.
	if in.SourcePaymentUUID != "" && !h.paymentInScopeForUpdate(w, r, pool, identityID, in.SourcePaymentUUID) {
		return
	}
	empID := resolveEmployeeID(r, identityID)
	cm, err := creditmemo.Create(auditCtx(r, ""), pool, in, empID)
	if err != nil {
		creditMemoFail(w, err, "Failed to create credit memo.")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"success": true, "creditMemo": cm})
}

func (h *CreditMemoOps) Get(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	pool, identityID, _, ok := h.authCreditMemoByUUID(w, r, uuid, authz.ActionRead)
	if !ok {
		return
	}
	cm, err := creditmemo.Get(r.Context(), pool, uuid)
	if err != nil {
		creditMemoFail(w, err, "Failed to load credit memo.")
		return
	}
	isSuperAdmin, err := authz.IsSuperAdmin(r.Context(), pool, identityID)
	if err != nil {
		creditMemoFail(w, err, "Failed to load credit memo.")
		return
	}
	info, err := creditmemo.GetApprovalInfo(r.Context(), pool, uuid, resolveEmployeeID(r, identityID), isSuperAdmin)
	if err != nil {
		creditMemoFail(w, err, "Failed to load credit memo.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "creditMemo": cm, "approval": info})
}

// Approve POST /api/tenant/credit-memos/{uuid}/approve — approval sign-off (AD-8).
func (h *CreditMemoOps) Approve(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	// ActionApprove, not ActionTransition -- approving a credit memo (DRFT->
	// APPV) is what authorizes real credit against AR, a deliberately distinct
	// capability from moving the record around (see authz/catalog.go).
	pool, identityID, _, ok := h.authCreditMemoByUUID(w, r, uuid, authz.ActionApprove)
	if !ok {
		return
	}
	isSuperAdmin, err := authz.IsSuperAdmin(r.Context(), pool, identityID)
	if err != nil {
		creditMemoFail(w, err, "Failed to approve credit memo.")
		return
	}
	empID := resolveEmployeeID(r, identityID)
	cm, err := creditmemo.Approve(auditCtx(r, ""), pool, uuid, empID, isSuperAdmin)
	if err != nil {
		if errors.Is(err, creditmemo.ErrNotApprover) {
			logSecurityEvent(r, "approval_denied", "identity", identityID, "record", uuid)
		}
		creditMemoFail(w, err, "Failed to approve credit memo.")
		return
	}
	if approvalFinalized(cm.StatusCode) {
		notifyCustomerApproved(r.Context(), h.cp, identityID, cm.Customer.ID, custResCreditMemo, custDisplayCreditMemo, cm.Number, cm.GrandTotal, uuid)
	}
	h.notifyCreditMemoChanged(pool)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "creditMemo": cm})
}

func (h *CreditMemoOps) Update(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("uuid")
	pool, identityID, _, ok := h.authCreditMemoByUUID(w, r, id, authz.ActionUpdate)
	if !ok {
		return
	}
	var in creditmemo.UpdateCreditMemoInput
	if _, ok := readJSONBody(w, r, &in); !ok {
		return
	}
	empID := resolveEmployeeID(r, identityID)
	after, err := creditmemo.Update(auditCtx(r, ""), pool, id, in, empID)
	if err != nil {
		creditMemoFail(w, err, "Failed to update credit memo.")
		return
	}
	h.notifyCreditMemoChanged(pool)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "creditMemo": after})
}

func (h *CreditMemoOps) Delete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("uuid")
	pool, identityID, _, ok := h.authCreditMemoByUUID(w, r, id, authz.ActionDelete)
	if !ok {
		return
	}
	empID := resolveEmployeeID(r, identityID)
	if err := creditmemo.SoftDelete(auditCtx(r, ""), pool, id, empID); err != nil {
		creditMemoFail(w, err, "Failed to delete credit memo.")
		return
	}
	writeJSON(w, http.StatusOK, models.APIResponse{Success: true, Message: "Credit memo deleted."})
}

func (h *CreditMemoOps) List(w http.ResponseWriter, r *http.Request) {
	pool, identityID, scope, ok := h.authCreditMemo(w, r, authz.ActionRead)
	if !ok {
		return
	}
	req := query.Request{Cursor: r.URL.Query().Get("cursor")}
	if l := r.URL.Query().Get("limit"); l != "" {
		if n, err := strconv.Atoi(l); err == nil {
			req.Limit = n
		}
	}
	page, err := creditmemo.Search(r.Context(), pool, string(scope), identityID, req)
	if err != nil {
		creditMemoFail(w, err, "Failed to list credit memos.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true, "scope": scope, "records": page.Records,
		"nextCursor": page.NextCursor, "hasMore": page.HasMore,
	})
}

func (h *CreditMemoOps) Search(w http.ResponseWriter, r *http.Request) {
	pool, identityID, scope, ok := h.authCreditMemo(w, r, authz.ActionRead)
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
	page, err := creditmemo.Search(r.Context(), pool, string(scope), identityID, req)
	if err != nil {
		creditMemoFail(w, err, "Failed to search credit memos.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true, "scope": scope, "records": page.Records,
		"nextCursor": page.NextCursor, "hasMore": page.HasMore,
	})
}

// Reject POST /api/tenant/credit-memos/{uuid}/reject  body {"reason":"..."}
// Rejects the credit memo named by {uuid}, which must be awaiting approval: it is flagged rejected in place until it is edited, keeping the
// reason. Authorized like Approve (an approver's veto, not a vote): the caller
// must be a configured approver of the current status, or a super admin.
func (h *CreditMemoOps) Reject(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	pool, identityID, _, ok := h.authCreditMemoByUUID(w, r, uuid, authz.ActionApprove)
	if !ok {
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "Invalid request body.")
		return
	}
	isSuperAdmin, err := authz.IsSuperAdmin(r.Context(), pool, identityID)
	if err != nil {
		creditMemoFail(w, err, "Failed to reject credit memo.")
		return
	}
	empID := resolveEmployeeID(r, identityID)
	rec, err := creditmemo.Reject(auditCtx(r, ""), pool, uuid, empID, isSuperAdmin, req.Reason)
	if err != nil {
		if errors.Is(err, creditmemo.ErrNotApprover) {
			logSecurityEvent(r, "approval_denied", "identity", identityID, "record", uuid)
		}
		creditMemoFail(w, err, "Failed to reject credit memo.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "creditMemo": rec})
}
