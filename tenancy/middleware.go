package tenancy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"
	"stonesuite-backend/middleware"
	"stonesuite-backend/models"
)

type ctxKey string

const (
	tenantCtxKey     ctxKey = "tenant"
	tenantPoolCtxKey ctxKey = "tenantPool"
)

// Resolver wires the control plane and pool router into HTTP middleware.
type Resolver struct {
	cp       *ControlPlane
	router   *Router
	gate     *MigrationGate
	sessions *SessionGuard
}

// NewResolver builds a Resolver from a control plane and router.
func NewResolver(cp *ControlPlane, router *Router) *Resolver {
	return &Resolver{cp: cp, router: router}
}

// WithMigrationGate makes the resolver answer 503 for tenants still being
// migrated at boot. Returns the resolver for chaining.
func (rs *Resolver) WithMigrationGate(g *MigrationGate) *Resolver {
	rs.gate = g
	return rs
}

// rejectIfMigrating writes a 503 and returns true while the tenant is gated.
func (rs *Resolver) rejectIfMigrating(w http.ResponseWriter, tenantID string) bool {
	return rejectIfMigrating(w, rs.gate, tenantID)
}

// Middleware resolves the authenticated request's tenant and attaches the
// tenant + its connection pool to the context. It MUST run after RequireAuth
// (which populates the tenant id from the JWT).
func (rs *Resolver) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		payload, err := middleware.GetUserFromContext(r.Context())
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "Authentication required.")
			return
		}
		if payload.TenantID == "" {
			writeErr(w, http.StatusForbidden, "Token is not scoped to a tenant.")
			return
		}
		if !rs.sessions.check(w, r, payload) {
			return
		}

		tenant, err := rs.cp.TenantByID(r.Context(), payload.TenantID)
		if errors.Is(err, ErrTenantNotFound) {
			writeErr(w, http.StatusForbidden, "Tenant not found.")
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "Failed to resolve tenant.")
			return
		}

		if rs.rejectIfMigrating(w, tenant.ID) {
			return
		}
		if !tenant.Servable() {
			writeUnservable(w, tenant)
			return
		}

		pool, err := rs.router.PoolFor(r.Context(), tenant)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "Failed to connect to tenant database.")
			return
		}

		ctx := context.WithValue(r.Context(), tenantCtxKey, tenant)
		ctx = context.WithValue(ctx, tenantPoolCtxKey, pool)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ContextWithTenant attaches a tenant and its pool the way Middleware does, for a
// request that identifies its tenant another way (a signed webhook).
func ContextWithTenant(ctx context.Context, tenant *Tenant, pool *pgxpool.Pool) context.Context {
	return context.WithValue(context.WithValue(ctx, tenantCtxKey, tenant), tenantPoolCtxKey, pool)
}

// TenantFromContext returns the resolved tenant for the request.
func TenantFromContext(ctx context.Context) (*Tenant, error) {
	t, ok := ctx.Value(tenantCtxKey).(*Tenant)
	if !ok || t == nil {
		return nil, errors.New("no tenant in context")
	}
	return t, nil
}

// PoolFromContext returns the resolved tenant database pool for the request.
func PoolFromContext(ctx context.Context) (*pgxpool.Pool, error) {
	p, ok := ctx.Value(tenantPoolCtxKey).(*pgxpool.Pool)
	if !ok || p == nil {
		return nil, errors.New("no tenant pool in context")
	}
	return p, nil
}

func tenantUnservableMessage(t *Tenant) string {
	switch {
	case t.Status == StatusSuspended:
		return "This workspace is suspended. Please contact your account administrator."
	case t.Status == StatusDeleted:
		return "This workspace has been deleted."
	case t.Status == StatusRejected:
		return "This onboarding application was not approved."
	case t.Status == StatusInvited, t.Status == StatusSubmitted:
		return "This workspace has not been activated yet."
	case t.MigrationStatus == MigrationFailed:
		return "This workspace is temporarily unavailable (maintenance)."
	case t.Status == StatusProvisioning, t.DBName == "", t.MigrationStatus != MigrationOK:
		// Provisioning, active-but-not-yet-provisioned (no DB), or active
		// with a DB but migration_status stuck short of "ok" (e.g. an
		// interrupted first migration run) — same user-facing message
		// since the caller can't tell these apart.
		return "Your workspace is still being set up. Please try again shortly."
	default:
		return "This workspace is not available."
	}
}

// writeUnservable refuses a request for a tenant that cannot be served. The
// body carries a machine-readable code so the web app can end the session and
// explain why, instead of leaving a signed-in user on a page whose every
// request fails.
func writeUnservable(w http.ResponseWriter, t *Tenant) {
	code, msg := UnservableReason(t)
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(models.APIResponse{Success: false, Message: msg, Code: code})
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(models.APIResponse{Success: false, Message: msg})
}
