package controllers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/authz"
	"stonesuite-backend/docpdf"
	"stonesuite-backend/invoice"
	"stonesuite-backend/payonline"
	"stonesuite-backend/square"
	"stonesuite-backend/stripe"
	"stonesuite-backend/tenancy"
)

// payLinkTimeout bounds making a link while an invoice is being sent.
const payLinkTimeout = 8 * time.Second

// Providers a pay link can come from. A tenant may have both connected, and then,
// unless Sync options picks one, the invoice carries one link from each for the payer
// to choose between.
const (
	payProviderStripe = payonline.ProviderStripe
	payProviderSquare = payonline.ProviderSquare
)

// payProviderLink is one provider's answer for an invoice.
type payProviderLink struct {
	Provider string `json:"provider"`
	// Enabled: the tenant takes online payments through this provider and Sync options
	// lets invoices carry its link.
	Enabled bool `json:"enabled"`
	// URL is "" when this invoice has no link from the provider.
	URL string `json:"url"`
}

// WithPayLinker returns h set to make an invoice's pay-online link the moment it is
// sent, so the customer's email already has one, and to answer for it on the invoice.
func (h *InvoiceOps) WithPayLinker(svc *stripe.Service) *InvoiceOps {
	h.payLinks = svc
	return h
}

// WithPayLinker returns h set to put an invoice's pay-online link in the email that
// sends it.
func (h *DocumentOps) WithPayLinker(svc *stripe.Service) *DocumentOps {
	h.payLinks = svc
	return h
}

// WithSquarePayLinker returns h set to make an invoice's Square pay link beside the
// Stripe one.
func (h *InvoiceOps) WithSquarePayLinker(svc *square.Service) *InvoiceOps {
	h.squareLinks = svc
	return h
}

// WithSquarePayLinker returns h set to put an invoice's Square pay link in the email
// that sends it, beside the Stripe one.
func (h *DocumentOps) WithSquarePayLinker(svc *square.Service) *DocumentOps {
	h.squareLinks = svc
	return h
}

// WithPayLinkers returns h set to make an invoice's missing pay links when its
// customer opens it in the portal.
func (h *PortalDocumentOps) WithPayLinkers(st *stripe.Service, sq *square.Service) *PortalDocumentOps {
	h.payLinks, h.squareLinks = st, sq
	return h
}

// ensureLinks brings the invoice's links up to date before its customer sees them, so
// an invoice issued before a provider was connected still offers that provider. Each
// provider makes a link only when it is ready, chosen on Sync options and the invoice
// is owed; best effort, so the customer still sees whatever links exist.
func (h *PortalDocumentOps) ensureLinks(ctx context.Context, pool *pgxpool.Pool, invoiceUUID string) {
	ctx, cancel := context.WithTimeout(ctx, payLinkTimeout)
	defer cancel()
	if h.payLinks != nil {
		if _, err := h.payLinks.SyncInvoice(ctx, pool, invoiceUUID); err != nil {
			slog.WarnContext(ctx, "stripe: pay link not made for portal", "invoice", invoiceUUID, "err", err)
		}
	}
	if h.squareLinks != nil {
		if _, err := h.squareLinks.SyncInvoice(ctx, pool, invoiceUUID); err != nil {
			slog.WarnContext(ctx, "square: pay link not made for portal", "invoice", invoiceUUID, "err", err)
		}
	}
}

// addPayLink gives an invoice about to be emailed its pay links, one per connected
// provider. Best effort: the invoice goes out whether or not a provider answers.
func (h *DocumentOps) addPayLink(ctx context.Context, pool *pgxpool.Pool, workflowKey, recordID string, doc *docpdf.PrintableDoc) {
	if workflowKey != "invoice" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, payLinkTimeout)
	defer cancel()
	if h.payLinks != nil {
		url, err := h.payLinks.SendURL(ctx, pool, recordID)
		if err != nil {
			slog.WarnContext(ctx, "stripe: invoice emailed without a pay link", "invoice", recordID, "err", err)
		} else if url != "" {
			doc.PayURL = url
		}
	}
	if h.squareLinks != nil {
		url, err := h.squareLinks.SendURL(ctx, pool, recordID)
		if err != nil {
			slog.WarnContext(ctx, "square: invoice emailed without a pay link", "invoice", recordID, "err", err)
		} else if url != "" {
			doc.SquareURL = url
		}
	}
}

// linkOnSend makes the links for an invoice that has just been sent. Best effort: the
// invoice is sent whether or not a provider answers, and the background sync retries.
func (h *InvoiceOps) linkOnSend(ctx context.Context, pool *pgxpool.Pool, invoiceUUID, statusCode string) {
	if statusCode != "SENT" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, payLinkTimeout)
	defer cancel()
	if h.payLinks != nil {
		if _, err := h.payLinks.SyncInvoice(ctx, pool, invoiceUUID); err != nil {
			slog.WarnContext(ctx, "stripe: pay link not made at send", "invoice", invoiceUUID, "err", err)
		}
	}
	if h.squareLinks != nil {
		if _, err := h.squareLinks.SyncInvoice(ctx, pool, invoiceUUID); err != nil {
			slog.WarnContext(ctx, "square: pay link not made at send", "invoice", invoiceUUID, "err", err)
		}
	}
}

