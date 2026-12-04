package controllers

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"

	"stonesuite-backend/authz"
	"stonesuite-backend/config"
	"stonesuite-backend/jobqueue"
	"stonesuite-backend/middleware"
	"stonesuite-backend/models"
	"stonesuite-backend/provisioning"
	"stonesuite-backend/services"
	"stonesuite-backend/storage"
	"stonesuite-backend/tenancy"
	"stonesuite-backend/userstore"
)

// inviteGraceDefault is how long a soft-deleted tenant survives before hard delete.
const tenantDeleteGraceDays = 30

// TenantOps groups the multi-tenant platform/onboarding/auth handlers. Deps are
// injected (no global state) so this is testable and wired once in main.
type TenantOps struct {
	CP          *tenancy.ControlPlane
	Prov        *provisioning.Provisioner
	Router      *tenancy.Router // resolves tenant DB pools (used to reach the owner workspace)
	Jobs        *jobqueue.Queue // durable async job queue (provisioning, etc.)
	CF          storage.CFClientIface
	R2          *storage.Client
	CORSOrigins []string
	// Sessions is the single-session guard whose cache sign-ins and logouts
	// invalidate; nil is allowed (the cache then just expires on its own).
	Sessions *tenancy.SessionGuard
	// Emails sends the forgot-password email after the response.
	Emails BackgroundEmails
}

// WithSessionGuard wires the single-session guard. Returns h for chaining.
func (h *TenantOps) WithSessionGuard(g *tenancy.SessionGuard) *TenantOps {
	h.Sessions = g
	return h
}

// NewTenantOps constructs the handler group.
func NewTenantOps(cp *tenancy.ControlPlane, prov *provisioning.Provisioner, router *tenancy.Router, jobs *jobqueue.Queue) *TenantOps {
	return &TenantOps{CP: cp, Prov: prov, Router: router, Jobs: jobs}
}

// WithCFClient wires the Cloudflare management client so admin endpoints can
// perform bucket operations (e.g. re-apply CORS after a failed provisioning).
func (h *TenantOps) WithCFClient(cf storage.CFClientIface, origins []string) *TenantOps {
	h.CF = cf
	h.CORSOrigins = origins
	return h
}

// ---- helpers ---------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, models.APIResponse{Success: false, Message: msg})
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// setAuthCookies writes the auth_token cookie (and, when refreshRaw is
// non-empty, the refresh_token cookie). SameSite/Secure come from config so
// the same binary behaves safely differently across deployments: "lax" for
// same-origin-proxied deployments, "none" for deployments where the frontend
// calls this backend cross-origin directly. When "none", it also issues a
// JS-readable csrf_token cookie — the double-submit CSRF check in
// middleware.RequireAuth activates automatically alongside it.
func setAuthCookies(w http.ResponseWriter, token string, d time.Duration, refreshRaw string, refreshExpiry time.Time) error {
	return setAuthCookiesAt(w, token, d, refreshRaw, refreshExpiry, staffRefreshCookiePath)
}

// Cookie paths the refresh token is scoped to. A cookie is only sent to paths
// under its Path, so the portal — which refreshes at /api/portal/auth/refresh —
// needs its own; scoping it to "/" instead would send the refresh token on every
// request, which is exactly what the narrow path avoids.
const (
	staffRefreshCookiePath  = "/api/auth"
	portalRefreshCookiePath = "/api/portal/auth"
)

// setAuthCookiesAt is setAuthCookies with the refresh cookie's Path chosen by
// the caller.
func setAuthCookiesAt(w http.ResponseWriter, token string, d time.Duration, refreshRaw string, refreshExpiry time.Time, refreshPath string) error {
	sameSite := http.SameSiteLaxMode
	if config.AppConfig.CookieSameSite == "none" {
		sameSite = http.SameSiteNoneMode
	}
	secure := config.AppConfig.IsProduction()

	http.SetCookie(w, &http.Cookie{
		Name:     "auth_token",
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: sameSite,
		MaxAge:   int(d.Seconds()),
	})

	if refreshRaw != "" {
		http.SetCookie(w, &http.Cookie{
			Name:     "refresh_token",
			Value:    refreshRaw,
			Path:     refreshPath,
			HttpOnly: true,
			Secure:   secure,
			SameSite: sameSite,
			MaxAge:   int(time.Until(refreshExpiry).Seconds()),
		})
	}

	if config.AppConfig.CookieSameSite == "none" {
		csrfToken, err := randomToken()
		if err != nil {
			return fmt.Errorf("generate csrf token: %w", err)
		}
		// Outlive the access token: the session stays alive across access-token
		// expiry via the refresh cookie, and a csrf_token that vanished at the
		// 1h access-token mark would make every state-changing request fail
		// (the double-submit half of csrfValid) until the next full re-login.
		// It's a non-secret nonce, regenerated on every login/refresh anyway.
		csrfMaxAge := int(d.Seconds())
		if !refreshExpiry.IsZero() {
			if secs := int(time.Until(refreshExpiry).Seconds()); secs > csrfMaxAge {
				csrfMaxAge = secs
			}
		}
		http.SetCookie(w, &http.Cookie{
			Name:     "csrf_token",
			Value:    csrfToken,
			Path:     "/",
			HttpOnly: false, // must be JS-readable so the frontend can echo it back
			Secure:   secure,
			SameSite: sameSite,
			MaxAge:   csrfMaxAge,
		})
	}

	return nil
}

// inviteExpiry returns the expiry instant for an invite. Defaults to the
// configured INVITE_EXPIRY_HOURS (24h) when hours <= 0.
func inviteExpiry(hours int) time.Time {
	if hours <= 0 {
		hours = config.AppConfig.InviteExpiryHours
	}
	if hours <= 0 {
		hours = 24
	}
	return time.Now().Add(time.Duration(hours) * time.Hour)
}

func frontendBase() string { return strings.TrimRight(config.AppConfig.FrontendURL, "/") }

// isUniqueViolation reports whether err is a PostgreSQL unique-constraint violation (code 23505).
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// applyLink is the public URL where an invited customer fills the onboarding form.
func applyLink(token string) string { return frontendBase() + "/onboarding/apply?token=" + token }

// setupLink is the public URL where an onboarded customer sets their password.
func setupLink(token string) string {
	return frontendBase() + "/onboarding/set-password?token=" + token
}

// resetLink is the public URL where any user resets a forgotten password.
func resetLink(token string) string { return frontendBase() + "/auth/reset-password?token=" + token }

// tenantClaims is what a staff access token carries.
type tenantClaims struct {
	identityID, email, tenantID string
	activeRoleID                string
	accessibleResources         []string
	// sessionID becomes the sid claim (see auth_sessions); "" omits it.
	sessionID string
}

