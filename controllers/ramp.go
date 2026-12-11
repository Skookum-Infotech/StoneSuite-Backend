package controllers

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"stonesuite-backend/authz"
	"stonesuite-backend/connhealth"
	"stonesuite-backend/middleware"
	"stonesuite-backend/ramp"
)

// RampOps handles the Ramp connection endpoints.
//
// The connection is tenant-global settings (one Ramp business per tenant), so like
// SalesforceOps there is no per-record IDOR scope check beyond the
// integration:<action> permission.
//
// Routes (all under /api/tenant/integrations/ramp):
//
//	GET  ""          — connection status (integration:read)
//	POST /connect    — start OAuth, returns the Ramp consent URL (integration:configure)
//	POST /callback   — finish OAuth with code/state (integration:configure)
//	POST /check      — live read proving the tokens work (integration:configure)
//	POST /disconnect — revoke and delete the connection (integration:configure)
//	POST /webhook    — (re)make Ramp's webhook subscription (integration:configure)
type RampOps struct {
	svc *ramp.Service
}

// NewRampOps constructs the handler group.
func NewRampOps(svc *ramp.Service) *RampOps {
	return &RampOps{svc: svc}
}

// rampFail maps a service error to an HTTP response.
func rampFail(w http.ResponseWriter, r *http.Request, err error, serverMsg string) {
	var apiErr *ramp.APIError
	switch {
	case errors.Is(err, ramp.ErrNotConfigured):
		fail(w, http.StatusServiceUnavailable, "Ramp is not configured on this server.")
	case errors.Is(err, ramp.ErrCipherUnavailable):
		fail(w, http.StatusServiceUnavailable, "Ramp cannot be connected: secret encryption is not configured.")
	case errors.Is(err, ramp.ErrInvalidState):
		logSecurityEvent(r, "ramp_invalid_state")
		fail(w, http.StatusBadRequest, "This Ramp authorization has expired or was already used. Start the connection again.")
	case errors.Is(err, ramp.ErrNotConnected):
		fail(w, http.StatusNotFound, "Ramp is not connected.")
	case errors.Is(err, connhealth.ErrAppRefused):
		fail(w, http.StatusServiceUnavailable, "Ramp is not accepting StoneSuite right now. Our team has been alerted and syncing resumes once it is fixed; there is nothing to reconnect.")
	case errors.Is(err, ramp.ErrReauthRequired):
		fail(w, http.StatusConflict, "The Ramp connection has expired. Disconnect and connect again.")
	case errors.Is(err, ramp.ErrSyncInProgress):
		fail(w, http.StatusConflict, "A Ramp sync is already running. Try again in a moment.")
	case errors.Is(err, ramp.ErrRecordNotFound):
		fail(w, http.StatusNotFound, "That record was not found.")
	case errors.Is(err, ramp.ErrNothingToSync):
		fail(w, http.StatusUnprocessableEntity, "Only an approved, unpaid vendor bill can be sent to Ramp.")
	case errors.Is(err, ramp.ErrNoVendorEmail):
		fail(w, http.StatusUnprocessableEntity, "Ramp needs an email for this vendor. Add one to the vendor and try again.")
	case errors.Is(err, ramp.ErrUsersNotAllowed):
		fail(w, http.StatusConflict, "StoneSuite may not read Ramp's users yet. Add users:read to your Ramp app, then disconnect and connect again.")
	case errors.Is(err, ramp.ErrUnknownOwner):
		fail(w, http.StatusUnprocessableEntity, "That person is not an active user in Ramp.")
	case errors.As(err, &apiErr):
		slog.Warn("ramp rejected a request", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusBadGateway, "Ramp rejected the request. See recent activity on the Ramp page for details.")
	default:
		slog.Error("ramp request failed", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusInternalServerError, serverMsg)
	}
}

// GetStatus GET /api/tenant/integrations/ramp
func (h *RampOps) GetStatus(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionRead)
	if !ok {
		return
	}
	// Opening the page is when a disconnect made on the provider's side is noticed.
	h.svc.Verify(r.Context(), pool)
	st, err := h.svc.Status(r.Context(), pool)
	if err != nil {
		rampFail(w, r, err, "Failed to load Ramp status.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": st})
}

// Connect POST /api/tenant/integrations/ramp/connect
func (h *RampOps) Connect(w http.ResponseWriter, r *http.Request) {
	pool, userID, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	authURL, err := h.svc.Start(r.Context(), pool, userID)
	if err != nil {
		rampFail(w, r, err, "Failed to start the Ramp connection.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "authUrl": authURL})
}

type rampCallbackRequest struct {
	Code  string `json:"code"`
	State string `json:"state"`
}

// Callback POST /api/tenant/integrations/ramp/callback
func (h *RampOps) Callback(w http.ResponseWriter, r *http.Request) {
	pool, userID, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	var req rampCallbackRequest
	if _, ok := readJSONBody(w, r, &req); !ok {
		return
	}
	req.Code, req.State = strings.TrimSpace(req.Code), strings.TrimSpace(req.State)
	if req.Code == "" || req.State == "" {
		fail(w, http.StatusBadRequest, "code and state are required.")
		return
	}
	if _, err := h.svc.Complete(r.Context(), pool, userID, req.Code, req.State); err != nil {
		rampFail(w, r, err, "Failed to complete the Ramp connection.")
		return
	}
	h.setUpWebhookQuietly(r, pool)
	st, err := h.svc.Status(r.Context(), pool)
	if err != nil {
		rampFail(w, r, err, "Failed to load Ramp status.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": st})
}

// Check POST /api/tenant/integrations/ramp/check — a live read through the stored tokens.
func (h *RampOps) Check(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	if err := h.svc.Check(r.Context(), pool); err != nil {
		rampFail(w, r, err, "Failed to check the Ramp connection.")
		return
	}
	h.svc.MarkWorking(r.Context(), pool)
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// VendorOwners GET /api/tenant/integrations/ramp/vendor-owners — the Ramp users who can
// own the vendors StoneSuite adds (integration:configure).
func (h *RampOps) VendorOwners(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	people, err := h.svc.VendorOwners(r.Context(), pool)
	if err != nil {
		rampFail(w, r, err, "Failed to load Ramp's users.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "owners": people})
}

type rampVendorOwnerRequest struct {
	UserID *string `json:"userId"` // "" chooses nobody
}

// SetVendorOwner PUT /api/tenant/integrations/ramp/vendor-owner — chooses that user
// (integration:configure). Answers with the refreshed status.
func (h *RampOps) SetVendorOwner(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	var req rampVendorOwnerRequest
	if _, ok := readJSONBody(w, r, &req); !ok {
		return
	}
	if req.UserID == nil {
		fail(w, http.StatusBadRequest, "userId is required.")
		return
	}
	if err := h.svc.SetVendorOwner(r.Context(), pool, strings.TrimSpace(*req.UserID)); err != nil {
		rampFail(w, r, err, "Failed to set the vendor owner.")
		return
	}
	st, err := h.svc.Status(r.Context(), pool)
	if err != nil {
		rampFail(w, r, err, "Failed to load Ramp status.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": st})
}

// Disconnect POST /api/tenant/integrations/ramp/disconnect
func (h *RampOps) Disconnect(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	revoked, err := h.svc.Disconnect(r.Context(), pool)
	if err != nil {
		rampFail(w, r, err, "Failed to disconnect Ramp.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "revoked": revoked})
}
