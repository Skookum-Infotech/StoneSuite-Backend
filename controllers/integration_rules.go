package controllers

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/middleware"
	"stonesuite-backend/syncrule"
	"stonesuite-backend/tenancy"
)

// IntegrationRuleOps serves the cross-integration sync rules (Configuration ->
// Integrations, Sync rules): which connected integration may change a kind of
// StoneSuite record.
//
// Routes:
//
//	GET /api/tenant/integrations/sync-rules — every rule, resolved (integration:read)
//	PUT /api/tenant/integrations/sync-rules — body {"entity","source"} (integration:configure)
type IntegrationRuleOps struct{}

// NewIntegrationRuleOps constructs the handler group.
func NewIntegrationRuleOps() *IntegrationRuleOps { return &IntegrationRuleOps{} }

// authIntegration resolves JWT + tenant pool + the integration:<action> grant.
// For configure it also returns the tenant user id (users.id).
func authIntegration(w http.ResponseWriter, r *http.Request, action authz.Action) (*pgxpool.Pool, string, bool) {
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
			slog.Warn("integrations: no tenant user for identity",
				"request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
			fail(w, http.StatusUnauthorized, "Authentication required.")
			return nil, "", false
		}
	}
	return pool, userID, true
}

// List GET /api/tenant/integrations/sync-rules.
func (h *IntegrationRuleOps) List(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionRead)
	if !ok {
		return
	}
	rules, err := syncrule.List(r.Context(), pool)
	if err != nil {
		slog.Error("sync rules load failed", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusInternalServerError, "Failed to load sync rules.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "rules": rules})
}

type syncRuleRequest struct {
	Entity string `json:"entity"`
	Source string `json:"source"`
}

// Set PUT /api/tenant/integrations/sync-rules body {"entity":"customer|lead","source":"auto|quickbooks|hubspot|salesforce|none"}
// (leads take auto, hubspot, salesforce or none).
// Answers with every rule, resolved.
func (h *IntegrationRuleOps) Set(w http.ResponseWriter, r *http.Request) {
	pool, userID, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	var req syncRuleRequest
	if _, ok := readJSONBody(w, r, &req); !ok {
		return
	}
	err := syncrule.Set(r.Context(), pool, req.Entity, req.Source, userID)
	switch {
	case errors.Is(err, syncrule.ErrUnknownEntity):
		fail(w, http.StatusBadRequest, "entity must be customer or lead.")
		return
	case errors.Is(err, syncrule.ErrUnknownSource):
		fail(w, http.StatusBadRequest, "source must be auto, none, or an integration that has this kind of record.")
		return
	case err != nil:
		slog.Error("sync rule save failed", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusInternalServerError, "Failed to save the sync rule.")
		return
	}
	rules, err := syncrule.List(r.Context(), pool)
	if err != nil {
		slog.Error("sync rules load failed", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusInternalServerError, "Failed to load sync rules.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "rules": rules})
}
