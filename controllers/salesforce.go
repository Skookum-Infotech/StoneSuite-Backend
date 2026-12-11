package controllers

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/connhealth"
	"stonesuite-backend/middleware"
	"stonesuite-backend/salesforce"
)

// SalesforceOps handles the Salesforce connection endpoints.
//
// The connection is tenant-global settings (one Salesforce org per tenant), so
// like HubSpotOps there is no per-record IDOR scope check beyond the
// integration:<action> permission.
//
// Routes (all under /api/tenant/integrations/salesforce):
//
//	GET  ""          — connection status (integration:read)
//	POST /connect    — start OAuth, returns the Salesforce consent URL (integration:configure)
//	POST /callback   — finish OAuth with code/state (integration:configure)
//	POST /check      — live read proving the tokens work (integration:configure)
//	POST /disconnect — revoke and delete the connection (integration:configure)
type SalesforceOps struct {
	svc *salesforce.Service
}

// NewSalesforceOps constructs the handler group.
func NewSalesforceOps(svc *salesforce.Service) *SalesforceOps {
	return &SalesforceOps{svc: svc}
}

// authSalesforce resolves JWT + tenant pool + the integration:<action> grant
// (shared with HubSpot and the sync-rules endpoints, controllers/integration_rules.go).
// It returns the tenant user id (users.id), which the OAuth state is bound to.
func (h *SalesforceOps) authSalesforce(w http.ResponseWriter, r *http.Request, action authz.Action) (*pgxpool.Pool, string, bool) {
	return authIntegration(w, r, action)
}

// salesforceFail maps a service error to an HTTP response.
func salesforceFail(w http.ResponseWriter, r *http.Request, err error, serverMsg string) {
	switch {
	case errors.Is(err, salesforce.ErrNotConfigured):
		fail(w, http.StatusServiceUnavailable, "Salesforce is not configured on this server.")
	case errors.Is(err, salesforce.ErrCipherUnavailable):
		fail(w, http.StatusServiceUnavailable, "Salesforce cannot be connected: secret encryption is not configured.")
	case errors.Is(err, salesforce.ErrInvalidState):
		logSecurityEvent(r, "salesforce_invalid_state")
		fail(w, http.StatusBadRequest, "This Salesforce authorization has expired or was already used. Start the connection again.")
	case errors.Is(err, salesforce.ErrNotConnected):
		fail(w, http.StatusNotFound, "Salesforce is not connected.")
	case errors.Is(err, connhealth.ErrAppRefused):
		fail(w, http.StatusServiceUnavailable, "Salesforce is not accepting StoneSuite right now. Our team has been alerted and syncing resumes once it is fixed; there is nothing to reconnect.")
	case errors.Is(err, salesforce.ErrReauthRequired):
		fail(w, http.StatusConflict, "The Salesforce connection has expired. Disconnect and connect again.")
	case errors.Is(err, salesforce.ErrSyncInProgress):
		fail(w, http.StatusConflict, "A Salesforce sync is already running. Try again in a moment.")
	default:
		slog.Error("salesforce request failed",
			"request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusInternalServerError, serverMsg)
	}
}

// GetStatus GET /api/tenant/integrations/salesforce
func (h *SalesforceOps) GetStatus(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authSalesforce(w, r, authz.ActionRead)
	if !ok {
		return
	}
	// Opening the page is when a disconnect made on the provider's side is noticed.
	h.svc.Verify(r.Context(), pool)
	st, err := h.svc.Status(r.Context(), pool)
	if err != nil {
		salesforceFail(w, r, err, "Failed to load Salesforce status.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": st})
}

// Connect POST /api/tenant/integrations/salesforce/connect
func (h *SalesforceOps) Connect(w http.ResponseWriter, r *http.Request) {
	pool, userID, ok := h.authSalesforce(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	authURL, err := h.svc.Start(r.Context(), pool, userID)
	if err != nil {
		salesforceFail(w, r, err, "Failed to start the Salesforce connection.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "authUrl": authURL})
}

type salesforceCallbackRequest struct {
	Code  string `json:"code"`
	State string `json:"state"`
}

// Callback POST /api/tenant/integrations/salesforce/callback
func (h *SalesforceOps) Callback(w http.ResponseWriter, r *http.Request) {
	pool, userID, ok := h.authSalesforce(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	var req salesforceCallbackRequest
	if _, ok := readJSONBody(w, r, &req); !ok {
		return
	}
	req.Code, req.State = strings.TrimSpace(req.Code), strings.TrimSpace(req.State)
	if req.Code == "" || req.State == "" {
		fail(w, http.StatusBadRequest, "code and state are required.")
		return
	}
	st, err := h.svc.Complete(r.Context(), pool, userID, req.Code, req.State)
	if err != nil {
		salesforceFail(w, r, err, "Failed to complete the Salesforce connection.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": st})
}

// Check POST /api/tenant/integrations/salesforce/check — a live read through the
// stored tokens, so an admin can tell the connection still works.
func (h *SalesforceOps) Check(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authSalesforce(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	if err := h.svc.Check(r.Context(), pool); err != nil {
		var apiErr *salesforce.APIError
		if errors.As(err, &apiErr) {
			slog.Warn("salesforce check rejected", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
			fail(w, http.StatusBadGateway, "Salesforce rejected the request. Disconnect and connect again if this keeps happening.")
			return
		}
		salesforceFail(w, r, err, "Failed to check the Salesforce connection.")
		return
	}
	h.svc.MarkWorking(r.Context(), pool)
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// Disconnect POST /api/tenant/integrations/salesforce/disconnect
func (h *SalesforceOps) Disconnect(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authSalesforce(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	revoked, err := h.svc.Disconnect(r.Context(), pool)
	if err != nil {
		salesforceFail(w, r, err, "Failed to disconnect Salesforce.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "revoked": revoked})
}
