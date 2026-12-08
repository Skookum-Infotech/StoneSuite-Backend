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

	"stonesuite-backend/invoice"
	"stonesuite-backend/stripe"
	"stonesuite-backend/tenancy"
)

// stripeTenants is the slice of the tenant registry the webhook needs.
// tenancy.ControlPlane implements it.
type stripeTenants interface {
	TenantByID(ctx context.Context, id string) (*tenancy.Tenant, error)
}

// StripeWebhookOps receives payment events. Each tenant's Stripe account posts to its
// own address (/api/webhooks/stripe/<tenant id>), so the tenant is known before the
// signature is checked against that tenant's signing secret.
type StripeWebhookOps struct {
	svc     *stripe.Service
	cp      *tenancy.ControlPlane
	tenants stripeTenants
	poolFor func(context.Context, *tenancy.Tenant) (*pgxpool.Pool, error)
	// changed tells other integrations a payment was recorded.
	changed func(pool *pgxpool.Pool)
}

// NewStripeWebhookOps builds the handler. cp may be nil (no customer email is sent);
// changed may be nil.
func NewStripeWebhookOps(svc *stripe.Service, cp *tenancy.ControlPlane, tenants stripeTenants,
	poolFor func(context.Context, *tenancy.Tenant) (*pgxpool.Pool, error), changed func(*pgxpool.Pool)) *StripeWebhookOps {
	return &StripeWebhookOps{svc: svc, cp: cp, tenants: tenants, poolFor: poolFor, changed: changed}
}

// Receive POST /api/webhooks/stripe/{tenant} — one event from the tenant's Stripe.
//
// Stripe redelivers anything but a 2xx, so a payment that could not be stored is a 5xx
// and recording is idempotent on the payment intent.
func (h *StripeWebhookOps) Receive(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, stripe.MaxWebhookBodyBytes))
	if err != nil {
		fail(w, http.StatusRequestEntityTooLarge, "Request body too large.")
		return
	}
	tenant, pool, err := h.tenantFor(r.Context(), r.PathValue("tenant"))
	if err != nil {
		slog.ErrorContext(r.Context(), "stripe webhook: tenant not opened", "err", err)
		fail(w, http.StatusInternalServerError, "Failed to record the event.")
		return
	}
	if pool == nil {
		fail(w, http.StatusNotFound, "Not found.")
		return
	}
	switch err := h.svc.VerifyWebhook(r.Context(), pool, body, r.Header.Get(stripe.SignatureHeader)); {
	case errors.Is(err, stripe.ErrNotConnected):
		fail(w, http.StatusNotFound, "Not found.")
		return
	case errors.Is(err, stripe.ErrBadSignature):
		logSecurityEvent(r, "stripe_webhook_bad_signature")
		fail(w, http.StatusUnauthorized, "Unauthorized.")
		return
	case err != nil:
		slog.ErrorContext(r.Context(), "stripe webhook: signature not checked", "err", err)
		fail(w, http.StatusInternalServerError, "Failed to record the event.")
		return
	}
	event, err := stripe.ParseEvent(body)
	if err != nil {
		fail(w, http.StatusBadRequest, "Unreadable event.")
		return
	}
	receipt, err := h.svc.HandleEvent(auditCtx(r, ""), pool, event)
	if err != nil {
		slog.ErrorContext(r.Context(), "stripe webhook: event not recorded", "type", event.Type, "err", err)
		fail(w, http.StatusInternalServerError, "Failed to record the event.")
		return
	}
	answerStripe(w)
	if receipt.InvoiceID == "" {
		return
	}
	// Still inside the request: a machine that scales to zero may stop once none is open.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), drainTimeout)
	defer cancel()
	h.followUp(tenancy.ContextWithTenant(ctx, tenant, pool), pool, receipt)
}

// followUp does what a payment recorded by hand would: make the next link (for any
// balance left), tell the customer, and pass the payment on to other integrations.
func (h *StripeWebhookOps) followUp(ctx context.Context, pool *pgxpool.Pool, receipt stripe.Receipt) {
	if _, err := h.svc.SyncInvoice(ctx, pool, receipt.InvoiceID); err != nil {
		slog.WarnContext(ctx, "stripe webhook: link not updated", "invoice", receipt.InvoiceID, "err", err)
	}
	if !receipt.Recorded {
		return
	}
	if h.changed != nil {
		h.changed(pool)
	}
	if h.cp == nil {
		return
	}
	inv, err := invoice.Get(ctx, pool, receipt.InvoiceID)
	if err != nil {
		slog.WarnContext(ctx, "stripe webhook: customer not told", "invoice", receipt.InvoiceID, "err", err)
		return
	}
	if inv.StatusCode == invoiceStatusPart || inv.StatusCode == invoiceStatusPaid {
		notifyCustomerStatus(ctx, h.cp, "", receipt.CustomerID, custResInvoice, inv.StatusCode,
			custDisplayInvoice, inv.Number, inv.GrandTotal, receipt.InvoiceID)
	}
}

// answerStripe sends the whole 200 at once, so Stripe has its answer before the
// follow-up work starts.
func answerStripe(w http.ResponseWriter) {
	answer, _ := json.Marshal(map[string]any{"success": true})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(answer)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(answer)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// tenantFor opens an active tenant's database. A nil pool means there is none.
func (h *StripeWebhookOps) tenantFor(ctx context.Context, id string) (*tenancy.Tenant, *pgxpool.Pool, error) {
	if id == "" {
		return nil, nil, nil
	}
	tenant, err := h.tenants.TenantByID(ctx, id)
	if errors.Is(err, tenancy.ErrTenantNotFound) {
		return nil, nil, nil
	}
	if err != nil || !tenant.Servable() {
		return nil, nil, err
	}
	pool, err := h.poolFor(ctx, tenant)
	if err != nil {
		return nil, nil, err
	}
	return tenant, pool, nil
}
