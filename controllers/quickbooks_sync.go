package controllers

import (
	"errors"
	"log/slog"
	"net/http"

	"stonesuite-backend/authz"
	"stonesuite-backend/middleware"
	"stonesuite-backend/quickbooks"
)

// SyncCustomers POST /api/tenant/integrations/quickbooks/sync/customers
// (integration:configure). Runs one two-way customer sync, newest edit wins,
// and answers with what it did. Per-customer problems do not fail the request;
// they are counted in the result and written to the sync log.
func (h *QuickBooksOps) SyncCustomers(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authQBO(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	payload, err := middleware.GetUserFromContext(r.Context())
	if err != nil {
		fail(w, http.StatusUnauthorized, "Authentication required.")
		return
	}
	res, err := h.svc.SyncCustomers(r.Context(), pool, payload.ID)
	if err != nil {
		var apiErr *quickbooks.APIError
		if errors.As(err, &apiErr) {
			slog.Warn("quickbooks customer sync rejected", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
			fail(w, http.StatusBadGateway, "QuickBooks rejected the request. See recent activity for details.")
			return
		}
		qboFail(w, r, err, "Failed to sync customers with QuickBooks.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "result": res})
}

type qboAutoSyncRequest struct {
	Enabled *bool `json:"enabled"`
}

// SetAutoSync PUT /api/tenant/integrations/quickbooks/auto-sync  body {"enabled":bool}
// (integration:configure). Switches automatic syncing on or off and answers with
// the refreshed connection status.
func (h *QuickBooksOps) SetAutoSync(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authQBO(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	var req qboAutoSyncRequest
	if _, ok := readJSONBody(w, r, &req); !ok {
		return
	}
	if req.Enabled == nil {
		fail(w, http.StatusBadRequest, "enabled is required.")
		return
	}
	if err := h.svc.SetAutoSync(r.Context(), pool, *req.Enabled); err != nil {
		qboFail(w, r, err, "Failed to change automatic QuickBooks sync.")
		return
	}
	st, err := h.svc.Status(r.Context(), pool)
	if err != nil {
		qboFail(w, r, err, "Failed to load QuickBooks status.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": st})
}

// SyncItems POST /api/tenant/integrations/quickbooks/sync/items (integration:configure).
// Runs one two-way item sync, newest edit winning, and answers with what it did.
func (h *QuickBooksOps) SyncItems(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authQBO(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	res, err := h.svc.SyncItems(r.Context(), pool)
	if err != nil {
		var apiErr *quickbooks.APIError
		if errors.As(err, &apiErr) {
			slog.Warn("quickbooks item sync rejected", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
			fail(w, http.StatusBadGateway, "QuickBooks rejected the request. See recent activity for details.")
			return
		}
		qboFail(w, r, err, "Failed to sync items with QuickBooks.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "result": res})
}

// SyncInvoices POST /api/tenant/integrations/quickbooks/sync/invoices (integration:configure).
// Runs one two-way invoice sync, newest edit winning, and answers with what it did.
// Customers and items must be synced first: an invoice only goes once both are linked.
func (h *QuickBooksOps) SyncInvoices(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authQBO(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	res, err := h.svc.SyncInvoices(r.Context(), pool)
	if err != nil {
		var apiErr *quickbooks.APIError
		if errors.As(err, &apiErr) {
			slog.Warn("quickbooks invoice sync rejected", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
			fail(w, http.StatusBadGateway, "QuickBooks rejected the request. See recent activity for details.")
			return
		}
		qboFail(w, r, err, "Failed to sync invoices with QuickBooks.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "result": res})
}

// SyncPayments POST /api/tenant/integrations/quickbooks/sync/payments (integration:configure).
// Runs one two-way payment sync, newest edit winning, and answers with what it did.
// Customers and invoices must be synced first: a payment only goes once both are linked.
func (h *QuickBooksOps) SyncPayments(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authQBO(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	res, err := h.svc.SyncPayments(r.Context(), pool)
	if err != nil {
		var apiErr *quickbooks.APIError
		if errors.As(err, &apiErr) {
			slog.Warn("quickbooks payment sync rejected", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
			fail(w, http.StatusBadGateway, "QuickBooks rejected the request. See recent activity for details.")
			return
		}
		qboFail(w, r, err, "Failed to sync payments with QuickBooks.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "result": res})
}

// SyncCreditMemos POST /api/tenant/integrations/quickbooks/sync/credit-memos (integration:configure).
// Runs one two-way credit memo sync (the memos, then where each was applied to an invoice),
// newest edit winning, and answers with what it did. Customers, items and invoices must be
// synced first.
func (h *QuickBooksOps) SyncCreditMemos(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authQBO(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	res, err := h.svc.SyncCreditMemos(r.Context(), pool)
	if err != nil {
		var apiErr *quickbooks.APIError
		if errors.As(err, &apiErr) {
			slog.Warn("quickbooks credit memo sync rejected", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
			fail(w, http.StatusBadGateway, "QuickBooks rejected the request. See recent activity for details.")
			return
		}
		qboFail(w, r, err, "Failed to sync credit memos with QuickBooks.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "result": res})
}

// SyncRefunds POST /api/tenant/integrations/quickbooks/sync/refunds (integration:configure).
// Runs one two-way refund sync (StoneSuite's sent refunds against QuickBooks refund receipts),
// newest edit winning, and answers with what it did. Customers must be synced first.
func (h *QuickBooksOps) SyncRefunds(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authQBO(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	res, err := h.svc.SyncRefunds(r.Context(), pool)
	if err != nil {
		var apiErr *quickbooks.APIError
		if errors.As(err, &apiErr) {
			slog.Warn("quickbooks refund sync rejected", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
			fail(w, http.StatusBadGateway, "QuickBooks rejected the request. See recent activity for details.")
			return
		}
		qboFail(w, r, err, "Failed to sync refunds with QuickBooks.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "result": res})
}
