package controllers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/connhealth"
	"stonesuite-backend/middleware"
	"stonesuite-backend/quickbooks"
	"stonesuite-backend/tenancy"
)

// QuickBooksOps handles the QuickBooks Online connection endpoints.
//
// The connection is tenant-global settings (one QBO company per tenant), so
// like CompanyProfileOps there is no per-record IDOR scope check beyond the
// integration:<action> permission.
//
// Routes (all under /api/tenant/integrations/quickbooks):
//
//	GET  ""          — connection status (integration:read)
//	POST /connect    — start OAuth, returns the Intuit consent URL (integration:configure)
//	POST /callback   — finish OAuth with code/state/realmId (integration:configure)
//	POST /check      — live CompanyInfo call proving the tokens work (integration:configure)
//	GET  /sync-log   — recent sync activity (integration:read)
//	POST /sync-log/clear — hide logged failures from Needs attention (integration:configure)
//	POST /sync/customers — two-way customer sync, newest edit wins (integration:configure)
//	POST /disconnect — revoke and delete the connection (integration:configure)
type QuickBooksOps struct {
	svc *quickbooks.Service
	// realms indexes realm -> tenant for the webhook, which otherwise has no way
	// to tell whose company Intuit is reporting on. nil leaves the index unwritten,
	// and the webhook's own rebuild covers it instead.
	realms qboRealmIndex
}

// qboRealmIndex is the part of the tenant registry that records which tenant owns
// which QuickBooks company. tenancy.ControlPlane implements it.
type qboRealmIndex interface {
	LinkQBORealm(ctx context.Context, realmID, tenantID, environment string) error
	UnlinkQBORealmsFor(ctx context.Context, tenantID string) error
}

// NewQuickBooksOps constructs the handler group.
func NewQuickBooksOps(svc *quickbooks.Service) *QuickBooksOps {
	return &QuickBooksOps{svc: svc}
}

// WithRealmIndex keeps the webhook's realm -> tenant index in step with connects
// and disconnects, and returns h.
func (h *QuickBooksOps) WithRealmIndex(realms qboRealmIndex) *QuickBooksOps {
	h.realms = realms
	return h
}

// indexRealm records (or forgets) which tenant owns the connected company. An index
// write never fails the request it rides on: the connection itself is already
// stored, and the webhook rebuilds the index when it meets a realm it does not know.
func (h *QuickBooksOps) indexRealm(r *http.Request, realmID, environment string, connected bool) {
	if h.realms == nil {
		return
	}
	tenant, err := tenancy.TenantFromContext(r.Context())
	if err != nil {
		return
	}
	if connected {
		err = h.realms.LinkQBORealm(r.Context(), realmID, tenant.ID, environment)
	} else {
		err = h.realms.UnlinkQBORealmsFor(r.Context(), tenant.ID)
	}
	if err != nil {
		slog.Warn("quickbooks: realm index not updated",
			"request_id", middleware.RequestIDFromContext(r.Context()), "tenant", tenant.ID, "err", err)
	}
}

// authQBO resolves JWT + tenant pool + the integration:<action> grant. It
// returns the tenant user id (users.id), which the OAuth state is bound to.
func (h *QuickBooksOps) authQBO(w http.ResponseWriter, r *http.Request, action authz.Action) (*pgxpool.Pool, string, bool) {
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
			slog.Warn("quickbooks: no tenant user for identity",
				"request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
			fail(w, http.StatusUnauthorized, "Authentication required.")
			return nil, "", false
		}
	}
	return pool, userID, true
}

