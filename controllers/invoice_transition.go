package controllers

import (
	"encoding/json"
	"net/http"

	"stonesuite-backend/authz"
	"stonesuite-backend/invoice"
	"stonesuite-backend/payment"
)

type invTransitionRequest struct {
	ToStatusCode string `json:"toStatusCode"`
}

func (h *InvoiceOps) Transition(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("uuid")
	pool, identityID, _, ok := h.authInvoiceByUUID(w, r, id, authz.ActionTransition)
	if !ok {
		return
	}
	var req invTransitionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ToStatusCode == "" {
		fail(w, http.StatusBadRequest, "toStatusCode is required.")
		return
	}
	empID := resolveEmployeeID(r, identityID)
	inv, err := invoice.Transition(auditCtx(r, ""), pool, id, req.ToStatusCode, empID)
	if err != nil {
		invoiceFail(w, err, "Failed to transition invoice.")
		return
	}
	h.linkOnSend(r.Context(), pool, id, inv.StatusCode)
	notifyCustomerStatus(r.Context(), h.cp, identityID, inv.Customer.ID, custResInvoice, inv.StatusCode, custDisplayInvoice, inv.Number, inv.GrandTotal, id)
	h.notifyInvoiceChanged(pool)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "invoice": inv})
}

type recordPaymentRequest struct {
	Amount float64 `json:"amount"`
}

// RecordPayment is the legacy quick-pay endpoint (spec AD-5): it now delegates
// to payment.QuickPay, which creates a Payment + one payment_application
// under the hood, instead of writing invoice_amount_paid directly. Path,
// request, and response shape are unchanged for API compatibility. An optional
// Idempotency-Key header makes a retry return the recorded result, not a duplicate.
func (h *InvoiceOps) RecordPayment(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("uuid")
	pool, identityID, _, ok := h.authInvoiceByUUID(w, r, id, authz.ActionUpdate)
	if !ok {
		return
	}
	var req recordPaymentRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Amount <= 0 {
		fail(w, http.StatusBadRequest, "amount is required and must be positive.")
		return
	}
	key, ok := idempotencyKeyFromRequest(w, r)
	if !ok {
		return
	}
	if key != "" {
		key = callerIdempotencyKey(identityID, key)
	}
	empID := resolveEmployeeID(r, identityID)
	inv, err := payment.QuickPay(auditCtx(r, ""), pool, id, req.Amount, key, empID)
	if err != nil {
		invoiceFail(w, err, "Failed to record payment.")
		return
	}
	if inv.StatusCode == invoiceStatusPart || inv.StatusCode == invoiceStatusPaid {
		notifyCustomerStatus(r.Context(), h.cp, identityID, inv.Customer.ID, custResInvoice, inv.StatusCode, custDisplayInvoice, inv.Number, inv.GrandTotal, id)
	}
	h.notifyInvoiceChanged(pool) // the quick-pay created a payment too
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "invoice": inv})
}
