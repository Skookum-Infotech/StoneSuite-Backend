package controllers

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/middleware"
	"stonesuite-backend/square"
	"stonesuite-backend/tenancy"
)

// maxSquareBodyBytes bounds the settings form: a token, a key and two short ids.
const maxSquareBodyBytes = 4 << 10

// SquareOps handles the tenant's Square connection. The token is the tenant's own,
// entered here and stored encrypted; none comes from the server's environment.
//
// Routes (all under /api/tenant/integrations/square):
//
//	GET  ""          — status, never the secrets (integration:read)
//	POST ""          — save a token, environment, location and/or signature key (integration:configure)
//	POST /check      — test the stored token (integration:configure)
//	GET  /locations  — the account's active locations (integration:configure)
//	PUT  /location   — choose the location links are made for (integration:configure)
//	POST /disconnect — take links down and forget the token (integration:configure)
type SquareOps struct {
	svc *square.Service
}

// NewSquareOps constructs the handler group.
func NewSquareOps(svc *square.Service) *SquareOps {
	return &SquareOps{svc: svc}
}

// squareFail maps a service error to an HTTP response.
func squareFail(w http.ResponseWriter, r *http.Request, err error, serverMsg string) {
	var apiErr *square.APIError
	switch {
	case errors.Is(err, square.ErrCipherUnavailable):
		fail(w, http.StatusServiceUnavailable, "Square cannot be connected: secret encryption is not configured.")
	case errors.Is(err, square.ErrBadToken):
		fail(w, http.StatusBadRequest, "Enter your Square access token.")
	case errors.Is(err, square.ErrBadEnvironment):
		fail(w, http.StatusBadRequest, "Choose Sandbox or Production.")
	case errors.Is(err, square.ErrNoLocation):
		fail(w, http.StatusUnprocessableEntity, "This Square account has no active location.")
	case errors.Is(err, square.ErrBadLocation):
		fail(w, http.StatusBadRequest, "Choose one of this Square account's active locations.")
	case errors.Is(err, square.ErrNotConnected):
		fail(w, http.StatusNotFound, "Square is not connected.")
	case errors.Is(err, square.ErrAuth):
		// 422, not 401: a 401 would sign the user out of StoneSuite.
		fail(w, http.StatusUnprocessableEntity, "Square refused this token. Check it and the environment, and try again.")
	case errors.As(err, &apiErr):
		slog.Warn("square rejected a request", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusUnprocessableEntity, "Square said: "+apiErr.Message)
	default:
		slog.Error("square request failed", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusInternalServerError, serverMsg)
	}
}

// writeStatus answers with the tenant's current connection status.
func (h *SquareOps) writeStatus(w http.ResponseWriter, r *http.Request, pool *pgxpool.Pool) {
	tenant, err := tenancy.TenantFromContext(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant not resolved.")
		return
	}
	st, err := h.svc.Status(r.Context(), pool, tenant.ID)
	if err != nil {
		squareFail(w, r, err, "Failed to load Square status.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": st})
}

// GetStatus GET /api/tenant/integrations/square
func (h *SquareOps) GetStatus(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionRead)
	if !ok {
		return
	}
	h.writeStatus(w, r, pool)
}

type squareConnectRequest struct {
	AccessToken string `json:"accessToken"`
	Environment string `json:"environment"`
	LocationID  string `json:"locationId"`
	WebhookKey  string `json:"webhookKey"`
}

// Connect POST /api/tenant/integrations/square
func (h *SquareOps) Connect(w http.ResponseWriter, r *http.Request) {
	pool, userID, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	tenant, err := tenancy.TenantFromContext(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant not resolved.")
		return
	}
	var req squareConnectRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSquareBodyBytes)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "Invalid request body.")
		return
	}
	err = h.svc.Connect(r.Context(), pool, tenant.ID, userID, square.ConnectInput{
		AccessToken: req.AccessToken, Environment: req.Environment, LocationID: req.LocationID, WebhookKey: req.WebhookKey,
	})
	if err != nil {
		squareFail(w, r, err, "Failed to connect Square.")
		return
	}
	logSecurityEvent(r, "square_token_saved")
	h.writeStatus(w, r, pool)
}

// Check POST /api/tenant/integrations/square/check
func (h *SquareOps) Check(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	if err := h.svc.Check(r.Context(), pool); err != nil {
		squareFail(w, r, err, "Failed to check the Square connection.")
		return
	}
	h.writeStatus(w, r, pool)
}

// Locations GET /api/tenant/integrations/square/locations
func (h *SquareOps) Locations(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	locs, err := h.svc.Locations(r.Context(), pool)
	if err != nil {
		squareFail(w, r, err, "Failed to load the Square locations.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "locations": locs})
}

type squareLocationRequest struct {
	LocationID string `json:"locationId"`
}

// SetLocation PUT /api/tenant/integrations/square/location
func (h *SquareOps) SetLocation(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	var req squareLocationRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSquareBodyBytes)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "Invalid request body.")
		return
	}
	if err := h.svc.SetLocation(r.Context(), pool, req.LocationID); err != nil {
		squareFail(w, r, err, "Failed to choose the Square location.")
		return
	}
	logSecurityEvent(r, "square_location_changed")
	h.writeStatus(w, r, pool)
}

// Disconnect POST /api/tenant/integrations/square/disconnect
func (h *SquareOps) Disconnect(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	if err := h.svc.Disconnect(r.Context(), pool); err != nil {
		squareFail(w, r, err, "Failed to disconnect Square.")
		return
	}
	logSecurityEvent(r, "square_disconnected")
	h.writeStatus(w, r, pool)
}