// writePayLink answers with the invoice's pay-online address from each provider.
// enabled and url are Stripe's, kept for older clients; providers lists every one wired
// in, with enabled saying whether the tenant takes payments through it at all.
func (h *InvoiceOps) writePayLink(w http.ResponseWriter, r *http.Request, pool *pgxpool.Pool, invoiceUUID string) {
	tenant, err := tenancy.TenantFromContext(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant not resolved.")
		return
	}
	setting, err := payonline.LoadSetting(r.Context(), pool)
	if err != nil {
		slog.ErrorContext(r.Context(), "pay link setting load failed", "err", err)
		fail(w, http.StatusInternalServerError, "Failed to load the payment link.")
		return
	}
	providers := []payProviderLink{}
	resp := map[string]any{"success": true, "enabled": false, "url": ""}
	if h.payLinks != nil {
		st, err := h.payLinks.Status(r.Context(), pool, tenant.ID)
		if err != nil {
			stripeFail(w, r, err, "Failed to load the payment link.")
			return
		}
		url, err := stripe.PayURL(r.Context(), pool, invoiceUUID)
		if err != nil {
			stripeFail(w, r, err, "Failed to load the payment link.")
			return
		}
		enabled := st.Ready && payonline.Allows(setting.Choice, payProviderStripe)
		providers = append(providers, payProviderLink{Provider: payProviderStripe, Enabled: enabled, URL: url})
		resp["enabled"], resp["url"] = enabled, url
	}
	if h.squareLinks != nil {
		st, err := h.squareLinks.Status(r.Context(), pool, tenant.ID)
		if err != nil {
			squareFail(w, r, err, "Failed to load the payment link.")
			return
		}
		url, err := square.PayURL(r.Context(), pool, invoiceUUID)
		if err != nil {
			squareFail(w, r, err, "Failed to load the payment link.")
			return
		}
		enabled := st.Ready && payonline.Allows(setting.Choice, payProviderSquare)
		providers = append(providers, payProviderLink{Provider: payProviderSquare, Enabled: enabled, URL: url})
	}
	resp["providers"] = providers
	writeJSON(w, http.StatusOK, resp)
}

// PayLink GET /api/tenant/invoices/{uuid}/pay-link
func (h *InvoiceOps) PayLink(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("uuid")
	pool, _, _, ok := h.authInvoiceByUUID(w, r, id, authz.ActionRead)
	if !ok {
		return
	}
	h.writePayLink(w, r, pool, id)
}

// CreatePayLink POST /api/tenant/invoices/{uuid}/pay-link[?provider=stripe|square] — for
// an invoice sent before the provider was connected, or whose link could not be made
// then. Without a provider every connected one is brought up to date.
func (h *InvoiceOps) CreatePayLink(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("uuid")
	pool, _, _, ok := h.authInvoiceByUUID(w, r, id, authz.ActionUpdate)
	if !ok {
		return
	}
	provider := r.URL.Query().Get("provider")
	if provider != "" && provider != payProviderStripe && provider != payProviderSquare {
		fail(w, http.StatusBadRequest, "Unknown payment provider.")
		return
	}
	if h.payLinks != nil && (provider == "" || provider == payProviderStripe) {
		if _, err := h.payLinks.SyncInvoice(r.Context(), pool, id); err != nil {
			stripeFail(w, r, err, "Failed to create the payment link.")
			return
		}
	}
	if h.squareLinks != nil && (provider == "" || provider == payProviderSquare) {
		if _, err := h.squareLinks.SyncInvoice(r.Context(), pool, id); err != nil {
			squareFail(w, r, err, "Failed to create the payment link.")
			return
		}
	}
	h.writePayLink(w, r, pool, id)
}

// InvoicePayLink GET /api/portal/invoices/{uuid}/pay-link
func (h *PortalDocumentOps) InvoicePayLink(w http.ResponseWriter, r *http.Request) {
	pool, sess, ok := portalSession(w, r)
	if !ok {
		return
	}
	id := r.PathValue("uuid")
	// The ownership check: another customer's invoice is "not found".
	_, err := invoice.PortalGet(r.Context(), pool, sess.CustomerID, id)
	if errors.Is(err, invoice.ErrNotFound) {
		fail(w, http.StatusNotFound, "Invoice not found.")
		return
	}
	if err != nil {
		portalFail(w, err, "Failed to load invoice.")
		return
	}
	h.ensureLinks(r.Context(), pool, id)
	links := []payProviderLink{}
	stripeURL, err := stripe.PayURL(r.Context(), pool, id)
	if err != nil {
		portalFail(w, err, "Failed to load the payment link.")
		return
	}
	if stripeURL != "" {
		links = append(links, payProviderLink{Provider: payProviderStripe, Enabled: true, URL: stripeURL})
	}
	squareURL, err := square.PayURL(r.Context(), pool, id)
	if err != nil {
		portalFail(w, err, "Failed to load the payment link.")
		return
	}
	if squareURL != "" {
		links = append(links, payProviderLink{Provider: payProviderSquare, Enabled: true, URL: squareURL})
	}
	// url stays Stripe's for older clients; links lists every provider with a link.
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "url": stripeURL, "links": links})
}
