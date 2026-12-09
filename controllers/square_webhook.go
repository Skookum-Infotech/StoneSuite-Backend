package controllers

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/invoice"
	"stonesuite-backend/square"
	"stonesuite-backend/tenancy"
)

// SquareWebhookOps receives payment events. Each tenant's Square account posts to its
// own address (/api/webhooks/square/<tenant id>), so the tenant is known before the
// signature is checked against that tenant's signature key.
type SquareWebhookOps struct {
	svc     *square.Service
	cp      *tenancy.ControlPlane
	tenants stripeTenants
	poolFor func(context.Context, *tenancy.Tenant) (*pgxpool.Pool, error)
	// changed tells other integrations a payment was recorded.
	changed func(pool *pgxpool.Pool)
}

// NewSquareWebhookOps builds the handler. cp may be nil (no customer email is sent);
// changed may be nil.
func NewSquareWebhookOps(svc *square.Service, cp *tenancy.ControlPlane, tenants stripeTenants,
	poolFor func(context.Context, *tenancy.Tenant) (*pgxpool.Pool, error), changed func(*pgxpool.Pool)) *SquareWebhookOps {
	return &SquareWebhookOps{svc: svc, cp: cp, tenants: tenants, poolFor: poolFor, changed: changed}
}

// webhookRequestURL is the address this delivery was sent to, as the proxy in front of the
// server saw it. Square signs the address it posted to, so a webhook registered by
// hand (a tunnel in development) is verified against this one.
func webhookRequestURL(r *http.Request) string {
	scheme := r.Header.Get("X-Forwarded-Proto")
	if scheme == "" {
		scheme = "http"
		if r.TLS != nil {
			scheme = "https"
		}
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	// Only the first of a comma separated list is the client-facing one.
	scheme, _, _ = strings.Cut(scheme, ",")
	host, _, _ = strings.Cut(host, ",")
	return strings.TrimSpace(scheme) + "://" + strings.TrimSpace(host) + r.URL.Path
}

// Receive POST /api/webhooks/square/{tenant} — one event from the tenant's Square.
//
// Square redelivers anything but a 2xx, so a payment that could not be stored is a 5xx
// and recording is idempotent on the Square payment id.
func (h *SquareWebhookOps) Receive(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, square.MaxWebhookBodyBytes))
	if err != nil {
		fail(w, http.StatusRequestEntityTooLarge, "Request body too large.")
		return
	}
	tenant, pool, err := h.tenantFor(r.Context(), r.PathValue("tenant"))
	if err != nil {
		slog.ErrorContext(r.Context(), "square webhook: tenant not opened", "err", err)
		fail(w, http.StatusInternalServerError, "Failed to record the event.")
		return
	}
	if pool == nil {
		fail(w, http.StatusNotFound, "Not found.")
		return
	}
	switch err := h.svc.VerifyWebhook(r.Context(), pool, body, r.Header.Get(square.SignatureHeader), webhookRequestURL(r)); {
	case errors.Is(err, square.ErrNotConnected):
		fail(w, http.StatusNotFound, "Not found.")
		return
	case errors.Is(err, square.ErrBadSignature):
		logSecurityEvent(r, "square_webhook_bad_signature")
		fail(w, http.StatusUnauthorized, "Unauthorized.")
		return
	case err != nil:
		slog.ErrorContext(r.Context(), "square webhook: signature not checked", "err", err)
		fail(w, http.StatusInternalServerError, "Failed to record the event.")
		return
	}
	event, err := square.ParseEvent(body)
	if err != nil {
		fail(w, http.StatusBadRequest, "Unreadable event.")
		return
	}
	receipt, err := h.svc.HandleEvent(auditCtx(r, ""), pool, event)
	if err != nil {
		slog.ErrorContext(r.Context(), "square webhook: event not recorded", "type", event.Type, "err", err)
		fail(w, http.StatusInternalServerError, "Failed to record the event.")
		return
	}
	answerStripe(w) // the same plain 200, sent at once
	if receipt.InvoiceID == "" {
		return
	}
	// Still inside the request: a machine that scales to zero may stop once none is open.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), drainTimeout)
	defer cancel()
	h.followUp(tenancy.ContextWithTenant(ctx, tenant, pool), pool, receipt)
}

// followUp does what a payment recorded by hand would: take the paid link down (or make
// the next one for any balance left), tell the customer, and pass the payment on to
// other integrations, which also retires the invoice's other providers' links.
func (h *SquareWebhookOps) followUp(ctx context.Context, pool *pgxpool.Pool, receipt square.Receipt) {
	if _, err := h.svc.SyncInvoice(ctx, pool, receipt.InvoiceID); err != nil {
		slog.WarnContext(ctx, "square webhook: link not updated", "invoice", receipt.InvoiceID, "err", err)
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
		slog.WarnContext(ctx, "square webhook: customer not told", "invoice", receipt.InvoiceID, "err", err)
		return
	}
	if inv.StatusCode == invoiceStatusPart || inv.StatusCode == invoiceStatusPaid {
		notifyCustomerStatus(ctx, h.cp, "", receipt.CustomerID, custResInvoice, inv.StatusCode,
			custDisplayInvoice, inv.Number, inv.GrandTotal, receipt.InvoiceID)
	}
}

// tenantFor opens an active tenant's database. A nil pool means there is none.
func (h *SquareWebhookOps) tenantFor(ctx context.Context, id string) (*tenancy.Tenant, *pgxpool.Pool, error) {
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
