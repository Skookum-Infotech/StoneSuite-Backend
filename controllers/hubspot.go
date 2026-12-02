package controllers

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/hubspot"
	"stonesuite-backend/middleware"
	"stonesuite-backend/tenancy"
)

// HubSpotOps handles the HubSpot connection endpoints.
//
// The connection is tenant-global settings (one HubSpot account per tenant), so
// like QuickBooksOps there is no per-record IDOR scope check beyond the
// integration:<action> permission.
//
// Routes (all under /api/tenant/integrations/hubspot):
//
//	GET  ""          — connection status (integration:read)
//	POST /connect    — start OAuth, returns the HubSpot consent URL (integration:configure)
//	POST /callback   — finish OAuth with code/state (integration:configure)
//	POST /check      — live read proving the tokens work (integration:configure)
//	POST /disconnect — revoke and delete the connection (integration:configure)
//	POST /sync       — push changed leads/prospects/customers (integration:configure)
//	POST /sync/record — push one record now (integration:configure)
//	GET  /log        — recent sync activity (integration:read)
//	PUT  /auto-sync  — switch automatic pushing on or off (integration:configure)
type HubSpotOps struct {
	svc *hubspot.Service
}

// NewHubSpotOps constructs the handler group.
func NewHubSpotOps(svc *hubspot.Service) *HubSpotOps {
	return &HubSpotOps{svc: svc}
}

// authHubSpot resolves JWT + tenant pool + the integration:<action> grant. It
// returns the tenant user id (users.id), which the OAuth state is bound to.
func (h *HubSpotOps) authHubSpot(w http.ResponseWriter, r *http.Request, action authz.Action) (*pgxpool.Pool, string, bool) {
	payload, err := middleware.GetUserFromContext(r.Context())
	if err != nil || payload.ID == "" {
		fail(w, http.StatusUnauthorized, "Authentication required.")
		return nil, "", false
	}
	pool, err := tenancy.PoolFromContext(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant database not resolved.")
		return nil, "", false
	}
	decision, err := authz.Check(r.Context(), pool, payload.ID, authz.ResourceIntegration, action)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Permission check failed.")
		return nil, "", false
	}
	if !decision.Allowed {
		logSecurityEvent(r, "permission_denied",
			"resource", string(authz.ResourceIntegration), "action", string(action))
		fail(w, http.StatusForbidden, "You do not have permission to "+string(action)+" integrations.")
		return nil, "", false
	}
	// Not every token carries the user_id claim; fall back to the tenant user
	// row for this identity, as other handlers do.
	userID := payload.UserID
	if userID == "" && action == authz.ActionConfigure {
		if err := pool.QueryRow(r.Context(),
			`SELECT id::text FROM users WHERE identity_id = $1::uuid`, payload.ID).Scan(&userID); err != nil {
			slog.Warn("hubspot: no tenant user for identity",
				"request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
			fail(w, http.StatusUnauthorized, "Authentication required.")
			return nil, "", false
		}
	}
	return pool, userID, true
}

// hubspotFail maps a service error to an HTTP response.
func hubspotFail(w http.ResponseWriter, r *http.Request, err error, serverMsg string) {
	switch {
	case errors.Is(err, hubspot.ErrNotConfigured):
		fail(w, http.StatusServiceUnavailable, "HubSpot is not configured on this server.")
	case errors.Is(err, hubspot.ErrCipherUnavailable):
		fail(w, http.StatusServiceUnavailable, "HubSpot cannot be connected: secret encryption is not configured.")
	case errors.Is(err, hubspot.ErrInvalidState):
		logSecurityEvent(r, "hubspot_invalid_state")
		fail(w, http.StatusBadRequest, "This HubSpot authorization has expired or was already used. Start the connection again.")
	case errors.Is(err, hubspot.ErrNotConnected):
		fail(w, http.StatusNotFound, "HubSpot is not connected.")
	case errors.Is(err, hubspot.ErrReauthRequired):
		fail(w, http.StatusConflict, "The HubSpot connection has expired. Disconnect and connect again.")
	case errors.Is(err, hubspot.ErrSyncInProgress):
		fail(w, http.StatusConflict, "A HubSpot sync is already running. Try again in a moment.")
	default:
		slog.Error("hubspot request failed",
			"request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusInternalServerError, serverMsg)
	}
}

// GetStatus GET /api/tenant/integrations/hubspot
func (h *HubSpotOps) GetStatus(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authHubSpot(w, r, authz.ActionRead)
	if !ok {
		return
	}
	st, err := h.svc.Status(r.Context(), pool)
	if err != nil {
		hubspotFail(w, r, err, "Failed to load HubSpot status.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": st})
}

// Connect POST /api/tenant/integrations/hubspot/connect
func (h *HubSpotOps) Connect(w http.ResponseWriter, r *http.Request) {
	pool, userID, ok := h.authHubSpot(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	authURL, err := h.svc.Start(r.Context(), pool, userID)
	if err != nil {
		hubspotFail(w, r, err, "Failed to start the HubSpot connection.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "authUrl": authURL})
}

type hubspotCallbackRequest struct {
	Code  string `json:"code"`
	State string `json:"state"`
}

// Callback POST /api/tenant/integrations/hubspot/callback
func (h *HubSpotOps) Callback(w http.ResponseWriter, r *http.Request) {
	pool, userID, ok := h.authHubSpot(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	var req hubspotCallbackRequest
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
		hubspotFail(w, r, err, "Failed to complete the HubSpot connection.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": st})
}

// Check POST /api/tenant/integrations/hubspot/check — a live read through the
// stored tokens, so an admin can tell the connection still works.
func (h *HubSpotOps) Check(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authHubSpot(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	if err := h.svc.Check(r.Context(), pool); err != nil {
		var apiErr *hubspot.APIError
		if errors.As(err, &apiErr) {
			slog.Warn("hubspot check rejected", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
			fail(w, http.StatusBadGateway, "HubSpot rejected the request. Disconnect and connect again if this keeps happening.")
			return
		}
		hubspotFail(w, r, err, "Failed to check the HubSpot connection.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// Disconnect POST /api/tenant/integrations/hubspot/disconnect
func (h *HubSpotOps) Disconnect(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authHubSpot(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	revoked, err := h.svc.Disconnect(r.Context(), pool)
	if err != nil {
		hubspotFail(w, r, err, "Failed to disconnect HubSpot.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "revoked": revoked})
}
