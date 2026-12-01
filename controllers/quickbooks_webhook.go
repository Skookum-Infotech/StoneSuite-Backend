package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/quickbooks"
	"stonesuite-backend/tenancy"
)

// QuickBooksWebhookPath is the public route Intuit posts data-change events to. It
// is registered outside RequireAuth: Intuit cannot carry a JWT, and the signature
// over the raw body is the only thing that authenticates a call.
//
// main.go spells this path out in its mux.Handle call rather than using this
// constant, because cmd/gen-apidocs reads the routes from the syntax tree and only
// sees literals. Keep the two in step; route_reachability_test.go catches drift.
const QuickBooksWebhookPath = "/api/webhooks/quickbooks"

// rebuildCooldown is the shortest gap between two realm-index rebuilds. A rebuild
// opens every tenant database, so an unknown realm (Intuit still sending events for
// a company that disconnected, say) must not be able to trigger one per event.
const rebuildCooldown = 15 * time.Minute

// drainTimeout bounds the pulls one webhook does after answering Intuit. Whatever
// does not finish stays queued for the next webhook or the daily tick.
const drainTimeout = 2 * time.Minute

// webhookTenants is the slice of the tenant registry the webhook needs: the realm
// index, and the tenants to rebuild it from. tenancy.ControlPlane implements it.
type webhookTenants interface {
	TenantByID(ctx context.Context, id string) (*tenancy.Tenant, error)
	ListTenants(ctx context.Context) ([]tenancy.Tenant, error)
	TenantIDForQBORealm(ctx context.Context, realmID string) (string, error)
	LinkQBORealm(ctx context.Context, realmID, tenantID, environment string) error
}

// QuickBooksWebhookOps receives Intuit's data-change notifications.
//
// Intuit posts every connected company's events to one app-level URL and names only
// the realm, so the handler maps realm to tenant through the control-plane index
// before it can touch any data. Events are written to the tenant's queue first and
// pulled afterwards: Intuit expects a prompt 200, and a machine that scales to zero
// cannot be trusted to finish work begun after the response.
type QuickBooksWebhookOps struct {
	svc           *quickbooks.Service
	verifierToken string
	tenants       webhookTenants
	poolFor       func(context.Context, *tenancy.Tenant) (*pgxpool.Pool, error)

	// mu guards lastRebuild, which rate-limits the realm-index rebuild.
	mu          sync.Mutex
	lastRebuild time.Time
	now         func() time.Time
}

// NewQuickBooksWebhookOps builds the handler. An empty verifierToken leaves the
// route answering 503, which is the right state before QBO_WEBHOOK_VERIFIER_TOKEN
// is set: Intuit retries, and the events arrive once the secret is in place.
func NewQuickBooksWebhookOps(
	svc *quickbooks.Service, verifierToken string, tenants webhookTenants,
	poolFor func(context.Context, *tenancy.Tenant) (*pgxpool.Pool, error),
) *QuickBooksWebhookOps {
	return &QuickBooksWebhookOps{
		svc: svc, verifierToken: verifierToken, tenants: tenants, poolFor: poolFor, now: time.Now,
	}
}

// Enabled reports whether the route can do anything.
func (h *QuickBooksWebhookOps) Enabled() bool {
	return h != nil && h.svc != nil && h.verifierToken != "" && h.tenants != nil && h.poolFor != nil
}

// Receive POST /api/webhooks/quickbooks — Intuit's data-change notification.
//
// The status code drives Intuit's retries, so it says only whether the events were
// safely recorded. Anything we cannot act on (a realm nobody owns, an entity this
// integration does not sync) is acknowledged with 200 rather than retried forever; a
// failure a retry could fix (our database) answers 5xx. A pull that fails after the
// events are stored does not change the answer — the queue has them, and the next
// drain or the daily sync tries again.
func (h *QuickBooksWebhookOps) Receive(w http.ResponseWriter, r *http.Request) {
	if !h.Enabled() {
		fail(w, http.StatusServiceUnavailable, "QuickBooks webhooks are not configured.")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, quickbooks.MaxWebhookBodyBytes))
	if err != nil {
		fail(w, http.StatusRequestEntityTooLarge, "Request body too large.")
		return
	}
	if err := quickbooks.VerifyWebhookSignature(h.verifierToken, body, r.Header.Get(quickbooks.SignatureHeader)); err != nil {
		logSecurityEvent(r, "qbo_webhook_bad_signature")
		fail(w, http.StatusUnauthorized, "Unauthorized.")
		return
	}
	events, err := quickbooks.ParseWebhook(body)
	if err != nil {
		// Intuit sent something we cannot read; retrying it would not help.
		slog.WarnContext(r.Context(), "quickbooks webhook: unreadable body", "err", err)
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "queued": 0})
		return
	}
	if len(events) == 0 && !bytes.Contains(body, []byte("eventNotifications")) {
		// Intuit is moving webhooks to a CloudEvents payload. A signed body that
		// is not in the format we read is acknowledged, but say so loudly: this is
		// the line to look for if events stop arriving after a format change.
		slog.WarnContext(r.Context(), "quickbooks webhook: payload is not in the eventNotifications format; nothing queued",
			"bytes", len(body))
	}

	pools, queued, status := h.queueByRealm(r.Context(), events)
	if status != http.StatusOK {
		fail(w, status, "Failed to record the QuickBooks events.")
		return
	}
	// Answer as soon as the events are safely stored, and flush so Intuit has it
	// before the pulls start. The pulls still run inside the request — a machine
	// that scales to zero cannot be trusted to finish work begun after it — but
	// their cost is no longer Intuit's to wait for.
	// An explicit Content-Length is what makes the flushed answer a complete
	// response: without it the body is chunked and the client may wait for the
	// final chunk, which only goes out when this handler returns.
	answer, _ := json.Marshal(map[string]any{"success": true, "queued": queued})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(answer)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(answer)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	// Detached from the request's context: Intuit has its answer and may well hang
	// up, which would otherwise cancel the pulls mid-flight. Bounded so a slow
	// QuickBooks cannot hold the handler open.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), drainTimeout)
	defer cancel()
	h.drain(ctx, pools)
}

