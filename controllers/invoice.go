package controllers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/doclinks"
	"stonesuite-backend/idempotency"
	"stonesuite-backend/invoice"
	"stonesuite-backend/middleware"
	"stonesuite-backend/models"
	"stonesuite-backend/query"
	"stonesuite-backend/square"
	"stonesuite-backend/stripe"
	"stonesuite-backend/tenancy"
)

type InvoiceOps struct {
	cp *tenancy.ControlPlane
	// invoiceChanged, when set, is told after an invoice is edited, approved or changes
	// status, so QuickBooks can be brought up to date (see quickbooks.AutoSyncTrigger).
	// It must return quickly.
	invoiceChanged func(pool *pgxpool.Pool)
	// payLinks makes pay-online links in the tenant's own Stripe; see WithPayLinker.
	payLinks *stripe.Service
	// squareLinks does the same in the tenant's own Square.
	squareLinks *square.Service
}

func NewInvoiceOps(cp *tenancy.ControlPlane) *InvoiceOps { return &InvoiceOps{cp: cp} }

// WithInvoiceChangeHook returns h set to call fn after an invoice is edited or moves status.
func (h *InvoiceOps) WithInvoiceChangeHook(fn func(pool *pgxpool.Pool)) *InvoiceOps {
	h.invoiceChanged = fn
	return h
}

// notifyInvoiceChanged calls the invoice-change hook, if any.
func (h *InvoiceOps) notifyInvoiceChanged(pool *pgxpool.Pool) {
	if h.invoiceChanged != nil {
		h.invoiceChanged(pool)
	}
}

func (h *InvoiceOps) authInvoice(w http.ResponseWriter, r *http.Request, action authz.Action) (*pgxpool.Pool, string, authz.Scope, bool) {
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
	decision, err := authz.Check(r.Context(), pool, payload.ID, authz.ResourceInvoice, action)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return nil, "", "", false
	}
	if !decision.Allowed {
		logSecurityEvent(r, "permission_denied",
			"identity", payload.ID, "resource", string(authz.ResourceInvoice), "action", string(action))
		fail(w, http.StatusForbidden, "You do not have permission to "+string(action)+" invoices.")
		return nil, "", "", false
	}
	return pool, payload.ID, decision.Scope, true
}

func (h *InvoiceOps) authInvoiceByUUID(w http.ResponseWriter, r *http.Request, uuid string, action authz.Action) (*pgxpool.Pool, string, authz.Scope, bool) {
	pool, identityID, scope, ok := h.authInvoice(w, r, action)
	if !ok {
		return nil, "", "", false
	}
	if scope == authz.ScopeAll {
		return pool, identityID, scope, true
	}
	inv, err := invoice.Get(r.Context(), pool, uuid)
	if errors.Is(err, invoice.ErrNotFound) {
		fail(w, http.StatusNotFound, "Invoice not found.")
		return nil, "", "", false
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to load invoice.")
		return nil, "", "", false
	}
	allowed, aerr := recordInScope(r.Context(), pool, scope, identityID, inv.OwnerUserID)
	if aerr != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return nil, "", "", false
	}
	if !allowed {
		logSecurityEvent(r, "idor_denied",
			"identity", identityID, "record", uuid, "resource", string(authz.ResourceInvoice),
			"action", string(action), "scope", string(scope))
		fail(w, http.StatusNotFound, "Invoice not found.")
		return nil, "", "", false
	}
	return pool, identityID, scope, true
}

func (h *InvoiceOps) Create(w http.ResponseWriter, r *http.Request) {
	pool, identityID, _, ok := h.authInvoice(w, r, authz.ActionCreate)
	if !ok {
		return
	}
	var in invoice.CreateInvoiceInput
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
	empID := resolveEmployeeID(r, identityID)
	inv, err := invoice.Create(auditCtx(r, ""), pool, in, empID)
	if err != nil {
		invoiceFail(w, err, "Failed to create invoice.")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"success": true, "invoice": inv})
}