// generateTenantJWT signs an access token for identityID. activeRoleID is
// optional: when set (see SwitchRole), the token carries an active_role_id
// claim that narrows authz checks to that one role; empty means all of the
// caller's assigned roles apply, as before this claim existed.
// accessibleResources is optional too: when non-empty, it carries the
// accessible_resources claim stonesuite-notify's bell/feed filters by (see
// resolveAccessibleResources) — nil/empty means unrestricted, unchanged from
// before this claim existed.
func generateTenantJWT(c tenantClaims, d time.Duration) (string, error) {
	claims := jwt.MapClaims{
		"id":        c.identityID,
		"email":     c.email,
		"tenant_id": c.tenantID,
		"exp":       time.Now().Add(d).Unix(),
		"iat":       time.Now().Unix(),
	}
	if c.activeRoleID != "" {
		claims["active_role_id"] = c.activeRoleID
	}
	if len(c.accessibleResources) > 0 {
		claims["accessible_resources"] = c.accessibleResources
	}
	if c.sessionID != "" {
		claims[middleware.SessionIDClaim] = c.sessionID
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString([]byte(config.AppConfig.JWTSecret))
}

// resolveAccessibleResources best-effort-computes the accessible_resources
// JWT claim from identityID's RBAC read grants. Returns nil (the claim is
// then omitted — unrestricted) on any lookup failure or when pool is nil
// (tenant DB not resolvable at this mint site) — this is enrichment, never
// allowed to block login/refresh/switch-role, matching every other
// best-effort helper in this codebase (e.g. approvalchain's subjectLine).
func resolveAccessibleResources(ctx context.Context, pool *pgxpool.Pool, identityID, activeRoleID string) []string {
	if pool == nil {
		return nil
	}
	res, err := authz.AccessibleResources(ctx, pool, identityID, activeRoleID)
	if err != nil {
		slog.WarnContext(ctx, "resolve accessible_resources for JWT failed", "identity", identityID, "error", err)
		return nil
	}
	return res
}

// generatePortalJWT signs an access token for a customer-portal session.
//
// Deliberately a separate function rather than a parameter on generateTenantJWT:
// the five existing staff mint sites stay byte-identical, so this cannot regress
// internal auth. The `kind` claim is what middleware.RequireAuth uses to confine
// the session to /api/portal/ and what middleware.RequirePortal checks for.
//
// tenantID is the ACTIVE workspace, not identities.tenant_id — a portal identity
// may be linked to several tenants (see identity_tenants), and that column is
// only a home hint for such rows. Always mint from the selected workspace.
func generatePortalJWT(identityID, email, tenantID string, d time.Duration) (string, error) {
	claims := jwt.MapClaims{
		"id":        identityID,
		"email":     email,
		"tenant_id": tenantID,
		"kind":      middleware.KindPortal,
		"exp":       time.Now().Add(d).Unix(),
		"iat":       time.Now().Unix(),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString([]byte(config.AppConfig.JWTSecret))
}

// requirePlatformAdmin returns the caller's identity if they are a platform admin.
func (h *TenantOps) requirePlatformAdmin(r *http.Request) (middleware.UserContextPayload, bool) {
	payload, err := middleware.GetUserFromContext(r.Context())
	if err != nil {
		return payload, false
	}
	ok, err := h.CP.IsPlatformAdmin(r.Context(), payload.ID)
	if err != nil || !ok {
		return payload, false
	}
	return payload, true
}

// ---- platform admin: tenants -----------------------------------------------

// createTenantRequest carries the owner-filled onboarding form as a flat map of
// Customer-workflow field keys (snake_case), e.g. company_name, super_admin_email.
// This path skips approval and provisions immediately.
type createTenantRequest struct {
	FormData map[string]any `json:"formData"`
}

// slugify converts a company name into a DNS/db-safe slug: lowercase, runs of
// non-alphanumerics collapsed to single hyphens, trimmed, capped at 63 chars.
func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastHyphen := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastHyphen = false
		} else if !lastHyphen && b.Len() > 0 {
			b.WriteByte('-')
			lastHyphen = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 63 {
		out = strings.Trim(out[:63], "-")
	}
	return out
}

// formStr reads a trimmed string value from a flat form-data map.
func formStr(m map[string]any, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// CreateTenant onboards a customer directly from the owner-filled form: it
// creates the tenant, stores the submission, and provisions immediately
// (no approval step). Platform-admin only.
func (h *TenantOps) CreateTenant(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	admin, ok := h.requirePlatformAdmin(r)
	if !ok {
		fail(w, http.StatusForbidden, "Platform admin privileges required.")
		return
	}

	var req createTenantRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.FormData == nil {
		fail(w, http.StatusBadRequest, "Invalid request body.")
		return
	}

	companyName := formStr(req.FormData, "company_name")
	superAdminEmail := formStr(req.FormData, "super_admin_email")
	slug := slugify(companyName)
	if slug == "" || superAdminEmail == "" {
		fail(w, http.StatusBadRequest, "A company name and a super-admin email are required.")
		return
	}

	// identities.email is unique platform-wide (login identity, not per-tenant).
	// Reject up front so we never create a tenant shell for an email that's
	// already claimed elsewhere — finalizeOnboarding's create-or-reuse fallback
	// cannot safely tell "retry of this same tenant" apart from "belongs to a
	// different tenant" without this check, and used to silently misattach.
	if status, msg := h.emailClaimedElsewhere(r.Context(), superAdminEmail, ""); status != 0 {
		fail(w, status, msg)
		return
	}

	tenant, err := h.CP.CreateTenant(r.Context(), slug, companyName, false)
	if err != nil {
		if isUniqueViolation(err) {
			fail(w, http.StatusConflict, fmt.Sprintf("A tenant named %q already exists. Use a different company name.", companyName))
		} else {
			fail(w, http.StatusInternalServerError, "Failed to create tenant.")
		}
		return
	}
	if md, mErr := json.Marshal(req.FormData); mErr == nil {
		if mdErr := h.CP.SetTenantMetadata(r.Context(), tenant.ID, string(md)); mdErr != nil {
			slog.Error("save tenant metadata failed", "tenant", tenant.ID, "error", mdErr)
		}
	}
	logAuditErr("platform_audit", h.CP.LogPlatformAudit(r.Context(), admin.ID, admin.Email, tenant.ID, "tenant.created", "{}"))

	// Provision now + email the customer their password-setup link.
	setupLink, err := h.finalizeOnboarding(r.Context(), tenant, req.FormData)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant created but onboarding finalize failed: "+err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"success":           true,
		"tenantId":          tenant.ID,
		"slug":              tenant.Slug,
		"passwordSetupLink": setupLink,
	})
}

