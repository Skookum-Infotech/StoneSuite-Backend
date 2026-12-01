package controllers

import (
	"errors"
	"net/http"

	"stonesuite-backend/authz"
	"stonesuite-backend/middleware"
	"stonesuite-backend/quickbooks"
	"stonesuite-backend/tenancy"
)

// MatchedAccounts GET /api/tenant/integrations/quickbooks/accounts
//
// Which StoneSuite chart-of-accounts accounts QuickBooks has a counterpart for, so the
// item form can offer only accounts an item can be sent with. It follows the item's own
// read grant, not integration:read: anyone who edits an item needs the answer, and it
// reveals nothing about QuickBooks beyond which of their own accounts it matches.
//
// connected=false, with no accounts, while QuickBooks is not connected; the form then
// offers every account as usual.
func (h *QuickBooksOps) MatchedAccounts(w http.ResponseWriter, r *http.Request) {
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
	decision, err := authz.Check(r.Context(), pool, payload.ID, authz.ResourceInventoryItem, authz.ActionRead)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return
	}
	if !decision.Allowed {
		logSecurityEvent(r, "permission_denied", "resource", string(authz.ResourceInventoryItem), "action", string(authz.ActionRead))
		fail(w, http.StatusForbidden, "You do not have permission to view items.")
		return
	}

	ids, err := h.svc.MatchedAccountIDs(r.Context(), pool)
	if errors.Is(err, quickbooks.ErrNotConnected) {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "connected": false, "accountIds": []string{}})
		return
	}
	if err != nil {
		qboFail(w, r, err, "Failed to load the QuickBooks accounts.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "connected": true, "accountIds": ids})
}
