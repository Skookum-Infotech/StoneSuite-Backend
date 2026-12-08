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
	"stonesuite-backend/stripe"
	"stonesuite-backend/tenancy"
)

// payLinkTimeout bounds making a link while an invoice is being sent.
const payLinkTimeout = 8 * time.Second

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

// addPayLink gives an invoice about to be emailed its pay link. Best effort: the
// invoice goes out whether or not Stripe answers.
func (h *DocumentOps) addPayLink(ctx context.Context, pool *pgxpool.Pool, workflowKey, recordID string, doc *docpdf.PrintableDoc) {
	if h.payLinks == nil || workflowKey != "invoice" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, payLinkTimeout)
	defer cancel()
	url, err := h.payLinks.SendURL(ctx, pool, recordID)
	if err != nil {
		slog.WarnContext(ctx, "stripe: invoice emailed without a pay link", "invoice", recordID, "err", err)
		return
	}
	if url != "" {
		doc.PayURL = url
	}
}

// linkOnSend makes the link for an invoice that has just been sent. Best effort: the
// invoice is sent whether or not Stripe answers, and the background sync retries.
func (h *InvoiceOps) linkOnSend(ctx context.Context, pool *pgxpool.Pool, invoiceUUID, statusCode string) {
	if h.payLinks == nil || statusCode != "SENT" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, payLinkTimeout)
	defer cancel()
	if _, err := h.payLinks.SyncInvoice(ctx, pool, invoiceUUID); err != nil {
		slog.WarnContext(ctx, "stripe: pay link not made at send", "invoice", invoiceUUID, "err", err)
	}
}

// writePayLink answers with the invoice's pay-online address, "" when there is none.
// enabled says whether this tenant takes online payments at all.
func (h *InvoiceOps) writePayLink(w http.ResponseWriter, r *http.Request, pool *pgxpool.Pool, invoiceUUID string) {
	tenant, err := tenancy.TenantFromContext(r.Context())
	if err != nil {
		fail(w, http.StatusInternalServerError, "Tenant not resolved.")
		return
	}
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
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "enabled": st.Ready, "url": url})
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

// CreatePayLink POST /api/tenant/invoices/{uuid}/pay-link — for an invoice sent before
// Stripe was connected, or whose link could not be made then.
func (h *InvoiceOps) CreatePayLink(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("uuid")
	pool, _, _, ok := h.authInvoiceByUUID(w, r, id, authz.ActionUpdate)
	if !ok {
		return
	}
	if _, err := h.payLinks.SyncInvoice(r.Context(), pool, id); err != nil {
		stripeFail(w, r, err, "Failed to create the payment link.")
		return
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
	url, err := stripe.PayURL(r.Context(), pool, id)
	if err != nil {
		portalFail(w, err, "Failed to load the payment link.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "url": url})
}
