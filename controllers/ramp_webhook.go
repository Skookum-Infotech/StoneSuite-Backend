package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/ramp"
	"stonesuite-backend/tenancy"
)

// rampTenants is the slice of the tenant registry the webhook needs.
// tenancy.ControlPlane implements it.
type rampTenants interface {
	TenantByID(ctx context.Context, id string) (*tenancy.Tenant, error)
}

// RampWebhookOps receives Ramp's bill events. Each tenant's subscription posts to its
// own address (/api/webhooks/ramp/<tenant id>) with its own secret, so the tenant is
// known before the signature is checked against that tenant's secret. Events are
// queued, answered, then pulled, as for HubSpot (HubSpotWebhookOps).
type RampWebhookOps struct {
	svc     *ramp.Service
	tenants rampTenants
	poolFor func(context.Context, *tenancy.Tenant) (*pgxpool.Pool, error)
}

// NewRampWebhookOps builds the handler.
func NewRampWebhookOps(svc *ramp.Service, tenants rampTenants,
	poolFor func(context.Context, *tenancy.Tenant) (*pgxpool.Pool, error)) *RampWebhookOps {
	return &RampWebhookOps{svc: svc, tenants: tenants, poolFor: poolFor}
}

// Receive POST /api/webhooks/ramp/{tenant} — one event from Ramp.
//
// Ramp retries 429 and 5xx only, and waits 10 seconds for an answer, so the answer
// goes out before any work on Ramp's side. Anything a retry cannot fix (an unknown
// tenant, a bad signature) is a 4xx; only failing to store the event is a 5xx.
func (h *RampWebhookOps) Receive(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, ramp.MaxWebhookBodyBytes))
	if err != nil {
		fail(w, http.StatusRequestEntityTooLarge, "Request body too large.")
		return
	}
	pool, ok, err := h.poolForTenant(r.Context(), r.PathValue("tenant"))
	if err != nil {
		slog.ErrorContext(r.Context(), "ramp webhook: tenant not opened", "err", err)
		fail(w, http.StatusInternalServerError, "Failed to record the Ramp event.")
		return
	}
	if !ok {
		fail(w, http.StatusNotFound, "Not found.")
		return
	}
	event, err := ramp.ParseWebhook(body)
	if err != nil {
		fail(w, http.StatusBadRequest, "Unreadable event.")
		return
	}
	if event.IsVerification() {
		// Not signed for certain, and harmless: the challenge only goes back to Ramp,
		// for the subscription this tenant already made.
		answerRamp(w)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), drainTimeout)
		defer cancel()
		if err := h.svc.HandleVerification(ctx, pool, event.Challenge); err != nil {
			slog.WarnContext(ctx, "ramp webhook: verification failed", "err", err)
		}
		return
	}
	if err := h.svc.VerifyWebhook(r.Context(), pool, body, r.Header.Get(ramp.SignatureHeader)); err != nil {
		if !errors.Is(err, ramp.ErrBadSignature) {
			slog.ErrorContext(r.Context(), "ramp webhook: signature not checked", "err", err)
			fail(w, http.StatusInternalServerError, "Failed to record the Ramp event.")
			return
		}
		logSecurityEvent(r, "ramp_webhook_bad_signature")
		fail(w, http.StatusUnauthorized, "Unauthorized.")
		return
	}
	queued, err := h.svc.QueueWebhookEvent(r.Context(), pool, event)
	if err != nil {
		slog.ErrorContext(r.Context(), "ramp webhook: event not stored", "err", err)
		fail(w, http.StatusInternalServerError, "Failed to record the Ramp event.")
		return
	}
	answerRamp(w)
	if !queued {
		return // a retry, or another business's event
	}
	// Still inside the request: a machine that scales to zero may stop once none is open.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), drainTimeout)
	defer cancel()
	res, err := h.svc.DrainWebhookEvents(ctx, pool)
	if err != nil {
		// Still queued: the next event, Sync now or opening vendor bills tries again.
		slog.WarnContext(ctx, "ramp webhook: pull deferred", "type", event.Type, "err", err)
		return
	}
	slog.InfoContext(ctx, "ramp webhook pulled", "type", event.Type,
		"imported", res.Imported, "checked", res.Checked, "failed", res.Failed)
}

// answerRamp sends the whole 200 at once, so Ramp has its answer before work starts.
func answerRamp(w http.ResponseWriter) {
	answer, _ := json.Marshal(map[string]any{"success": true})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(answer)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(answer)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// poolForTenant opens an active tenant's database. ok is false when there is none.
func (h *RampWebhookOps) poolForTenant(ctx context.Context, id string) (*pgxpool.Pool, bool, error) {
	if id == "" {
		return nil, false, nil
	}
	tenant, err := h.tenants.TenantByID(ctx, id)
	if errors.Is(err, tenancy.ErrTenantNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !tenant.Servable() {
		return nil, false, nil
	}
	pool, err := h.poolFor(ctx, tenant)
	return pool, err == nil, err
}

// SetUpWebhook POST /api/tenant/integrations/ramp/webhook — (re)makes the subscription
// that tells StoneSuite about Ramp changes as they happen (integration:configure).
// Answers with the refreshed status.
func (h *RampOps) SetUpWebhook(w http.ResponseWriter, r *http.Request) {
	pool, _, ok := authIntegration(w, r, authz.ActionConfigure)
	if !ok {
		return
	}
	tenant, err := tenancy.TenantFromContext(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant not resolved.")
		return
	}
	if _, err := h.svc.SetUpWebhook(r.Context(), pool, tenant.ID); err != nil {
		rampFail(w, r, err, "Failed to set up the Ramp webhook.")
		return
	}
	st, err := h.svc.Status(r.Context(), pool)
	if err != nil {
		rampFail(w, r, err, "Failed to load Ramp status.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": st})
}

// setUpWebhookQuietly tries the webhook right after connecting. Failing leaves the
// connection working (changes then come in through Sync now) and the Ramp page shows why.
func (h *RampOps) setUpWebhookQuietly(r *http.Request, pool *pgxpool.Pool) {
	tenant, err := tenancy.TenantFromContext(r.Context())
	if err != nil {
		slog.WarnContext(r.Context(), "ramp webhook not set up: tenant not resolved", "err", err)
		return
	}
	if _, err := h.svc.SetUpWebhook(r.Context(), pool, tenant.ID); err != nil {
		slog.WarnContext(r.Context(), "ramp webhook not set up at connect", "err", err)
	}
}
