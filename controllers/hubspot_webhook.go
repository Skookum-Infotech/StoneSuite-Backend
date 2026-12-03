package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/hubspot"
	"stonesuite-backend/tenancy"
)

// hubspotTenants is the slice of the tenant registry the webhook needs.
// tenancy.ControlPlane implements it.
type hubspotTenants interface {
	TenantByID(ctx context.Context, id string) (*tenancy.Tenant, error)
	TenantIDForHubSpotHub(ctx context.Context, hubID int64) (string, error)
}

// HubSpotWebhookOps receives HubSpot's contact-change notifications. HubSpot posts
// every connected account's events to one app-level URL, so the account is mapped to
// its tenant through the control plane before any tenant data is touched. Events are
// queued first and pulled afterwards, as for QuickBooks (QuickBooksWebhookOps).
type HubSpotWebhookOps struct {
	svc     *hubspot.Service
	baseURL string // this backend's public address, which HubSpot signs
	tenants hubspotTenants
	poolFor func(context.Context, *tenancy.Tenant) (*pgxpool.Pool, error)
}

// NewHubSpotWebhookOps builds the handler.
func NewHubSpotWebhookOps(
	svc *hubspot.Service, baseURL string, tenants hubspotTenants,
	poolFor func(context.Context, *tenancy.Tenant) (*pgxpool.Pool, error),
) *HubSpotWebhookOps {
	return &HubSpotWebhookOps{svc: svc, baseURL: strings.TrimRight(baseURL, "/"), tenants: tenants, poolFor: poolFor}
}

// Receive POST /api/webhooks/hubspot — HubSpot's contact-change notification.
//
// HubSpot retries anything but a 2xx for a day, so whatever a retry cannot fix (an
// account nobody here owns, an unreadable body) is acknowledged; only a failure to
// store the events answers 5xx.
func (h *HubSpotWebhookOps) Receive(w http.ResponseWriter, r *http.Request) {
	if !h.svc.WebhookEnabled() {
		fail(w, http.StatusServiceUnavailable, "HubSpot is not configured on this server.")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, hubspot.MaxWebhookBodyBytes))
	if err != nil {
		fail(w, http.StatusRequestEntityTooLarge, "Request body too large.")
		return
	}
	// The signed URL is the configured public address, or the host that was called
	// when a tunnel or custom domain sits in front.
	uri := r.URL.RequestURI()
	if err := h.svc.VerifyWebhook(r.Method, []string{h.baseURL + uri, "https://" + r.Host + uri}, body,
		r.Header.Get(hubspot.TimestampHeader), r.Header.Get(hubspot.SignatureHeader)); err != nil {
		logSecurityEvent(r, "hubspot_webhook_bad_signature")
		fail(w, http.StatusUnauthorized, "Unauthorized.")
		return
	}
	events, err := hubspot.ParseWebhook(body)
	if err != nil {
		slog.WarnContext(r.Context(), "hubspot webhook: unreadable body", "err", err)
	}
	pools, queued, err := h.queue(r.Context(), events)
	if err != nil {
		slog.ErrorContext(r.Context(), "hubspot webhook: events not stored", "err", err)
		fail(w, http.StatusInternalServerError, "Failed to record the HubSpot events.")
		return
	}
	// HubSpot waits five seconds at most, so it gets its whole answer (hence the
	// Content-Length) before the pulls start. They still run inside the request: a
	// machine that scales to zero may stop once no request is open.
	answer, _ := json.Marshal(map[string]any{"success": true, "queued": queued})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(answer)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(answer)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), drainTimeout)
	defer cancel()
	for hub, pool := range pools {
		res, err := h.svc.DrainWebhookEvents(ctx, pool)
		if err != nil {
			// Still queued: the next sync or the daily tick tries again.
			slog.WarnContext(ctx, "hubspot webhook: pull deferred", "hub", hub, "err", err)
			continue
		}
		slog.InfoContext(ctx, "hubspot webhook pulled", "hub", hub,
			"received", res.Received, "skipped", res.Skipped, "failed", res.Failed)
	}
}

// queue stores each account's events in its tenant's database and returns the
// databases with something to pull.
func (h *HubSpotWebhookOps) queue(ctx context.Context, events []hubspot.WebhookEvent) (map[string]*pgxpool.Pool, int, error) {
	byHub := map[string][]hubspot.WebhookEvent{}
	for _, e := range events {
		byHub[e.HubID] = append(byHub[e.HubID], e)
	}
	pools, queued := map[string]*pgxpool.Pool{}, 0
	for hub, list := range byHub {
		pool, ok, err := h.poolForHub(ctx, hub)
		if err != nil {
			return nil, queued, err
		}
		if !ok {
			slog.InfoContext(ctx, "hubspot webhook: no tenant for this account; ignored", "hub", hub)
			continue
		}
		n, err := hubspot.QueueWebhookEvents(ctx, pool, list)
		if err != nil {
			return nil, queued, err
		}
		queued += n
		if n > 0 {
			pools[hub] = pool
		}
	}
	return pools, queued, nil
}

// poolForHub opens the database of the tenant that owns a HubSpot account. ok is
// false when no active tenant does, which is not an error.
func (h *HubSpotWebhookOps) poolForHub(ctx context.Context, hub string) (pool *pgxpool.Pool, ok bool, err error) {
	hubID, err := strconv.ParseInt(hub, 10, 64)
	if err != nil {
		return nil, false, nil //nolint:nilerr // not an id HubSpot could have given us
	}
	tenantID, err := h.tenants.TenantIDForHubSpotHub(ctx, hubID)
	if errors.Is(err, tenancy.ErrHubNotLinked) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	tenant, err := h.tenants.TenantByID(ctx, tenantID)
	if errors.Is(err, tenancy.ErrTenantNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if tenant.Status != tenancy.StatusActive {
		return nil, false, nil
	}
	pool, err = h.poolFor(ctx, tenant)
	return pool, err == nil, err
}
