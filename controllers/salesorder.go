package controllers

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/doclinks"
	"stonesuite-backend/idempotency"
	"stonesuite-backend/middleware"
	"stonesuite-backend/portal"
	"stonesuite-backend/query"
	"stonesuite-backend/salesorder"
	"stonesuite-backend/tenancy"
)

// SalesOrderOps handles the Sales Order endpoints: a dedicated relational
// module (header + line items), a sibling of the CRM customer table — not
// served through the generic /api/tenant/crm/{workflowKey} JSONB router
// (spec AD-1). Mirrors CRMOps' auth/IDOR/error-mapping conventions.
//
// Routes:
//
//	GET    /api/tenant/sales-orders                    — unfiltered list (cursor-paginated)
//	POST   /api/tenant/sales-orders/search              — filter + sort + search + pagination
//	POST   /api/tenant/sales-orders                     — create
//	GET    /api/tenant/sales-orders/{uuid}              — get (+ items)
//	PATCH  /api/tenant/sales-orders/{uuid}               — update
//	DELETE /api/tenant/sales-orders/{uuid}               — soft delete
//	POST   /api/tenant/sales-orders/{uuid}/transition    — status change
//	POST   /api/tenant/sales-orders/{uuid}/convert       — convert to an Invoice
//	GET    /api/tenant/sales-orders/{uuid}/inventory     — inventory tab
//	GET    /api/tenant/sales-orders/{uuid}/audit         — audit trail
//	GET    /api/tenant/sales-orders/schedule             — cross-order schedule calendar feed
//	GET    /api/tenant/sales-orders/{uuid}/schedule      — planned production schedule
//	PATCH  /api/tenant/sales-orders/{uuid}/schedule/{code} — update one schedule activity
type SalesOrderOps struct {
	cp *tenancy.ControlPlane
}

// NewSalesOrderOps constructs the handler group.
func NewSalesOrderOps(cp *tenancy.ControlPlane) *SalesOrderOps { return &SalesOrderOps{cp: cp} }

// authSO resolves JWT + tenant pool + the sales_order:<action> RBAC grant for
// requests with no specific record yet (list/search/create).
func (h *SalesOrderOps) authSO(w http.ResponseWriter, r *http.Request, action authz.Action) (*pgxpool.Pool, string, authz.Scope, bool) {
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
	decision, err := authz.Check(r.Context(), pool, payload.ID, authz.ResourceSalesOrder, action)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return nil, "", "", false
	}
	if !decision.Allowed {
		logSecurityEvent(r, "permission_denied",
			"identity", payload.ID, "resource", string(authz.ResourceSalesOrder), "action", string(action))
		fail(w, http.StatusForbidden, "You do not have permission to "+string(action)+" sales orders.")
		return nil, "", "", false
	}
	return pool, payload.ID, decision.Scope, true
}

// authSOByUUID resolves auth for a single-record action, then enforces the
// row-level IDOR guard: an own/team-scoped caller may only act on orders they
// own. Denial returns 404 (not 403) so callers cannot enumerate ids outside
// their scope — mirrors authCRMByRecordID. Sales Order has no team column
// (like the v2 customer table), so team scope behaves like own.
func (h *SalesOrderOps) authSOByUUID(w http.ResponseWriter, r *http.Request, uuid string, action authz.Action) (*pgxpool.Pool, string, *salesorder.Order, bool) {
	pool, identityID, scope, ok := h.authSO(w, r, action)
	if !ok {
		return nil, "", nil, false
	}
	order, err := salesorder.Get(r.Context(), pool, uuid)
	if errors.Is(err, salesorder.ErrNotFound) {
		fail(w, http.StatusNotFound, "Sales order not found.")
		return nil, "", nil, false
	}
	if err != nil {
		failLoad(w, err, "Failed to load sales order.")
		return nil, "", nil, false
	}
	if scope != authz.ScopeAll {
		allowed, aerr := recordInScope(r.Context(), pool, scope, identityID, order.OwnerUserID)
		if aerr != nil {
			fail(w, http.StatusInternalServerError, "Permission check failed.")
			return nil, "", nil, false
		}
		if !allowed {
			logSecurityEvent(r, "idor_denied",
				"identity", identityID, "record", uuid, "resource", "sales_order",
				"action", string(action), "scope", string(scope))
			fail(w, http.StatusNotFound, "Sales order not found.")
			return nil, "", nil, false
		}
	}
	return pool, identityID, order, true
}

// ---- list / search / create --------------------------------------------------

// List GET /api/tenant/sales-orders — the unfiltered default list, built from
// query params (?limit=&cursor=&search=) rather than a JSON body.
func (h *SalesOrderOps) List(w http.ResponseWriter, r *http.Request) {
	pool, identityID, scope, ok := h.authSO(w, r, authz.ActionRead)
	if !ok {
		return
	}
	req := query.Request{Cursor: r.URL.Query().Get("cursor"), Search: r.URL.Query().Get("search")}
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil {
		req.Limit = n
	}
	h.search(w, r, pool, identityID, scope, req)
}