// drain pulls each company's queued records. Anything it cannot finish stays
// pending for the next webhook or the daily tick, so a failure here is only logged.
func (h *QuickBooksWebhookOps) drain(ctx context.Context, pools map[string]*pgxpool.Pool) {
	for realm, pool := range pools {
		res, err := h.svc.DrainWebhookEvents(ctx, pool)
		if err != nil {
			slog.WarnContext(ctx, "quickbooks webhook: pull deferred", "realm", realm, "err", err)
			continue
		}
		slog.InfoContext(ctx, "quickbooks webhook pulled", "realm", realm,
			"received", res.Received, "imported", res.Imported, "skipped", res.Skipped, "failed", res.Failed)
	}
}

// queueByRealm groups events by company and records each company's in its own tenant
// database. It returns the pools with something to pull, how many events were
// recorded, and the status to answer with.
func (h *QuickBooksWebhookOps) queueByRealm(
	ctx context.Context, events []quickbooks.WebhookEvent,
) (map[string]*pgxpool.Pool, int, int) {
	byRealm := map[string][]quickbooks.WebhookEvent{}
	var realms []string
	for _, e := range events {
		if _, seen := byRealm[e.RealmID]; !seen {
			realms = append(realms, e.RealmID)
		}
		byRealm[e.RealmID] = append(byRealm[e.RealmID], e)
	}
	queued := 0
	pools := map[string]*pgxpool.Pool{}
	for _, realm := range realms {
		pool, ok, err := h.poolForRealm(ctx, realm)
		if err != nil {
			return nil, queued, http.StatusInternalServerError
		}
		if !ok {
			// Nobody here owns that company. Acknowledged, so Intuit stops.
			slog.InfoContext(ctx, "quickbooks webhook: unknown realm; ignored", "realm", realm)
			continue
		}
		n, err := quickbooks.QueueWebhookEvents(ctx, pool, byRealm[realm])
		if err != nil {
			slog.ErrorContext(ctx, "quickbooks webhook: queue failed", "realm", realm, "err", err)
			return nil, queued, http.StatusInternalServerError
		}
		queued += n
		pools[realm] = pool
	}
	return pools, queued, http.StatusOK
}

// poolForRealm opens the database of the tenant that owns realmID. ok is false when
// no servable tenant owns it, which is not an error.
func (h *QuickBooksWebhookOps) poolForRealm(ctx context.Context, realmID string) (*pgxpool.Pool, bool, error) {
	tenantID, err := h.tenants.TenantIDForQBORealm(ctx, realmID)
	if errors.Is(err, tenancy.ErrRealmNotLinked) {
		// Either a company that was connected before this index existed, or one
		// that is not ours. One rebuild settles both.
		if rebuilt := h.rebuildIndex(ctx); !rebuilt {
			return nil, false, nil
		}
		tenantID, err = h.tenants.TenantIDForQBORealm(ctx, realmID)
		if errors.Is(err, tenancy.ErrRealmNotLinked) {
			return nil, false, nil
		}
	}
	if err != nil {
		return nil, false, err
	}
	tenant, err := h.tenants.TenantByID(ctx, tenantID)
	if err != nil || tenant.Status != tenancy.StatusActive {
		slog.InfoContext(ctx, "quickbooks webhook: tenant unavailable; ignored", "tenant", tenantID)
		return nil, false, nil
	}
	pool, err := h.poolFor(ctx, tenant)
	if err != nil {
		return nil, false, err
	}
	return pool, true, nil
}

// rebuildIndex re-reads every tenant's QuickBooks connection into the realm index,
// at most once per rebuildCooldown. It reports whether it ran.
func (h *QuickBooksWebhookOps) rebuildIndex(ctx context.Context) bool {
	h.mu.Lock()
	now := h.now()
	tooSoon := !h.lastRebuild.IsZero() && now.Sub(h.lastRebuild) < rebuildCooldown
	if !tooSoon {
		h.lastRebuild = now
	}
	h.mu.Unlock()
	if tooSoon {
		return false
	}

	tenants, err := h.tenants.ListTenants(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "quickbooks webhook: cannot list tenants for realm rebuild", "err", err)
		return false
	}
	linked := 0
	for i := range tenants {
		t := &tenants[i]
		if t.Status != tenancy.StatusActive {
			continue
		}
		pool, err := h.poolFor(ctx, t)
		if err != nil {
			continue
		}
		var realmID, environment string
		if err := pool.QueryRow(ctx,
			`SELECT realm_id, environment FROM qbo_connection WHERE id = 1`).Scan(&realmID, &environment); err != nil {
			continue // not connected, or the table is not there yet
		}
		if err := h.tenants.LinkQBORealm(ctx, realmID, t.ID, environment); err != nil {
			slog.WarnContext(ctx, "quickbooks webhook: realm link failed", "tenant", t.ID, "err", err)
			continue
		}
		linked++
	}
	slog.InfoContext(ctx, "quickbooks realm index rebuilt", "linked", linked)
	return true
}