// qboFail maps a service error to an HTTP response.
func qboFail(w http.ResponseWriter, r *http.Request, err error, serverMsg string) {
	switch {
	case errors.Is(err, quickbooks.ErrNotConfigured):
		fail(w, http.StatusServiceUnavailable, "QuickBooks is not configured on this server.")
	case errors.Is(err, quickbooks.ErrCipherUnavailable):
		fail(w, http.StatusServiceUnavailable, "QuickBooks cannot be connected: secret encryption is not configured.")
	case errors.Is(err, quickbooks.ErrInvalidState):
		logSecurityEvent(r, "qbo_invalid_state")
		fail(w, http.StatusBadRequest, "This QuickBooks authorization has expired or was already used. Start the connection again.")
	case errors.Is(err, quickbooks.ErrNotConnected):
		fail(w, http.StatusNotFound, "QuickBooks is not connected.")
	case errors.Is(err, quickbooks.ErrSyncInProgress):
		fail(w, http.StatusConflict, "A QuickBooks sync is already running. Try again in a minute.")
	case errors.Is(err, connhealth.ErrAppRefused):
		fail(w, http.StatusServiceUnavailable, "QuickBooks is not accepting StoneSuite right now. Our team has been alerted and syncing resumes once it is fixed; there is nothing to reconnect.")
	case errors.Is(err, quickbooks.ErrReauthRequired):
		fail(w, http.StatusConflict, "The QuickBooks connection has expired. Disconnect and connect again.")
	default:
		slog.Error("quickbooks request failed",
			"request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
		fail(w, http.StatusInternalServerError, serverMsg)
	}
}

// GetStatus GET /api/tenant/integrations/quickbooks
func (h *QuickBooksOps) GetStatus(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authQBO(w, r, authz.ActionRead)
	if !ok {
		return
	}
	// Opening the page is when a disconnect made on the provider's side is noticed.
	h.svc.Verify(r.Context(), pool)
	st, err := h.svc.Status(r.Context(), pool)
	if err != nil {
		qboFail(w, r, err, "Failed to load QuickBooks status.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": st})
}

// Connect POST /api/tenant/integrations/quickbooks/connect
func (h *QuickBooksOps) Connect(w http.ResponseWriter, r *http.Request) {
	pool, userID, ok := h.authQBO(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	authURL, err := h.svc.Start(r.Context(), pool, userID)
	if err != nil {
		qboFail(w, r, err, "Failed to start the QuickBooks connection.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "authUrl": authURL})
}

type qboCallbackRequest struct {
	Code    string `json:"code"`
	State   string `json:"state"`
	RealmID string `json:"realmId"`
}

// Callback POST /api/tenant/integrations/quickbooks/callback
func (h *QuickBooksOps) Callback(w http.ResponseWriter, r *http.Request) {
	pool, userID, ok := h.authQBO(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	var req qboCallbackRequest
	if _, ok := readJSONBody(w, r, &req); !ok {
		return
	}
	req.Code, req.State, req.RealmID = strings.TrimSpace(req.Code), strings.TrimSpace(req.State), strings.TrimSpace(req.RealmID)
	if req.Code == "" || req.State == "" || req.RealmID == "" {
		fail(w, http.StatusBadRequest, "code, state and realmId are required.")
		return
	}
	st, err := h.svc.Complete(r.Context(), pool, userID, req.Code, req.State, req.RealmID)
	if err != nil {
		qboFail(w, r, err, "Failed to complete the QuickBooks connection.")
		return
	}
	h.indexRealm(r, st.RealmID, st.Environment, true)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": st})
}

// Check POST /api/tenant/integrations/quickbooks/check — a live CompanyInfo
// call through the stored tokens; the outcome is also written to the sync log.
func (h *QuickBooksOps) Check(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authQBO(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	info, err := h.svc.Check(r.Context(), pool)
	if err != nil {
		var apiErr *quickbooks.APIError
		switch {
		case errors.Is(err, connhealth.ErrAppRefused):
			fail(w, http.StatusServiceUnavailable, "QuickBooks is not accepting StoneSuite right now. Our team has been alerted and syncing resumes once it is fixed; there is nothing to reconnect.")
		case errors.Is(err, quickbooks.ErrReauthRequired):
			fail(w, http.StatusConflict, "The QuickBooks connection has expired. Disconnect and connect again.")
		case errors.As(err, &apiErr):
			slog.Warn("quickbooks check rejected", "request_id", middleware.RequestIDFromContext(r.Context()), "err", err)
			fail(w, http.StatusBadGateway, "QuickBooks rejected the request. See recent activity for details.")
		default:
			qboFail(w, r, err, "Failed to check the QuickBooks connection.")
		}
		return
	}
	h.svc.MarkWorking(r.Context(), pool)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "companyName": info.CompanyName, "country": info.Country})
}

// SyncLog GET /api/tenant/integrations/quickbooks/sync-log?limit=
func (h *QuickBooksOps) SyncLog(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authQBO(w, r, authz.ActionRead)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	entries, err := quickbooks.RecentLog(r.Context(), pool, limit)
	if err != nil {
		qboFail(w, r, err, "Failed to load QuickBooks activity.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "entries": entries})
}

// ClearAttention POST /api/tenant/integrations/quickbooks/sync-log/clear — hides the
// failures logged so far from Needs attention (integration:configure). Nothing is
// deleted; a problem that happens again is a new row and shows up again.
func (h *QuickBooksOps) ClearAttention(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authQBO(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	if err := quickbooks.ClearAttention(r.Context(), pool); err != nil {
		qboFail(w, r, err, "Failed to clear QuickBooks problems.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// Disconnect POST /api/tenant/integrations/quickbooks/disconnect
func (h *QuickBooksOps) Disconnect(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := h.authQBO(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	revoked, err := h.svc.Disconnect(r.Context(), pool)
	if err != nil {
		qboFail(w, r, err, "Failed to disconnect QuickBooks.")
		return
	}
	h.indexRealm(r, "", "", false)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "revoked": revoked})
}