func (h *InvoiceOps) Get(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	pool, identityID, _, ok := h.authInvoiceByUUID(w, r, uuid, authz.ActionRead)
	if !ok {
		return
	}
	inv, err := invoice.Get(r.Context(), pool, uuid)
	if err != nil {
		invoiceFail(w, err, "Failed to load invoice.")
		return
	}
	isSuperAdmin, err := authz.IsSuperAdmin(r.Context(), pool, identityID)
	if err != nil {
		invoiceFail(w, err, "Failed to load invoice.")
		return
	}
	info, err := invoice.GetApprovalInfo(r.Context(), pool, uuid, resolveEmployeeID(r, identityID), isSuperAdmin)
	if err != nil {
		invoiceFail(w, err, "Failed to load invoice.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "invoice": inv, "approval": info, "workflow": workflowBlockFor(r, pool, identityID, doclinks.KindInvoice, uuid)})
}

// Approve POST /api/tenant/invoices/{uuid}/approve — approval sign-off (AD-8).
func (h *InvoiceOps) Approve(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	pool, identityID, _, ok := h.authInvoiceByUUID(w, r, uuid, authz.ActionTransition)
	if !ok {
		return
	}
	isSuperAdmin, err := authz.IsSuperAdmin(r.Context(), pool, identityID)
	if err != nil {
		invoiceFail(w, err, "Failed to approve invoice.")
		return
	}
	empID := resolveEmployeeID(r, identityID)
	inv, err := invoice.Approve(auditCtx(r, ""), pool, uuid, empID, isSuperAdmin)
	if err != nil {
		if errors.Is(err, invoice.ErrNotApprover) {
			logSecurityEvent(r, "approval_denied", "identity", identityID, "record", uuid)
		}
		invoiceFail(w, err, "Failed to approve invoice.")
		return
	}
	if approvalFinalized(inv.StatusCode) {
		notifyCustomerApproved(r.Context(), h.cp, identityID, inv.Customer.ID, "invoice", "Invoice", inv.Number, inv.GrandTotal, uuid)
	}
	h.notifyInvoiceChanged(pool)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "invoice": inv})
}

func (h *InvoiceOps) Update(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("uuid")
	pool, identityID, _, ok := h.authInvoiceByUUID(w, r, id, authz.ActionUpdate)
	if !ok {
		return
	}
	var in invoice.UpdateInvoiceInput
	if _, ok := readJSONBody(w, r, &in); !ok {
		return
	}
	empID := resolveEmployeeID(r, identityID)
	after, err := invoice.Update(auditCtx(r, ""), pool, id, in, empID)
	if err != nil {
		invoiceFail(w, err, "Failed to update invoice.")
		return
	}
	h.notifyInvoiceChanged(pool)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "invoice": after})
}

func (h *InvoiceOps) Delete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("uuid")
	pool, identityID, _, ok := h.authInvoiceByUUID(w, r, id, authz.ActionDelete)
	if !ok {
		return
	}
	empID := resolveEmployeeID(r, identityID)
	if err := invoice.SoftDelete(auditCtx(r, ""), pool, id, empID); err != nil {
		invoiceFail(w, err, "Failed to delete invoice.")
		return
	}
	writeJSON(w, http.StatusOK, models.APIResponse{Success: true, Message: "Invoice deleted."})
}

func (h *InvoiceOps) List(w http.ResponseWriter, r *http.Request) {
	pool, identityID, scope, ok := h.authInvoice(w, r, authz.ActionRead)
	if !ok {
		return
	}
	req := query.Request{Cursor: r.URL.Query().Get("cursor")}
	if l := r.URL.Query().Get("limit"); l != "" {
		if n, err := strconv.Atoi(l); err == nil {
			req.Limit = n
		}
	}
	page, err := invoice.Search(r.Context(), pool, string(scope), identityID, req)
	if err != nil {
		invoiceFail(w, err, "Failed to list invoices.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true, "scope": scope, "records": page.Records,
		"nextCursor": page.NextCursor, "hasMore": page.HasMore,
	})
}

func (h *InvoiceOps) Search(w http.ResponseWriter, r *http.Request) {
	pool, identityID, scope, ok := h.authInvoice(w, r, authz.ActionRead)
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
	page, err := invoice.Search(r.Context(), pool, string(scope), identityID, req)
	if err != nil {
		invoiceFail(w, err, "Failed to search invoices.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true, "scope": scope, "records": page.Records,
		"nextCursor": page.NextCursor, "hasMore": page.HasMore,
	})
}

// Reject POST /api/tenant/invoices/{uuid}/reject  body {"reason":"..."}
// Rejects the invoice named by {uuid}, which must be awaiting approval: it is sent back to Draft, keeping the
// reason. Authorized like Approve (an approver's veto, not a vote): the caller
// must be a configured approver of the current status, or a super admin.
func (h *InvoiceOps) Reject(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	pool, identityID, _, ok := h.authInvoiceByUUID(w, r, uuid, authz.ActionTransition)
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
		invoiceFail(w, err, "Failed to reject invoice.")
		return
	}
	empID := resolveEmployeeID(r, identityID)
	rec, err := invoice.Reject(auditCtx(r, ""), pool, uuid, empID, isSuperAdmin, req.Reason)
	if err != nil {
		if errors.Is(err, invoice.ErrNotApprover) {
			logSecurityEvent(r, "approval_denied", "identity", identityID, "record", uuid)
		}
		invoiceFail(w, err, "Failed to reject invoice.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "invoice": rec})
}
