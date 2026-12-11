package controllers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/connhealth"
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
//	POST /sync       — pull contact edits, then push changed leads/prospects/customers (integration:configure)
//	POST /sync/record — push one record now (integration:configure)
//	GET  /log        — recent sync activity (integration:read)
//	PUT  /auto-sync  — switch automatic syncing on or off (integration:configure)
type HubSpotOps struct {
	svc *hubspot.Service
	// hubs indexes HubSpot account -> tenant for the webhook; nil when there is none.
	hubs hubspotHubIndex
}

// hubspotHubIndex is the part of the tenant registry that records which tenant owns
// which HubSpot account. tenancy.ControlPlane implements it.
type hubspotHubIndex interface {
	LinkHubSpotHub(ctx context.Context, hubID int64, tenantID string) error
	UnlinkHubSpotHubsFor(ctx context.Context, tenantID string) error
}

// NewHubSpotOps constructs the handler group.
func NewHubSpotOps(svc *hubspot.Service) *HubSpotOps {
	return &HubSpotOps{svc: svc}
}

// WithHubIndex keeps the webhook's account -> tenant index in step with connects and
// disconnects, and returns h.
func (h *HubSpotOps) WithHubIndex(hubs hubspotHubIndex) *HubSpotOps {
	h.hubs = hubs
	return h
}

// indexHub records which tenant owns the connected account, or forgets it when hubID
// is 0. A failure never fails the request it rides on: without the index edits still
// arrive with the next sync, and Check connection writes it again.
func (h *HubSpotOps) indexHub(r *http.Request, hubID int64) {
	if h.hubs == nil {
		return
	}
	tenant, err := tenancy.TenantFromContext(r.Context())
	if err != nil {
		return
	}
	if hubID != 0 {
		err = h.hubs.LinkHubSpotHub(r.Context(), hubID, tenant.ID)
	} else {
		err = h.hubs.UnlinkHubSpotHubsFor(r.Context(), tenant.ID)
	}
	if err != nil {
		slog.Warn("hubspot: account index not updated",
			"request_id", middleware.RequestIDFromContext(r.Context()), "tenant", tenant.ID, "err", err)
	}
}

// authHubSpot resolves JWT + tenant pool + the integration:<action> grant. It
// returns the tenant user id (users.id), which the OAuth state is bound to.
func (h *HubSpotOps) authHubSpot(w http.ResponseWriter, r *http.Request, action authz.Action) (*pgxpool.Pool, string, bool) {
	return authIntegration(w, r, action)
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
	case errors.Is(err, connhealth.ErrAppRefused):
		fail(w, http.StatusServiceUnavailable, "HubSpot is not accepting StoneSuite right now. Our team has been alerted and syncing resumes once it is fixed; there is nothing to reconnect.")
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
	// Opening the page is when a disconnect made on the provider's side is noticed.
	h.svc.Verify(r.Context(), pool)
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
	h.indexHub(r, st.HubID)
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
	if st, err := h.svc.Status(r.Context(), pool); err == nil && st.Connected {
		h.indexHub(r, st.HubID)
	}
	h.svc.MarkWorking(r.Context(), pool)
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
	h.indexHub(r, 0)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "revoked": revoked})
}
