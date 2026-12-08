package controllers

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/middleware"
	"stonesuite-backend/stripe"
	"stonesuite-backend/tenancy"
)

// maxStripeBodyBytes bounds the settings form: two short secrets.
const maxStripeBodyBytes = 4 << 10

// StripeOps handles the tenant's Stripe connection. The keys are the tenant's own,
// entered here and stored encrypted; none comes from the server's environment.
//
// Routes (all under /api/tenant/integrations/stripe):
//
//	GET  ""          — status, never the secrets (integration:read)
//	POST ""          — save a key and/or signing secret (integration:configure)
//	POST /check      — test the stored key (integration:configure)
//	POST /disconnect — retire links and forget the keys (integration:configure)
type StripeOps struct {
	svc *stripe.Service
}

// NewStripeOps constructs the handler group.
func NewStripeOps(svc *stripe.Service) *StripeOps {
	return &StripeOps{svc: svc}
}

// stripeFail maps a service error to an HTTP response.
func stripeFail(w http.ResponseWriter, r *http.Request, err error, serverMsg string) {
	var apiErr *stripe.APIError
	switch {
	case errors.Is(err, stripe.ErrCipherUnavailable):
		fail(w, http.StatusServiceUnavailable, "Stripe cannot be connected: secret encryption is not configured.")
	case errors.Is(err, stripe.ErrBadKey):
		fail(w, http.StatusBadRequest, "Enter a Stripe secret or restricted key (it starts with sk_ or rk_).")
	case errors.Is(err, stripe.ErrBadWebhookSecret):
		fail(w, http.StatusBadRequest, "The webhook signing secret starts with whsec_.")
	case errors.Is(err, stripe.ErrNotConnected):
		fail(w, http.StatusNotFound, "Stripe is not connected.")
	case errors.Is(err, stripe.ErrInvoiceNotFound):
		fail(w, http.StatusNotFound, "Invoice not found.")
	case errors.Is(err, stripe.ErrAuth):
		// 422, not 401: a 401 would sign the user out of StoneSuite.
		fail(w, http.StatusUnprocessableEntity, "Stripe refused this key. Check it and try again.")
	case errors.As(err, &apiErr):
		slog.Warn("stripe rejected a request", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusUnprocessableEntity, "Stripe said: "+apiErr.Message)
	default:
		slog.Error("stripe request failed", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusInternalServerError, serverMsg)
	}
}

// writeStatus answers with the tenant's current connection status.
func (h *StripeOps) writeStatus(w http.ResponseWriter, r *http.Request, pool *pgxpool.Pool) {
	tenant, err := tenancy.TenantFromContext(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant not resolved.")
		return
	}
	st, err := h.svc.Status(r.Context(), pool, tenant.ID)
	if err != nil {
		stripeFail(w, r, err, "Failed to load Stripe status.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": st})
}

// GetStatus GET /api/tenant/integrations/stripe
func (h *StripeOps) GetStatus(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionRead)
	if !ok {
		return
	}
	h.writeStatus(w, r, pool)
}

type stripeConnectRequest struct {
	SecretKey     string `json:"secretKey"`
	WebhookSecret string `json:"webhookSecret"`
}

// Connect POST /api/tenant/integrations/stripe
func (h *StripeOps) Connect(w http.ResponseWriter, r *http.Request) {
	pool, userID, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	tenant, err := tenancy.TenantFromContext(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant not resolved.")
		return
	}
	var req stripeConnectRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxStripeBodyBytes)).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "Invalid request body.")
		return
	}
	err = h.svc.Connect(r.Context(), pool, tenant.ID, userID,
		stripe.ConnectInput{SecretKey: req.SecretKey, WebhookSecret: req.WebhookSecret})
	if err != nil {
		stripeFail(w, r, err, "Failed to connect Stripe.")
		return
	}
	logSecurityEvent(r, "stripe_keys_saved")
	h.writeStatus(w, r, pool)
}

// Check POST /api/tenant/integrations/stripe/check
func (h *StripeOps) Check(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	if err := h.svc.Check(r.Context(), pool); err != nil {
		stripeFail(w, r, err, "Failed to check the Stripe connection.")
		return
	}
	h.writeStatus(w, r, pool)
}

// Disconnect POST /api/tenant/integrations/stripe/disconnect
func (h *StripeOps) Disconnect(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	if err := h.svc.Disconnect(r.Context(), pool); err != nil {
		stripeFail(w, r, err, "Failed to disconnect Stripe.")
		return
	}
	logSecurityEvent(r, "stripe_disconnected")
	h.writeStatus(w, r, pool)
}