// InviteCustomer creates a tenant shell + invite and emails the customer a link
// to fill the onboarding form themselves (the approval path). Platform-admin only.
func (h *TenantOps) InviteCustomer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	admin, ok := h.requirePlatformAdmin(r)
	if !ok {
		fail(w, http.StatusForbidden, "Platform admin privileges required.")
		return
	}

	var req struct {
		CompanyName    string `json:"companyName"`
		RecipientName  string `json:"recipientName"`
		ContactEmail   string `json:"contactEmail"`
		ExpiresInHours int    `json:"expiresInHours"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "Invalid request body.")
		return
	}
	req.CompanyName = strings.TrimSpace(req.CompanyName)
	req.ContactEmail = strings.TrimSpace(req.ContactEmail)
	slug := slugify(req.CompanyName)
	if slug == "" || req.ContactEmail == "" {
		fail(w, http.StatusBadRequest, "A company name and a contact email are required.")
		return
	}

	// Reject before creating the tenant shell so a taken email leaves no debris.
	if status, msg := h.emailClaimedElsewhere(r.Context(), req.ContactEmail, ""); status != 0 {
		fail(w, status, msg)
		return
	}

	tenant, err := h.CP.CreateTenant(r.Context(), slug, req.CompanyName, false)
	if err != nil {
		if isUniqueViolation(err) {
			fail(w, http.StatusConflict, fmt.Sprintf("A tenant named %q already exists. Use a different company name.", req.CompanyName))
		} else {
			fail(w, http.StatusInternalServerError, "Failed to create tenant.")
		}
		return
	}
	// Seed minimal metadata so the customer's form is pre-filled.
	seed := map[string]any{
		"company_name":      req.CompanyName,
		"super_admin_name":  req.RecipientName,
		"super_admin_email": req.ContactEmail,
	}
	if md, mErr := json.Marshal(seed); mErr == nil {
		if mdErr := h.CP.SetTenantMetadata(r.Context(), tenant.ID, string(md)); mdErr != nil {
			slog.Error("save tenant metadata failed", "tenant", tenant.ID, "error", mdErr)
		}
	}

	token, err := randomToken()
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to generate invite token.")
		return
	}
	invite, err := h.CP.CreateInvite(r.Context(), tenant.ID, req.ContactEmail, token, inviteExpiry(req.ExpiresInHours))
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to create invite.")
		return
	}

	link := applyLink(token)
	// Notify accepts before it sends, so a nil send error does not mean the
	// email went out: confirm the first delivery attempt before reporting it.
	res, sendErr := services.SendOnboardingInviteEmailWithResult(r.Context(), tenant.ID, invite.ID, req.ContactEmail, req.RecipientName, link)
	persistNotifyIDs(r.Context(), "tenant invite", invite.ID, res, sendErr, h.CP.SetInviteNotifyIDs)
	outcome := services.ConfirmEmailDelivery(r.Context(), tenant.ID, res, sendErr)
	logAuditErr("platform_audit", h.CP.LogPlatformAudit(r.Context(), admin.ID, admin.Email, tenant.ID, "tenant.invited", "{}"))

	resp := map[string]any{
		"success":    true,
		"tenantId":   tenant.ID,
		"slug":       tenant.Slug,
		"inviteLink": link,
		"expiresAt":  invite.ExpiresAt,
	}
	applyEmailOutcome(r.Context(), resp, outcome, "tenant invite email not delivered (invite still valid)",
		"tenant", tenant.ID, "invite_id", invite.ID)
	writeJSON(w, http.StatusCreated, resp)
}

// ListTenants returns tenants, newest first. Platform-admin only.
//
// With no query params it returns every tenant (the original contract). With
// ?limit=N and/or ?cursor=C it returns one keyset page (N clamped to
// tenancy.MaxTenantPageSize) plus "nextCursor" — "" on the last page; pass the
// cursor back unchanged to continue.
func (h *TenantOps) ListTenants(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePlatformAdmin(r); !ok {
		fail(w, http.StatusForbidden, "Platform admin privileges required.")
		return
	}
	query := r.URL.Query()
	paged := query.Has("limit") || query.Has("cursor")

	var (
		tenants    []tenancy.Tenant
		nextCursor string
		err        error
	)
	if paged {
		limit := tenancy.MaxTenantPageSize
		if raw := query.Get("limit"); raw != "" {
			n, convErr := strconv.Atoi(raw)
			if convErr != nil || n < 1 {
				fail(w, http.StatusBadRequest, "limit must be a positive integer.")
				return
			}
			limit = n
		}
		tenants, nextCursor, err = h.CP.ListTenantsPage(r.Context(), limit, query.Get("cursor"))
		if errors.Is(err, tenancy.ErrInvalidTenantCursor) {
			fail(w, http.StatusBadRequest, "Invalid cursor.")
			return
		}
	} else {
		tenants, err = h.CP.ListTenants(r.Context())
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to list tenants.")
		return
	}
	out := make([]map[string]any, 0, len(tenants))
	for i := range tenants {
		t := tenants[i]
		meta := json.RawMessage(t.Metadata)
		if len(meta) == 0 {
			meta = json.RawMessage("{}")
		}
		out = append(out, map[string]any{
			"id": t.ID, "slug": t.Slug, "displayName": t.DisplayName,
			"status": t.Status, "migrationStatus": t.MigrationStatus,
			"dbName": t.DBName, "createdAt": t.CreatedAt,
			"hardDeleteAfter":         t.HardDeleteAfter,
			"metadata":                meta,
			"isPlatformOwner":         t.IsPlatformOwner,
			"r2Bucket":                t.R2Bucket,
			"singleSessionEnforced":   t.SingleSessionEnforced,
			"takeoverCooldownMinutes": t.TakeoverCooldownMinutes,
			"takeoverDailyCap":        t.TakeoverDailyCap,
		})
	}
	resp := map[string]any{"success": true, "tenants": out}
	if paged {
		resp["nextCursor"] = nextCursor
	}
	writeJSON(w, http.StatusOK, resp)
}

// TenantLifecycle handles /api/platform/tenants/{id}/{action} where action is
// suspend | restore | delete | force-delete | purge | invites. Platform-admin
// only. purge permanently destroys the tenant (bucket, database, records) and
// needs {"confirmSlug": "<slug>"} in the body; no action may suspend or delete
// the platform-owner tenant (see lifecycleGuard).
func (h *TenantOps) TenantLifecycle(w http.ResponseWriter, r *http.Request) {
	admin, ok := h.requirePlatformAdmin(r)
	if !ok {
		fail(w, http.StatusForbidden, "Platform admin privileges required.")
		return
	}

	rest := strings.TrimPrefix(r.URL.Path, "/api/platform/tenants/")
	parts := strings.Split(rest, "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		fail(w, http.StatusBadRequest, "Expected /api/platform/tenants/{id}/{action}.")
		return
	}
	id, action := parts[0], parts[1]

	// Invite management (list + resend) lives under the tenant resource.
	if action == "invites" {
		h.tenantInvites(w, r, admin, id)
		return
	}

	// Async job status/retry (provisioning, etc.) lives under the tenant resource.
	if action == "jobs" {
		h.tenantJobs(w, r, admin, id, parts[2:])
		return
	}

	if len(parts) != 2 {
		fail(w, http.StatusBadRequest, "Expected /api/platform/tenants/{id}/{action}.")
		return
	}

	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	// Onboarding approval lives under the tenant resource too.
	if action == "approve" || action == "reject" {
		h.reviewOnboarding(w, r, admin, id, action)
		return
	}

	if !lifecycleActions[action] {
		fail(w, http.StatusBadRequest, "Unknown action: "+action)
		return
	}

	tenant, err := h.CP.TenantByID(r.Context(), id)
	if errors.Is(err, tenancy.ErrTenantNotFound) {
		fail(w, http.StatusNotFound, "Tenant not found.")
		return
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to load tenant.")
		return
	}

	confirmSlug := ""
	if action == lifecyclePurge {
		var ok bool
		if confirmSlug, ok = readPurgeConfirmation(w, r); !ok {
			return
		}
	}
	if status, msg := lifecycleGuard(tenant, action, confirmSlug); status != 0 {
		fail(w, status, msg)
		return
	}

	switch action {
	case lifecycleSuspend:
		err = h.CP.SetTenantStatus(r.Context(), id, tenancy.StatusSuspended)
	case lifecycleRestore:
		err = h.CP.RestoreTenant(r.Context(), id)
	case lifecycleDelete:
		err = h.CP.MarkTenantDeleted(r.Context(), id, time.Now().Add(tenantDeleteGraceDays*24*time.Hour))
	case lifecycleForceDelete:
		// Soft-delete with an immediate deadline; nothing is destroyed. The
		// real, irreversible removal is lifecyclePurge.
		err = h.CP.MarkTenantDeleted(r.Context(), id, time.Now())
	case lifecyclePurge:
		h.purgeTenant(w, r, admin, tenant)
		return
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "Lifecycle action failed.")
		return
	}
	if action != lifecycleRestore {
		h.evictTenantPool(id)
	}
	logAuditErr("platform_audit", h.CP.LogPlatformAudit(r.Context(), admin.ID, admin.Email, id, "tenant."+action, "{}"))
	writeJSON(w, http.StatusOK, models.APIResponse{Success: true, Message: "Tenant " + action + " applied."})
}

// jobView is the JSON shape returned for an async_jobs row.
func jobView(j jobqueue.Job) map[string]any {
	view := map[string]any{
		"id":          j.ID,
		"jobType":     j.JobType,
		"status":      j.Status,
		"attempts":    j.Attempts,
		"maxAttempts": j.MaxAttempts,
		"createdAt":   j.CreatedAt,
		"updatedAt":   j.UpdatedAt,
	}
	if j.LastError != nil {
		view["lastError"] = *j.LastError
	}
	if len(j.Progress) > 0 {
		view["progress"] = json.RawMessage(j.Progress)
	}
	return view
}

// tenantJobs handles GET /api/platform/tenants/{id}/jobs (list recent async
// jobs for the tenant — e.g. provisioning status) and
// POST /api/platform/tenants/{id}/jobs/{jobId}/retry (requeue a failed/dead
// job). Lets platform admins see and recover from partial provisioning
// failures without a server restart.
func (h *TenantOps) tenantJobs(w http.ResponseWriter, r *http.Request, admin middleware.UserContextPayload, tenantID string, rest []string) {
	if h.Jobs == nil {
		fail(w, http.StatusServiceUnavailable, "Job queue not available.")
		return
	}

	switch {
	case len(rest) == 0:
		if r.Method != http.MethodGet {
			fail(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		jobs, err := h.Jobs.ListForTenant(r.Context(), tenantID, 20)
		if err != nil {
			fail(w, http.StatusInternalServerError, "Failed to list jobs.")
			return
		}
		out := make([]map[string]any, 0, len(jobs))
		for _, j := range jobs {
			out = append(out, jobView(j))
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "jobs": out})

	case len(rest) == 2 && rest[1] == "retry":
		if r.Method != http.MethodPost {
			fail(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		if err := h.Jobs.Retry(r.Context(), rest[0]); err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		logAuditErr("platform_audit", h.CP.LogPlatformAudit(r.Context(), admin.ID, admin.Email, tenantID, "job.retry", "{}"))
		writeJSON(w, http.StatusOK, models.APIResponse{Success: true, Message: "Job requeued."})

	default:
		fail(w, http.StatusBadRequest, "Expected /api/platform/tenants/{id}/jobs[/{jobId}/retry].")
	}
}

// inviteView is the JSON shape returned for invites (token is the "invite key").
// Tokens are stored hashed, so token/inviteLink are only present on the
// create/resend response that minted them; a listed invite has neither, and
// a fresh link comes from resending it.
func inviteView(inv tenancy.Invite) map[string]any {
	view := map[string]any{
		"id":           inv.ID,
		"contactEmail": inv.ContactEmail,
		"status":       inv.Status,
		"expiresAt":    inv.ExpiresAt,
		"acceptedAt":   inv.AcceptedAt,
		"createdAt":    inv.CreatedAt,
		"expired":      inv.Status == "pending" && time.Now().After(inv.ExpiresAt),
	}
	if inv.Token != "" {
		view["token"] = inv.Token
		view["inviteLink"] = applyLink(inv.Token)
	}
	return view
}

type resendInviteRequest struct {
	ContactEmail   string `json:"contactEmail"`
	ExpiresInHours int    `json:"expiresInHours"`
}

// tenantInvites handles GET (list) and POST (resend/retry) for a tenant's
// invites. POST re-issues the latest invite with a fresh token + expiry and
// re-sends the email; if no invite exists yet it creates one.
func (h *TenantOps) tenantInvites(w http.ResponseWriter, r *http.Request, admin middleware.UserContextPayload, tenantID string) {
	switch r.Method {
	case http.MethodGet:
		invites, err := h.CP.ListInvitesByTenant(r.Context(), tenantID)
		if err != nil {
			fail(w, http.StatusInternalServerError, "Failed to load invites.")
			return
		}
		// The notifications were created under the INVITED tenant, so that is
		// the scope notify is asked about.
		idx := loadEmailStatuses(r.Context(), tenantID,
			notifyIDsOf(invites, func(i tenancy.Invite) []string { return i.NotifyNotificationIDs })...)
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "invites": tenantInviteViews(invites, idx)})

	case http.MethodPost:
		tenant, err := h.CP.TenantByID(r.Context(), tenantID)
		if err != nil {
			fail(w, http.StatusNotFound, "Tenant not found.")
			return
		}

		var req resendInviteRequest
		_ = json.NewDecoder(r.Body).Decode(&req) // body is optional

		token, err := randomToken()
		if err != nil {
			fail(w, http.StatusInternalServerError, "Failed to generate invite token.")
			return
		}
		expiresAt := inviteExpiry(req.ExpiresInHours)

		// Re-issue the latest invite, or create one if none exists.
		latest, err := h.CP.LatestInviteForTenant(r.Context(), tenantID)
		if err != nil {
			fail(w, http.StatusInternalServerError, "Failed to load invites.")
			return
		}

		contactEmail := strings.TrimSpace(req.ContactEmail)
		if contactEmail == "" && latest != nil {
			contactEmail = latest.ContactEmail
		}
		if contactEmail == "" {
			fail(w, http.StatusBadRequest, "A contact email is required to send an invite.")
			return
		}
		if status, msg := h.emailClaimedElsewhere(r.Context(), contactEmail, tenantID); status != 0 {
			fail(w, status, msg)
			return
		}

		var invite *tenancy.Invite
		if latest != nil {
			invite, err = h.CP.RefreshInvite(r.Context(), latest.ID, token, expiresAt)
		} else {
			invite, err = h.CP.CreateInvite(r.Context(), tenantID, contactEmail, token, expiresAt)
		}
		if err != nil {
			fail(w, http.StatusInternalServerError, "Failed to issue invite.")
			return
		}

		// Email is best-effort: the invite (key + link) is valid regardless, so
		// the owner can always copy the link if delivery is unavailable (e.g. no
		// Notify configured in dev). Surface the outcome via emailSent.
		link := applyLink(token)
		res, sendErr := services.SendOnboardingInviteEmailWithResult(r.Context(), tenant.ID, invite.ID, contactEmail, tenant.DisplayName, link)
		persistNotifyIDs(r.Context(), "tenant invite resend", invite.ID, res, sendErr, h.CP.SetInviteNotifyIDs)
		outcome := services.ConfirmEmailDelivery(r.Context(), tenant.ID, res, sendErr)
		logAuditErr("platform_audit", h.CP.LogPlatformAudit(r.Context(), admin.ID, admin.Email, tenantID, "tenant.invite_resent", "{}"))

		resp := map[string]any{
			"success": true,
			"invite":  inviteView(*invite),
		}
		applyEmailOutcome(r.Context(), resp, outcome, "tenant invite resend email not delivered (invite still valid)",
			"tenant", tenant.ID, "invite_id", invite.ID)
		writeJSON(w, http.StatusOK, resp)

	default:
		fail(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// ---- auth: tenant login -----------------------------------------------------

type tenantLoginRequest struct {
	Email      string `json:"email"`
	Password   string `json:"password"`
	RememberMe bool   `json:"rememberMe"`
}

// TenantLogin authenticates against control-plane identities and mints a
// tenant-scoped JWT. Path: POST /api/auth/tenant-login
func (h *TenantOps) TenantLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	var req tenantLoginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "Invalid request body.")
		return
	}
	if req.Email == "" || req.Password == "" {
		fail(w, http.StatusBadRequest, "email and password are required.")
		return
	}

	identity, err := h.CP.IdentityByEmail(r.Context(), req.Email)
	if errors.Is(err, tenancy.ErrIdentityNotFound) {
		burnPasswordCheck(req.Password) // same latency as a wrong password
		logSecurityEvent(r, "login_failed", "email", req.Email, "reason", "unknown_identity")
		fail(w, http.StatusUnauthorized, "Invalid email or password.")
		return
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "Login failed.")
		return
	}
	if identity.PasswordHash == "" {
		burnPasswordCheck(req.Password)
		fail(w, http.StatusUnauthorized, "This account uses single sign-on.")
		return
	}
	if refuseIfLoginLocked(w, r, h.CP, identity.ID, "login_failed") {
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(identity.PasswordHash), []byte(req.Password)); err != nil {
		noteLoginFailure(r, h.CP, identity.ID)
		logSecurityEvent(r, "login_failed", "email", req.Email, "identity", identity.ID, "reason", "bad_password")
		fail(w, http.StatusUnauthorized, "Invalid email or password.")
		return
	}
	noteLoginSuccess(r, h.CP, identity.ID)

	h.completeLogin(w, r, identity, loginAttempt{email: req.Email, rememberMe: req.RememberMe})
}

// loginAttempt carries what the password step established into completeLogin.
type loginAttempt struct {
	email      string // as typed at sign-in, for security logs
	rememberMe bool
	// codeVerified is set once the emailed sign-in code has been checked
	// (MFAVerify), so completeLogin mints the session instead of asking again.
	codeVerified bool
	// takeover is set once the user confirmed ending their other session
	// (SessionTakeover), so the single-session gate replaces it without asking.
	takeover bool
}

// completeLogin runs everything between a verified password and a session:
// workspace standing, the staff-or-portal decision, the emailed-code step for
// an identity with two-step verification on, then the session itself.
// MFAVerify re-enters here after a correct code, so standing is checked again
// at that moment rather than trusted from when the code was sent.
func (h *TenantOps) completeLogin(w http.ResponseWriter, r *http.Request, identity *tenancy.Identity, at loginAttempt) {
	// Check the user's workspace standing — suspended/disabled accounts must not
	// be able to log in even though their control-plane identity still exists.
	//
	// A missing users row is not an automatic denial: staff membership IS the
	// users row, but a customer-portal identity holds a control-plane identity
	// and never a users row (see customer_portal_user) by design, not by
	// mistake. So a missing row falls through to tryPortalLogin below instead
	// of failing outright — this is the merged login entry point for both
	// surfaces. Only once THAT also finds nothing is the generic failure
	// (loginFailed) correct. A real lookup error is still a hard denial, same
	// as before: swallowing it would hand a staff-shaped token with no grants
	// to a session that never resolved either way.
	//
	// The tenant-scoped users.full_name is also picked up here when present —
	// it's the field Config > Users edits, and the control-plane identity's
	// full_name is never updated by that flow, so it must not be treated as
	// authoritative once a workspace user row exists.
	loginFailed := false
	displayName := identity.FullName
	var pool *pgxpool.Pool
	tenantEnforced := false
	var limits tenancy.TakeoverLimits
	if identity.TenantID != "" {
		tenant, tErr := h.CP.TenantByID(r.Context(), identity.TenantID)
		if tErr != nil {
			fail(w, http.StatusInternalServerError, "Login failed.")
			return
		}
		tenantEnforced = tenant.SingleSessionEnforced
		limits = limitsFor(tenant)
		// A workspace that cannot be served (suspended, deleted, unprovisioned,
		// under maintenance) must not get a session at all: skipping this check
		// used to mint a token with no grants, so the user landed on an empty
		// dashboard whose every request was refused.
		if !tenant.Servable() && h.refuseUnservableLogin(w, r, identity, tenant, at) {
			return
		}
		if tenant.Servable() {
			if p, pErr := h.Router.PoolFor(r.Context(), tenant); pErr == nil {
				pool = p
				u, uErr := userstore.GetUserByIdentityID(r.Context(), pool, identity.ID)
				switch {
				case errors.Is(uErr, userstore.ErrUserNotFound):
					if h.tryPortalLogin(w, r, identity, at) {
						return
					}
					loginFailed = true
				case uErr != nil:
					fail(w, http.StatusInternalServerError, "Login failed.")
					return
				case u.Status == "suspended":
					fail(w, http.StatusForbidden, "Your account has been suspended. Contact your workspace administrator.")
					return
				case u.Status == "disabled":
					fail(w, http.StatusForbidden, "Your account has been deactivated.")
					return
				}
				if u != nil && u.FullName != "" {
					displayName = u.FullName
				}
			}
		}
	}
	if loginFailed {
		// Every failure above (unknown identity, bad password, no workspace
		// standing on either surface) returns this same message and reason —
		// distinguishing them would let this endpoint be used to enumerate
		// which emails have a StoneSuite account of any kind.
		logSecurityEvent(r, "login_failed", "email", at.email,
			"identity", identity.ID, "reason", "no_workspace_user")
		fail(w, http.StatusUnauthorized, "Invalid email or password.")
		return
	}
	if h.requireLoginCode(w, r, identity, at) {
		return
	}

	// Surface platform-admin status so the frontend can gate owner-only UI
	// (e.g. customer onboarding). Non-fatal if the lookup fails — default false.
	isPlatformAdmin, err := h.CP.IsPlatformAdmin(r.Context(), identity.ID)
	if err != nil {
		isPlatformAdmin = false
	}

	// One live session per licensed user: may answer 409 active_session and
	// stop here until the user confirms ending the other browser's session.
	sid, done := beginSession(w, r, h.CP, sessionStart{
		identity: identity, rememberMe: at.rememberMe, takeover: at.takeover, guard: h.Sessions,
		enforced: singleSessionApplies(tenantEnforced, isPlatformAdmin, false),
		limits:   limits, tenantID: identity.TenantID, pool: pool,
	})
	if done {
		return
	}

	// Remember-me lengthens the refresh token only: the access token cannot be
	// revoked, so it is always short-lived (see accessTokenLifetime).
	d := accessTokenLifetime()
	accessibleResources := resolveAccessibleResources(r.Context(), pool, identity.ID, "")
	token, err := generateTenantJWT(tenantClaims{identityID: identity.ID, email: identity.Email,
		tenantID: identity.TenantID, sessionID: sid, accessibleResources: accessibleResources}, d)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to sign token.")
		return
	}

	// Issue refresh token (DB-backed, rotated on every use).
	refreshRaw, refreshExpiry, err := issueRefreshToken(r.Context(), h.CP, identity.ID, sid, at.rememberMe)
	if err != nil {
		// Non-fatal: session still works without a refresh token; user will
		// just need to re-login when the access token expires.
		log.Printf("warn: failed to issue refresh token for identity %s: %v", identity.ID, err)
		refreshRaw = ""
	}

	// Set the JWT as an httpOnly cookie so it survives page refreshes without
	// being accessible to JavaScript (XSS protection). The Authorization header
	// interceptor in the frontend Axios client serves as a fallback for the
	// in-memory token that exists immediately after login.
	accessExpiry := time.Now().Add(d)
	if err := setAuthCookies(w, token, d, refreshRaw, refreshExpiry); err != nil {
		fail(w, http.StatusInternalServerError, "Failed to establish session.")
		return
	}

	// Resolve the caller's effective grants live, so the frontend gets its
	// permission set atomically with the token instead of needing a separate
	// follow-up call to /api/tenant/users/me/permissions that could be
	// skipped or raced, leaving stale permissions in the UI.
	var grants []authz.Grant
	if pool != nil {
		if g, gErr := authz.EffectiveGrants(r.Context(), pool, identity.ID); gErr == nil {
			grants = g
		}
	}
	if grants == nil {
		grants = []authz.Grant{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":   true,
		"token":     token,
		"expiresAt": accessExpiry.UnixMilli(),
		"grants":    grants,
		"user": map[string]any{
			"id": identity.ID, "email": identity.Email,
			"fullName": displayName, "tenantId": identity.TenantID,
			"isPlatformAdmin": isPlatformAdmin,
		},
	})
}

// tryPortalLogin completes TenantLogin as a customer-portal session, once the
// staff branch above has determined this identity holds no `users` row under
// its home tenant. Mirrors PortalAuthOps.Login's token-minting exactly (same
// claim shape, same cookie path) so a session started here is indistinguishable
// from one started at the old dedicated portal endpoint — every downstream
// check (RequireAuth's path confinement, RequirePortal, the portal document
// predicates) keys off the token, not off which handler minted it.
//
// Returns false, having written nothing, when the identity has never held
// portal access at all — the caller then falls through to the shared
// "Invalid email or password." response. That fall-through is the point: this
// endpoint must not reveal whether a rejected email belongs to a customer, a
// staff member, or neither, when the password check alone couldn't tell.
//
// A correct password is a different story: once that has already succeeded,
// telling a customer whose access is suspended or revoked "invalid password"
// instead is actively misleading, not a security feature — it sends them
// down a forgot-password loop that can never restore access on its own,
// mirroring the same UX the staff branch above already gives a suspended
// workspace user. So a former-or-current portal identity with zero
// currently-active links gets a specific, honest response here instead.
//
// An identity with two-step verification on is asked for its emailed code
// here too, before any portal session exists: the code step keys off the
// identity, not off which surface the session lands on.
func (h *TenantOps) tryPortalLogin(w http.ResponseWriter, r *http.Request, identity *tenancy.Identity, at loginAttempt) bool {
	links, err := h.CP.PortalTenantsForIdentity(r.Context(), identity.ID)
	if err != nil {
		return false
	}
	workspaces := servableWorkspaces(r.Context(), h.CP, links, "")
	if len(workspaces) == 0 {
		everLinked, everErr := h.CP.AnyPortalLinkExists(r.Context(), identity.ID)
		if everErr == nil && everLinked {
			logSecurityEvent(r, "portal_login_blocked_no_active_access", "identity", identity.ID)
			fail(w, http.StatusForbidden,
				"Your portal access is not currently active. Contact the business you work with to restore it.")
			return true
		}
		return false
	}
	if h.requireLoginCode(w, r, identity, at) {
		return true
	}
	active := workspaces[0].TenantID
	workspaces[0].Active = true

	d := portalTokenDuration()
	token, err := generatePortalJWT(identity.ID, identity.Email, active, d)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to sign token.")
		return true
	}
	refreshRaw, refreshExpiry, err := issueRefreshToken(r.Context(), h.CP, identity.ID, "", false)
	if err != nil {
		log.Printf("warn: failed to issue portal refresh token for identity %s: %v", identity.ID, err)
		refreshRaw = ""
	}
	if err := setAuthCookiesAt(w, token, d, refreshRaw, refreshExpiry, portalRefreshCookiePath); err != nil {
		fail(w, http.StatusInternalServerError, "Failed to establish session.")
		return true
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":    true,
		"token":      token,
		"expiresAt":  time.Now().Add(d).UnixMilli(),
		"tenantId":   active,
		"kind":       middleware.KindPortal,
		"workspaces": workspaces,
		"user": map[string]any{
			"id": identity.ID, "email": identity.Email, "fullName": identity.FullName,
		},
	})
	return true
}

// tenantDisplayName resolves the name to show for a signed-in identity. The
// tenant-scoped users.full_name — the field Config > Users edits — is
// authoritative once a workspace user row exists; the control-plane
// identity.full_name is only a fallback for platform-admin-only identities
// with no tenant workspace.
func tenantDisplayName(ctx context.Context, cp *tenancy.ControlPlane, router *tenancy.Router, identity *tenancy.Identity) string {
	if identity.TenantID == "" {
		return identity.FullName
	}
	tenant, err := cp.TenantByID(ctx, identity.TenantID)
	if err != nil || !tenant.Servable() {
		return identity.FullName
	}
	pool, err := router.PoolFor(ctx, tenant)
	if err != nil {
		return identity.FullName
	}
	u, err := userstore.GetUserByIdentityID(ctx, pool, identity.ID)
	if err != nil || u.FullName == "" {
		return identity.FullName
	}
	return u.FullName
}

// ChangePassword updates the authenticated caller's password. Requires the
// current password for verification. Path: POST /api/auth/change-password
func (h *TenantOps) ChangePassword(w http.ResponseWriter, r *http.Request) {
	payload, err := middleware.GetUserFromContext(r.Context())
	if err != nil || payload.ID == "" {
		fail(w, http.StatusUnauthorized, "Authentication required.")
		return
	}

	var req struct {
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "Invalid request body.")
		return
	}
	if req.CurrentPassword == "" || req.NewPassword == "" {
		fail(w, http.StatusBadRequest, "currentPassword and newPassword are required.")
		return
	}
	if len(req.NewPassword) < 8 {
		fail(w, http.StatusBadRequest, "New password must be at least 8 characters.")
		return
	}

	identity, err := h.CP.IdentityByID(r.Context(), payload.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to load identity.")
		return
	}
	if identity.PasswordHash == "" {
		fail(w, http.StatusBadRequest, "This account uses single sign-on and has no password to change.")
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(identity.PasswordHash), []byte(req.CurrentPassword)); err != nil {
		logSecurityEvent(r, "change_password_failed", "identity", payload.ID, "reason", "bad_current_password")
		fail(w, http.StatusUnauthorized, "Current password is incorrect.")
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), 10)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to hash password.")
		return
	}
	// Every other session ends with the old password; the caller's own
	// refresh token is kept, so changing a password does not sign them out.
	if err := h.CP.SetIdentityPasswordRevokingSessions(r.Context(), identity.ID, string(hash), presentedRefreshTokenHash(r)); err != nil {
		slog.Error("change password", "identity", identity.ID, "error", err)
		fail(w, http.StatusInternalServerError, "Failed to update password.")
		return
	}
	logSecurityEvent(r, "password_changed", "identity", identity.ID, "other_sessions_revoked", true)

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": "Password updated successfully.",
	})
}

// Logout revokes the refresh token (final, no grace) and clears both auth cookies. Path: POST /api/auth/logout
func (h *TenantOps) Logout(w http.ResponseWriter, r *http.Request) {
	revokeSessionOnLogout(w, r, h.CP, h.Sessions)
}

// RefreshSession issues a new access + refresh token pair given a valid refresh
// token cookie. The old refresh token is revoked (rotation). An optional
// JSON body {"activeRoleId": "..."} lets the caller re-assert an active-role
// selection across the refresh -- see the activeRoleID note below for why
// this exists. Path: POST /api/auth/refresh
func (h *TenantOps) RefreshSession(w http.ResponseWriter, r *http.Request) {
	// Best-effort: an absent or malformed body (every caller before this
	// field existed) just means no active role to preserve, not an error --
	// this must never block a refresh.
	var req struct {
		ActiveRoleID string `json:"activeRoleId"`
		// LastActiveAt is the user's last real activity (unix ms) as the
		// browser saw it; it keeps the session alive past the inactivity
		// limit only while the user is really there (see refreshSessionID).
		LastActiveAt int64 `json:"lastActiveAt"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	var reportedActive *time.Time
	if req.LastActiveAt > 0 {
		t := time.UnixMilli(req.LastActiveAt)
		reportedActive = &t
	}

	cookie, err := r.Cookie("refresh_token")
	if err != nil || cookie.Value == "" {
		fail(w, http.StatusUnauthorized, "No refresh token.")
		return
	}

	rec, hash, ok := claimRefreshToken(w, r, h.CP, cookie.Value, "refresh_token_reused")
	if !ok {
		return
	}

	// Load the identity to rebuild the JWT claims.
	identity, err := h.CP.IdentityByID(r.Context(), rec.IdentityID)
	if errors.Is(err, tenancy.ErrIdentityNotFound) {
		clearAuthCookies(w)
		fail(w, http.StatusUnauthorized, "Identity not found. Please sign in again.")
		return
	}
	if err != nil {
		slog.Error("refresh: load identity", "error", err)
		fail(w, http.StatusInternalServerError, "Failed to refresh session.")
		return
	}

	// Reject suspended/disabled users — their refresh tokens must not extend
	// sessions. A missing users row is a hard denial, not a skip: same
	// reasoning as TenantLogin above — staff membership IS the users row, and
	// portal customers hold a control-plane identity but never one. Refresh
	// tokens for both are minted through the same issueRefreshToken /
	// RefreshTokenByHash store, so swallowing this lookup's error here would
	// let a portal customer's refresh token mint a fresh staff-scoped access
	// token with this handler.
	var pool *pgxpool.Pool
	var activeRoleID string
	tenantEnforced := false
	if identity.TenantID != "" {
		tenant, tErr := h.CP.TenantByID(r.Context(), identity.TenantID)
		if tErr != nil {
			fail(w, http.StatusInternalServerError, "Failed to refresh session.")
			return
		}
		tenantEnforced = tenant.SingleSessionEnforced
		if !tenant.Servable() && h.refuseUnservableRefresh(w, r, identity, tenant) {
			return
		}
		if tenant.Servable() {
			if p, pErr := h.Router.PoolFor(r.Context(), tenant); pErr == nil {
				pool = p
				u, uErr := userstore.GetUserByIdentityID(r.Context(), pool, identity.ID)
				switch {
				case errors.Is(uErr, userstore.ErrUserNotFound):
					logSecurityEvent(r, "login_failed", "identity", identity.ID, "reason", "no_workspace_user_refresh")
					clearAuthCookies(w)
					fail(w, http.StatusUnauthorized, "Session invalid. Please sign in again.")
					return
				case uErr != nil:
					fail(w, http.StatusInternalServerError, "Failed to refresh session.")
					return
				case u.Status == "suspended" || u.Status == "disabled":
					clearAuthCookies(w)
					fail(w, http.StatusForbidden, "Account suspended. Please contact your administrator.")
					return
				}
				// Only honor a requested active role if this identity still
				// holds it -- same check SwitchRole uses (rbac.go). A stale
				// or tampered client-supplied id just falls back to no active
				// role (the pre-existing behavior) rather than failing the
				// refresh outright.
				if req.ActiveRoleID != "" {
					for _, ur := range u.Roles {
						if ur.ID == req.ActiveRoleID {
							activeRoleID = req.ActiveRoleID
							break
						}
					}
				}
			}
		}
	}

	// A replaced or logged-out session may not be refreshed; a pre-session
	// token is adopted into a new session (see refreshSessionID).
	sid, d, adopted, ok := h.refreshSessionID(w, r, identity, rec, tenantEnforced, reportedActive)
	if !ok {
		return
	}

	// Mint a new access token (d is cut short near the session's 12-hour end).
	// activeRoleID preserves whatever role the caller had selected (see the
	// request body parsing above) instead of always dropping it -- silent
	// refreshes happen often enough (any 401 against a cross-origin client
	// like stonesuite-notify triggers one) that always resetting to the full
	// aggregate of every assigned role made an explicit "switch to a
	// restricted role" selection unreliable in practice.
	accessibleResources := resolveAccessibleResources(r.Context(), pool, identity.ID, activeRoleID)
	newToken, err := generateTenantJWT(tenantClaims{identityID: identity.ID, email: identity.Email,
		tenantID: identity.TenantID, activeRoleID: activeRoleID, sessionID: sid,
		accessibleResources: accessibleResources}, d)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to sign token.")
		return
	}

	// Rotate: issue the replacement and revoke the old token atomically. The
	// rotation re-checks the token under a row lock, so a reuse, a superseded
	// replay or an expiry found there is answered like one found by the claim;
	// any other failure leaves the old token valid and answers 500.
	refreshRaw, refreshExpiry, err := rotateRefreshToken(r, h.CP, hash)
	if err != nil {
		refreshTokenFailed(w, r, h.CP, err, hash, "refresh_token_reused")
		return
	}
	if adopted {
		if aErr := h.CP.AttachRefreshTokenSession(r.Context(), tenancy.HashRefreshToken(refreshRaw), sid); aErr != nil {
			slog.Error("refresh: attach adopted session", "identity", identity.ID, "error", aErr)
		}
	}

	accessExpiry := time.Now().Add(d)
	if err := setAuthCookies(w, newToken, d, refreshRaw, refreshExpiry); err != nil {
		fail(w, http.StatusInternalServerError, "Failed to refresh session.")
		return
	}

	// EffectiveGrantsForRole, not context-based EffectiveGrants: the request
	// context still reflects the token being replaced, not activeRoleID just
	// resolved above (same reasoning as SwitchRole, rbac.go).
	var grants []authz.Grant
	if pool != nil {
		if g, gErr := authz.EffectiveGrantsForRole(r.Context(), pool, identity.ID, activeRoleID); gErr == nil {
			grants = g
		}
	}
	if grants == nil {
		grants = []authz.Grant{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":      true,
		"token":        newToken,
		"expiresAt":    accessExpiry.UnixMilli(),
		"activeRoleId": activeRoleID,
		"grants":       grants,
	})
}