// Search POST /api/tenant/sales-orders/search — full filter + sort + global
// search + keyset pagination, composed onto the caller's RBAC scope.
func (h *SalesOrderOps) Search(w http.ResponseWriter, r *http.Request) {
	pool, identityID, scope, ok := h.authSO(w, r, authz.ActionRead)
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
	h.search(w, r, pool, identityID, scope, req)
}

func (h *SalesOrderOps) search(w http.ResponseWriter, r *http.Request, pool *pgxpool.Pool, identityID string, scope authz.Scope, req query.Request) {
	page, err := salesorder.Search(r.Context(), pool, string(scope), identityID, req)
	if err != nil {
		soFail(w, err, "Failed to search sales orders.")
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

// Create POST /api/tenant/sales-orders
func (h *SalesOrderOps) Create(w http.ResponseWriter, r *http.Request) {
	pool, identityID, _, ok := h.authSO(w, r, authz.ActionCreate)
	if !ok {
		return
	}
	var in salesorder.CreateOrderInput
	raw, ok := readJSONBody(w, r, &in)
	if !ok {
		return
	}
	if strings.TrimSpace(in.InstallDate) == "" {
		fail(w, http.StatusBadRequest, errInstallDateRequired)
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
	order, err := salesorder.Create(r.Context(), pool, in, resolveEmployeeID(r, identityID))
	if err != nil {
		if writeSODuplicate(w, r, pool, identityID, err) {
			return
		}
		soFail(w, err, "Failed to create sales order.")
		return
	}
	auditSOMeta(r, pool, identityID, "create", order.ID, nil, order, soCreateExtraMeta(order))
	writeJSON(w, http.StatusCreated, map[string]any{"success": true, "salesOrder": order,
		"stockShortages": orderStockShortages(r, pool, order.ID)})
}

// ---- single record ------------------------------------------------------------

// Get GET /api/tenant/sales-orders/{uuid}
func (h *SalesOrderOps) Get(w http.ResponseWriter, r *http.Request) {
	pool, identityID, order, ok := h.authSOByUUID(w, r, r.PathValue("uuid"), authz.ActionRead)
	if !ok {
		return
	}
	isSuperAdmin, err := authz.IsSuperAdmin(r.Context(), pool, identityID)
	if err != nil {
		soFail(w, err, "Failed to load sales order.")
		return
	}
	info, err := salesorder.GetApprovalInfo(r.Context(), pool, order.ID, resolveEmployeeID(r, identityID), isSuperAdmin)
	if err != nil {
		soFail(w, err, "Failed to load sales order.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "salesOrder": order, "approval": info,
		"workflow":       workflowBlockFor(r, pool, identityID, doclinks.KindSalesOrder, order.ID),
		"stockShortages": orderStockShortages(r, pool, order.ID)})
}

// Update PATCH /api/tenant/sales-orders/{uuid}
func (h *SalesOrderOps) Update(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	pool, identityID, before, ok := h.authSOByUUID(w, r, uuid, authz.ActionUpdate)
	if !ok {
		return
	}
	var in salesorder.UpdateOrderInput
	if _, ok := readJSONBody(w, r, &in); !ok {
		return
	}
	if strings.TrimSpace(in.InstallDate) == "" {
		fail(w, http.StatusBadRequest, errInstallDateRequired)
		return
	}
	after, err := salesorder.Update(r.Context(), pool, uuid, in, resolveEmployeeID(r, identityID))
	if err != nil {
		soFail(w, err, "Failed to update sales order.")
		return
	}
	auditSO(r, pool, identityID, "update", uuid, before, after)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "salesOrder": after,
		"stockShortages": orderStockShortages(r, pool, uuid)})
}

// Delete DELETE /api/tenant/sales-orders/{uuid}
func (h *SalesOrderOps) Delete(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	pool, identityID, before, ok := h.authSOByUUID(w, r, uuid, authz.ActionDelete)
	if !ok {
		return
	}
	if err := salesorder.SoftDelete(r.Context(), pool, uuid, resolveEmployeeID(r, identityID)); err != nil {
		soFail(w, err, "Failed to delete sales order.")
		return
	}
	auditSODelete(r, pool, identityID, uuid, before)
	if soVisibleToCustomer(before.StatusCode) {
		notifyCustomerEvent(r.Context(), h.cp, identityID, before.Customer.ID,
			customerDeletedCopy().event(customerEventDeleted, custResSalesOrder, soDisplayName, before.Number, uuid, before.GrandTotal, time.Now()))
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "message": "Sales order deleted."})
}

// soDisplayName is the customer-facing document name used in sales order emails.
const soDisplayName = "Sales Order"

