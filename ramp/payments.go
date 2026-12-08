package ramp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"stonesuite-backend/vendorbill"
	"stonesuite-backend/vendorpayment"
)

// followPayment mirrors Ramp's payment as a StoneSuite vendor payment: Payment
// Initiated while Ramp moves the money, Paid once it has gone.
func (a *api) followPayment(ctx context.Context, conn connection, link *billLink, bill *vendorbill.VendorBill, rb rampBill, state string) error {
	switch state {
	case statePayError:
		a.warn(ctx, link, "Ramp could not pay "+bill.Number+". See the bill in Ramp.")
		return a.cancelPayment(ctx, conn, link, "the Ramp payment failed")
	case stateApproved:
		if rb.Payment == nil {
			return a.cancelPayment(ctx, conn, link, "Ramp cancelled the payment")
		}
		return nil
	case statePaying, statePaid:
	default:
		return nil
	}
	existing, err := a.livePayment(ctx, link.PaymentID)
	if err != nil {
		return err
	}
	if existing != nil {
		if state != statePaid || existing.StatusCode == vendorpayment.PaidStatusCode {
			return nil
		}
		return a.completePayment(ctx, conn, link, existing.ID, bill.Number)
	}
	// A payment somebody voided here stays voided while Ramp is still moving the money.
	if state == statePaying && link.PaymentID != "" {
		return nil
	}
	if !vendorbill.PayableStatuses[bill.StatusCode] {
		if bill.StatusCode == "DRFT" || bill.StatusCode == "PAPV" {
			a.warn(ctx, link, "Ramp is paying "+bill.Number+" but it is not approved in StoneSuite.")
		}
		return nil
	}
	amount := paymentAmount(rb.Amount.value(), bill.GrandTotal, bill.GrandTotal-bill.BalanceDue, bill.BalanceDue)
	if amount <= tolerance {
		return nil
	}
	id, err := a.recordPayment(ctx, conn, link, bill, rb, amount)
	if err != nil {
		return fmt.Errorf("record the payment of %s: %w", bill.Number, err)
	}
	if state == statePaid {
		return a.completePayment(ctx, conn, link, id, bill.Number)
	}
	a.note(ctx, *link, "Ramp started paying "+bill.Number)
	return nil
}

func (a *api) completePayment(ctx context.Context, conn connection, link *billLink, paymentID, billNumber string) error {
	if err := vendorpayment.CompleteExternal(ctx, a.pool, paymentID, conn.Actor); err != nil {
		return fmt.Errorf("complete the payment of %s: %w", billNumber, err)
	}
	a.note(ctx, *link, "Ramp paid "+billNumber)
	return nil
}

// livePayment returns the linked payment when it still stands, nil otherwise.
func (a *api) livePayment(ctx context.Context, id string) (*vendorpayment.VendorPayment, error) {
	if id == "" {
		return nil, nil
	}
	p, err := vendorpayment.Get(ctx, a.pool, id)
	if errors.Is(err, vendorpayment.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ramp: load vendor payment: %w", err)
	}
	if p.StatusCode == "VOID" {
		return nil, nil
	}
	return p, nil
}

// recordPayment makes the vendor payment applied to the bill. Its key counts the
// payments made for this bill, and the count is saved with the link only afterwards, so
// a run that stopped in between gets the same payment back.
func (a *api) recordPayment(ctx context.Context, conn connection, link *billLink, bill *vendorbill.VendorBill, rb rampBill, amount float64) (string, error) {
	var rampMethod, rampPaymentID, date string
	if rb.Payment != nil {
		rampMethod, rampPaymentID, date = rb.Payment.Method, rb.Payment.ID, dateOnly(rb.Payment.PaymentDate)
	}
	if date == "" {
		date = dateOnly(rb.PaidAt)
	}
	method, err := methodID(ctx, a.pool, methodCode(rampMethod))
	if err != nil {
		return "", err
	}
	currency, err := currencyID(ctx, a.pool, rb.Amount.Currency)
	if err != nil {
		return "", err
	}
	in := vendorpayment.CreateVendorPaymentInput{
		VendorUUID: bill.Vendor.ID, MethodID: method, ReferenceNumber: clip("Ramp "+rampPaymentID, maxInvoiceChars),
		CurrencyID: currency, Amount: amount, Memo: "Paid through Ramp",
		Applications: []vendorpayment.ApplicationInput{{VendorBillUUID: bill.ID, Amount: amount}},
	}
	if at, perr := time.Parse(dateLayout, date); perr == nil {
		in.PaymentDate = &at
	}
	key := fmt.Sprintf("%spay:%s:%d", importKey, link.LocalID, link.PaymentSeq+1)
	in.IdempotencyKey, in.RequestHash = key, key
	p, err := vendorpayment.Create(ctx, a.pool, in, conn.Actor)
	if err != nil {
		return "", err
	}
	link.PaymentID, link.PaymentSeq = p.ID, link.PaymentSeq+1
	return p.ID, saveBillLink(ctx, a.pool, *link)
}

// cancelPayment voids the payment standing for money Ramp did not move after all. A
// completed one is left alone: money that went out is reversed by a person.
func (a *api) cancelPayment(ctx context.Context, conn connection, link *billLink, why string) error {
	p, err := a.livePayment(ctx, link.PaymentID)
	if err != nil {
		return err
	}
	if p == nil {
		link.PaymentID = ""
		return nil
	}
	if p.StatusCode == vendorpayment.PaidStatusCode {
		return nil
	}
	if _, err := vendorpayment.Transition(ctx, a.pool, p.ID, "VOID", conn.Actor); err != nil {
		return fmt.Errorf("void the payment %s: %w", p.Number, err)
	}
	link.PaymentID = ""
	a.note(ctx, *link, "Voided payment "+p.Number+": "+why)
	return nil
}