// clearAuthCookies sets MaxAge=-1 on all session cookies to force browser deletion.
func clearAuthCookies(w http.ResponseWriter) {
	for _, name := range []string{"auth_token", "refresh_token", "csrf_token"} {
		http.SetCookie(w, &http.Cookie{
			Name:     name,
			Value:    "",
			Path:     "/",
			HttpOnly: true,
			MaxAge:   -1,
		})
	}
	// refresh_token is path-scoped, so the "/" clear above does not reach it.
	// Clear both the staff and portal paths — clearing a cookie that was never
	// set is harmless, and this keeps one logout helper correct for both.
	for _, path := range []string{staffRefreshCookiePath, portalRefreshCookiePath} {
		http.SetCookie(w, &http.Cookie{
			Name:     "refresh_token",
			Value:    "",
			Path:     path,
			HttpOnly: true,
			MaxAge:   -1,
		})
	}
}

// ---- forgot / reset password ------------------------------------------------

// ForgotPassword POST /api/auth/forgot-password
// Generates a one-hour reset token and emails it to the address on file.
// Always returns HTTP 200 — never reveals whether the email exists.
func (h *TenantOps) ForgotPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "Method not allowed.")
		return
	}
	var req struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "Invalid request body.")
		return
	}
	req.Email = strings.TrimSpace(strings.ToLower(req.Email))

	// Always return 200 whether or not the email exists, without waiting for the
	// send, so neither the answer nor its timing says whether there is an account.
	const successMsg = "If that email is registered, a reset link has been sent."

	identity, err := h.CP.IdentityByEmail(r.Context(), req.Email)
	if errors.Is(err, tenancy.ErrIdentityNotFound) {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "message": successMsg})
		return
	}
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to process request.")
		return
	}

	// SSO-only accounts have no password — nothing to reset.
	if identity.PasswordHash == "" && identity.SSOProvider != "" {
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "message": successMsg})
		return
	}

	token, err := randomToken()
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to generate reset token.")
		return
	}
	if err := h.CP.SetIdentityPasswordSetupToken(r.Context(), identity.ID, token, time.Now().Add(time.Hour)); err != nil {
		fail(w, http.StatusInternalServerError, "Failed to initiate password reset.")
		return
	}

	link := resetLink(token)
	h.Emails.send(r.Context(), identity.ID, "password reset email failed (token still valid)", func(ctx context.Context) error {
		return services.SendPasswordResetEmail(ctx, identity.TenantID, identity.ID, identity.Email, identity.FullName, link)
	})

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "message": successMsg})
}

