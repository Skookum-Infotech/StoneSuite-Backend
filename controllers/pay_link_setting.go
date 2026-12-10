package controllers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/middleware"
	"stonesuite-backend/payonline"
	"stonesuite-backend/square"
	"stonesuite-backend/stripe"
	"stonesuite-backend/tenancy"
)

// PayLinkSettingOps serves the tenant's choice of which providers invoices get
// pay-online links from (Configuration -> Integrations, Sync options).
//
// Routes:
//
//	GET /api/tenant/integrations/payment-links — the choice and what is connected (integration:read)
//	PUT /api/tenant/integrations/payment-links — body {"choice"} (integration:configure)
type PayLinkSettingOps struct {
	stripe *stripe.Service
	square *square.Service
	// changed brings the tenant's links in line with a new choice, in the background.
	changed func(*pgxpool.Pool)
}

// NewPayLinkSettingOps constructs the handler group.
func NewPayLinkSettingOps(st *stripe.Service, sq *square.Service, changed func(*pgxpool.Pool)) *PayLinkSettingOps {
	return &PayLinkSettingOps{stripe: st, square: sq, changed: changed}
}

type payLinkSettingResponse struct {
	payonline.Setting
	// Connected lists the providers ready to take payments, whatever the choice is.
	Connected []string `json:"connected"`
}

func (h *PayLinkSettingOps) connected(ctx context.Context, pool *pgxpool.Pool, tenantID string) ([]string, error) {
	out := []string{}
	st, err := h.stripe.Status(ctx, pool, tenantID)
	if err != nil {
		return nil, err
	}
	if st.Ready {
		out = append(out, payonline.ProviderStripe)
	}
	sq, err := h.square.Status(ctx, pool, tenantID)
	if err != nil {
		return nil, err
	}
	if sq.Ready {
		out = append(out, payonline.ProviderSquare)
	}
	return out, nil
}

// write answers with the stored choice and the connected providers.
func (h *PayLinkSettingOps) write(w http.ResponseWriter, r *http.Request, pool *pgxpool.Pool) {
	tenant, err := tenancy.TenantFromContext(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant not resolved.")
		return
	}
	setting, err := payonline.LoadSetting(r.Context(), pool)
	var connected []string
	if err == nil {
		connected, err = h.connected(r.Context(), pool, tenant.ID)
	}
	if err != nil {
		slog.Error("pay link setting load failed", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusInternalServerError, "Failed to load the payment link setting.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"setting": payLinkSettingResponse{Setting: setting, Connected: connected},
	})
}

// Get GET /api/tenant/integrations/payment-links.
func (h *PayLinkSettingOps) Get(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionRead)
	if !ok {
		return
	}
	h.write(w, r, pool)
}

type payLinkSettingRequest struct {
	Choice string `json:"choice"`
}

// Set PUT /api/tenant/integrations/payment-links body {"choice":"both|stripe|square|none"}.
// Links from a provider no longer chosen stop being offered at once and are then taken
// down at the provider.
func (h *PayLinkSettingOps) Set(w http.ResponseWriter, r *http.Request) {
	pool, userID, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	var req payLinkSettingRequest
	if _, ok := readJSONBody(w, r, &req); !ok {
		return
	}
	err := payonline.SaveSetting(r.Context(), pool, req.Choice, userID)
	switch {
	case errors.Is(err, payonline.ErrUnknownChoice):
		fail(w, http.StatusBadRequest, "choice must be both, stripe, square or none.")
		return
	case err != nil:
		slog.Error("pay link setting save failed", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusInternalServerError, "Failed to save the payment link setting.")
		return
	}
	h.changed(pool)
	h.write(w, r, pool)
}