// soVisibleToCustomer reports whether a sales order in statusCode is shown in
// the customer portal, i.e. whether the customer knew of it before a delete.
func soVisibleToCustomer(statusCode string) bool {
	vis, ok := portal.Visible(portal.ModuleSalesOrder)
	return ok && slices.Contains(vis.StatusCodes, statusCode)
}

// Transition POST /api/tenant/sales-orders/{uuid}/transition  body {"toStatusCode":"..."}
func (h *SalesOrderOps) Transition(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	pool, identityID, before, ok := h.authSOByUUID(w, r, uuid, authz.ActionTransition)
	if !ok {
		return
	}
	var req struct {
		ToStatusCode string `json:"toStatusCode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ToStatusCode == "" {
		fail(w, http.StatusBadRequest, "toStatusCode is required.")
		return
	}
	order, err := salesorder.Transition(r.Context(), pool, uuid, req.ToStatusCode, resolveEmployeeID(r, identityID))
	if err != nil {
		soFail(w, err, "Failed to apply transition.")
		return
	}
	auditSO(r, pool, identityID, "transition", uuid, before, order)
	notifyCustomerStatus(r.Context(), h.cp, identityID, order.Customer.ID, custResSalesOrder, order.StatusCode, soDisplayName, order.Number, order.GrandTotal, uuid)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "salesOrder": order})
}

// Approve POST /api/tenant/sales-orders/{uuid}/approve
// Records the calling employee's approval sign-off on the order at its current
// status (AD-10). RBAC gate is the transition action; being an eligible
// approver is governed additionally by the sales_order_approver configuration
// (a non-approver gets 403; a status with no approvers gets 409).
func (h *SalesOrderOps) Approve(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	pool, identityID, before, ok := h.authSOByUUID(w, r, uuid, authz.ActionTransition)
	if !ok {
		return
	}
	isSuperAdmin, err := authz.IsSuperAdmin(r.Context(), pool, identityID)
	if err != nil {
		soFail(w, err, "Failed to approve sales order.")
		return
	}
	order, err := salesorder.Approve(r.Context(), pool, uuid, resolveEmployeeID(r, identityID), isSuperAdmin)
	if err != nil {
		if errors.Is(err, salesorder.ErrNotApprover) {
			logSecurityEvent(r, "approval_denied", "identity", identityID, "record", uuid)
		}
		soFail(w, err, "Failed to approve sales order.")
		return
	}
	auditSO(r, pool, identityID, "approve", uuid, before, order)
	if approvalFinalized(order.StatusCode) {
		notifyCustomerApproved(r.Context(), h.cp, identityID, order.Customer.ID, "sales_order", "Sales Order", order.Number, order.GrandTotal, uuid)
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "salesOrder": order})
}

// Inventory GET /api/tenant/sales-orders/{uuid}/inventory
func (h *SalesOrderOps) Inventory(w http.ResponseWriter, r *http.Request) {
	pool, identityID, _, ok := h.authSOByUUID(w, r, r.PathValue("uuid"), authz.ActionRead)
	if !ok {
		return
	}
	// The inventory tab reads inventory_item-resource tables (stock and
	// allocation aggregated tenant-wide), so require inventory_item:read in
	// addition to sales_order:read — a caller with only sales_order:read must
	// not see warehouse stock they'd be denied at GET /inventory/items.
	invDecision, err := authz.Check(r.Context(), pool, identityID, authz.ResourceInventoryItem, authz.ActionRead)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return
	}
	if !invDecision.Allowed {
		logSecurityEvent(r, "permission_denied",
			"identity", identityID, "resource", string(authz.ResourceInventoryItem),
			"action", string(authz.ActionRead), "sales_order", r.PathValue("uuid"))
		fail(w, http.StatusForbidden, "You do not have permission to read inventory.")
		return
	}
	items, err := salesorder.InventoryForOrder(r.Context(), pool, r.PathValue("uuid"))
	if err != nil {
		soFail(w, err, "Failed to load inventory tab.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "items": items})
}

// Reject POST /api/tenant/sales-orders/{uuid}/reject  body {"reason":"..."}
// Rejects the sales order named by {uuid}, which must be awaiting approval: it is sent back to Draft, keeping the
// reason. Authorized like Approve (an approver's veto, not a vote): the caller
// must be a configured approver of the current status, or a super admin.
func (h *SalesOrderOps) Reject(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	pool, identityID, before, ok := h.authSOByUUID(w, r, uuid, authz.ActionTransition)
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
		soFail(w, err, "Failed to reject sales order.")
		return
	}
	empID := resolveEmployeeID(r, identityID)
	rec, err := salesorder.Reject(r.Context(), pool, uuid, empID, isSuperAdmin, req.Reason)
	if err != nil {
		if errors.Is(err, salesorder.ErrNotApprover) {
			logSecurityEvent(r, "approval_denied", "identity", identityID, "record", uuid)
		}
		soFail(w, err, "Failed to reject sales order.")
		return
	}
	auditSO(r, pool, identityID, "reject", uuid, before, rec)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "salesOrder": rec})
}