// ValidateResetToken GET /api/auth/reset-password/{token}
// Returns whether the token is valid and the email it belongs to.
// Used by the frontend to decide whether to show the form or an error state.
func (h *TenantOps) ValidateResetToken(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if token == "" {
		fail(w, http.StatusBadRequest, "Missing reset token.")
		return
	}
	identity, err := h.CP.IdentityByPasswordToken(r.Context(), token)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"valid":   false,
			"message": "This reset link is invalid or has expired.",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"valid":    true,
		"email":    identity.Email,
		"fullName": identity.FullName,
	})
}

// ResetPassword POST /api/auth/reset-password
// Consumes the reset token and sets the new password. Token is nulled on success.
func (h *TenantOps) ResetPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "Method not allowed.")
		return
	}
	var req struct {
		Token       string `json:"token"`
		NewPassword string `json:"newPassword"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "Invalid request body.")
		return
	}
	if req.Token == "" {
		fail(w, http.StatusBadRequest, "token is required.")
		return
	}
	if len(req.NewPassword) < 8 {
		fail(w, http.StatusBadRequest, "Password must be at least 8 characters.")
		return
	}

	identity, err := h.CP.IdentityByPasswordToken(r.Context(), req.Token)
	if err != nil {
		fail(w, http.StatusBadRequest, "This reset link is invalid or has expired.")
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), 10)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to hash password.")
		return
	}
	// ConsumePasswordToken sets the password only while the token is still
	// unspent, so two concurrent submissions of one link can't both succeed,
	// and ends every session: whoever forced a reset may be holding one.
	if err := h.CP.ConsumePasswordToken(r.Context(), identity.ID, req.Token, string(hash)); err != nil {
		if errors.Is(err, tenancy.ErrTokenAlreadyUsed) {
			fail(w, http.StatusBadRequest, "This reset link is invalid or has expired.")
			return
		}
		slog.Error("reset password", "identity", identity.ID, "error", err)
		fail(w, http.StatusInternalServerError, "Failed to update password.")
		return
	}
	logSecurityEvent(r, "password_reset", "identity", identity.ID, "sessions_revoked", true)

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": "Password updated. You can now sign in.",
		"email":   identity.Email,
	})
}

// RepairBucketCORS POST /api/platform/tenants/{id}/repair-cors
// Re-applies the CORS policy to the tenant's R2 bucket. Use when a bucket was
// created before CLOUDFLARE_API_TOKEN was configured (CORS was skipped).
// Platform-admin only.
func (h *TenantOps) RepairBucketCORS(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePlatformAdmin(r); !ok {
		fail(w, http.StatusForbidden, "Platform admin required.")
		return
	}
	if h.CF == nil || !h.CF.IsConfigured() {
		fail(w, http.StatusServiceUnavailable, "Cloudflare API not configured (set CLOUDFLARE_ACCOUNT_ID and CLOUDFLARE_API_TOKEN).")
		return
	}

	id := r.PathValue("id")
	tenant, err := h.CP.TenantByID(r.Context(), id)
	if err != nil {
		fail(w, http.StatusNotFound, "Tenant not found.")
		return
	}
	if tenant.R2Bucket == "" {
		fail(w, http.StatusBadRequest, "Tenant has no R2 bucket assigned.")
		return
	}

	if err := h.CF.SetBucketCORS(r.Context(), tenant.R2Bucket, h.CORSOrigins); err != nil {
		log.Printf("repair-cors: tenant %s bucket %s: %v", tenant.Slug, tenant.R2Bucket, err)
		fail(w, http.StatusInternalServerError, "Failed to set CORS: "+err.Error())
		return
	}

	log.Printf("repair-cors: applied CORS to bucket %s for tenant %s", tenant.R2Bucket, tenant.Slug)
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": "CORS applied to bucket " + tenant.R2Bucket,
		"bucket":  tenant.R2Bucket,
	})
}

// RepairBucket POST /api/platform/tenants/{id}/repair-bucket
// Creates the tenant's R2 bucket and records it on the tenant row. Use when a
// tenant was provisioned before CLOUDFLARE_API_TOKEN was configured, so the
// automatic bucket-creation step in the provisioner was skipped and r2_bucket
// was left blank (attachment endpoints then 503 forever, since provisioning
// only runs once). Applies CORS immediately after creation. Platform-admin only.
func (h *TenantOps) RepairBucket(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePlatformAdmin(r); !ok {
		fail(w, http.StatusForbidden, "Platform admin required.")
		return
	}
	if h.CF == nil || !h.CF.IsConfigured() {
		fail(w, http.StatusServiceUnavailable, "Cloudflare API not configured (set CLOUDFLARE_ACCOUNT_ID and CLOUDFLARE_API_TOKEN).")
		return
	}

	id := r.PathValue("id")
	tenant, err := h.CP.TenantByID(r.Context(), id)
	if err != nil {
		fail(w, http.StatusNotFound, "Tenant not found.")
		return
	}
	if tenant.R2Bucket != "" {
		fail(w, http.StatusBadRequest, "Tenant already has an R2 bucket assigned: "+tenant.R2Bucket)
		return
	}

	bucket := storage.BucketName(tenant.Slug)
	if err := h.CF.CreateBucket(r.Context(), bucket); err != nil {
		log.Printf("repair-bucket: create bucket %s for tenant %s: %v", bucket, tenant.Slug, err)
		fail(w, http.StatusInternalServerError, "Failed to create bucket: "+err.Error())
		return
	}
	if err := h.CF.SetBucketCORS(r.Context(), bucket, h.CORSOrigins); err != nil {
		log.Printf("repair-bucket: set cors on bucket %s for tenant %s: %v", bucket, tenant.Slug, err)
		fail(w, http.StatusInternalServerError, "Bucket created but failed to set CORS: "+err.Error())
		return
	}
	if err := h.CP.SetTenantR2Bucket(r.Context(), tenant.ID, bucket); err != nil {
		log.Printf("repair-bucket: record bucket %s for tenant %s: %v", bucket, tenant.Slug, err)
		fail(w, http.StatusInternalServerError, "Bucket created but failed to record it: "+err.Error())
		return
	}

	log.Printf("repair-bucket: created and assigned bucket %s for tenant %s", bucket, tenant.Slug)
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": "R2 bucket created and assigned: " + bucket,
		"bucket":  bucket,
		"origins": h.CORSOrigins,
	})
}

// ---- platform setup (log-only token, no public claiming) --------------------

// activateLimiter is a sliding-window counter keyed by IP address.
// Max 5 attempts per 15 minutes — brute-force guard for the activate endpoint.
var (
	activateMu       sync.Mutex
	activateAttempts = map[string][]time.Time{}
)

const (
	activateMaxAttempts = 5
	activateWindow      = 15 * time.Minute
)

func activateAllowed(ip string) bool {
	activateMu.Lock()
	defer activateMu.Unlock()
	cutoff := time.Now().Add(-activateWindow)
	prev := activateAttempts[ip]
	var kept []time.Time
	for _, t := range prev {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= activateMaxAttempts {
		activateAttempts[ip] = kept
		return false
	}
	activateAttempts[ip] = append(kept, time.Now())
	return true
}

// SetupStatus GET /api/platform/setup/status
// Returns whether the platform owner has been bootstrapped and is active.
func (h *TenantOps) SetupStatus(w http.ResponseWriter, r *http.Request) {
	owner, err := h.CP.PlatformOwnerTenant(r.Context())
	bootstrapped := err == nil && owner != nil && owner.Status == "active"
	writeJSON(w, http.StatusOK, map[string]any{
		"success":      true,
		"bootstrapped": bootstrapped,
	})
}

// Activate POST /api/platform/activate
// Consumes the one-time setup token printed to server stdout on first boot.
// Sets the platform admin password, grants admin role, activates the owner
// tenant, and enqueues workspace provisioning. Returns a JWT on success.
// Rate-limited to 5 attempts per 15 minutes per IP.
func (h *TenantOps) Activate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "Method not allowed.")
		return
	}

	// 409 if already active — endpoint has no use after first activation.
	owner, err := h.CP.PlatformOwnerTenant(r.Context())
	if err == nil && owner != nil && owner.Status == "active" {
		fail(w, http.StatusConflict, "Platform already activated.")
		return
	}

	// IP-based rate limit.
	ip := r.RemoteAddr
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		ip = strings.SplitN(xff, ",", 2)[0]
	}
	ip = strings.TrimSpace(ip)
	if !activateAllowed(ip) {
		fail(w, http.StatusTooManyRequests, "Too many activation attempts. Try again in 15 minutes.")
		return
	}

	var req struct {
		Token    string `json:"token"`
		Password string `json:"password"`
		FullName string `json:"fullName"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(w, http.StatusBadRequest, "Invalid request body.")
		return
	}
	if req.Token == "" || req.Password == "" {
		fail(w, http.StatusBadRequest, "token and password are required.")
		return
	}
	if len(req.Password) < 12 {
		fail(w, http.StatusBadRequest, "Password must be at least 12 characters.")
		return
	}

	// Hash the incoming raw token and look up by hash — raw value never stored.
	sum := sha256.Sum256([]byte(req.Token))
	tokenHash := hex.EncodeToString(sum[:])

	identity, err := h.CP.IdentityBySetupTokenHash(r.Context(), tokenHash)
	if err != nil {
		fail(w, http.StatusUnauthorized, "Invalid or expired setup token.")
		return
	}

	// Look up the owner tenant via the identity's tenant_id.
	tenant, err := h.CP.TenantByID(r.Context(), identity.TenantID)
	if err != nil || !tenant.IsPlatformOwner {
		fail(w, http.StatusUnauthorized, "Invalid or expired setup token.")
		return
	}

	// Reject before consuming the one-shot setup token: a misconfigured
	// PLATFORM_ADMIN_EMAIL_DOMAIN must not leave the token burned and the
	// tenant stuck inactive while denying activation.
	if !config.AppConfig.EmailMatchesAdminDomain(identity.Email) {
		logSecurityEvent(r, "platform_admin_grant_denied", "identity_id", identity.ID)
		fail(w, http.StatusForbidden, "This email is not permitted to hold platform admin.")
		return
	}

	// Set password (also clears the token column — one-shot consumed).
	pwHash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to hash password.")
		return
	}
	if err := h.CP.ConsumePasswordToken(r.Context(), identity.ID, req.Token, string(pwHash)); err != nil {
		if errors.Is(err, tenancy.ErrTokenAlreadyUsed) {
			fail(w, http.StatusUnauthorized, "Invalid or expired setup token.")
			return
		}
		fail(w, http.StatusInternalServerError, "Failed to set password.")
		return
	}

	// Grant platform-admin role. (Domain already checked above; this call's
	// own gate is defense-in-depth, kept in case that check is ever bypassed.)
	if err := h.CP.AddPlatformAdmin(r.Context(), identity.ID); err != nil {
		if errors.Is(err, tenancy.ErrAdminDomainNotAllowed) {
			logSecurityEvent(r, "platform_admin_grant_denied", "identity_id", identity.ID)
			fail(w, http.StatusForbidden, "This email is not permitted to hold platform admin.")
			return
		}
		fail(w, http.StatusInternalServerError, "Failed to grant admin role.")
		return
	}

	// Mark tenant active.
	if err := h.CP.ActivatePlatformOwner(r.Context(), tenant.ID); err != nil {
		fail(w, http.StatusInternalServerError, "Failed to activate platform.")
		return
	}

	// Enqueue workspace provisioning (creates tenant DB with seeded workflows/roles).
	if h.Prov != nil {
		h.Prov.Enqueue(provisioning.Job{
			TenantID:   tenant.ID,
			Slug:       tenant.Slug,
			IdentityID: identity.ID,
			Email:      identity.Email,
			FullName:   identity.FullName,
		})
	}

	// Issue access JWT so the caller is immediately logged in. No
	// accessible_resources claim here: the workspace DB is still being
	// provisioned asynchronously (see the Enqueue above), so there is no
	// tenant pool to resolve RBAC grants against yet. The token comes back
	// unrestricted, which is correct — this identity is the new platform
	// owner and is about to hold full access to their own tenant anyway.
	d, err := time.ParseDuration(config.AppConfig.JWTExpiresIn)
	if err != nil {
		d = time.Hour
	}
	// The platform owner is exempt from the single-session rule, but the token
	// still gets a session so logout and the session guard treat it like any
	// other sign-in.
	sid, done := beginSession(w, r, h.CP, sessionStart{identity: identity, guard: h.Sessions})
	if done {
		return
	}
	token, err := generateTenantJWT(tenantClaims{identityID: identity.ID, email: identity.Email,
		tenantID: identity.TenantID, sessionID: sid}, d)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Failed to sign token.")
		return
	}

	log.Printf("Platform activated by %s — workspace provisioning started.", identity.Email)
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": "Platform activated. Workspace provisioning has started.",
		"token":   token,
		"email":   identity.Email,
	})
}
