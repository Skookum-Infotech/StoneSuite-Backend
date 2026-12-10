package ramp

import (
	"context"
	"errors"
	"fmt"

	"stonesuite-backend/vendorbill"
)

// settledStatus are the StoneSuite statuses nothing more happens to.
var settledStatus = map[string]bool{"PAID": true, "VOID": true}

// follow applies where a Ramp bill stands to its StoneSuite bill.
func (a *api) follow(ctx context.Context, conn connection, link billLink, rb rampBill) error {
	bill, err := vendorbill.Get(ctx, a.pool, link.LocalID)
	if errors.Is(err, vendorbill.ErrNotFound) {
		link.Done = true
		return saveBillLink(ctx, a.pool, link)
	}
	if err != nil {
		return fmt.Errorf("ramp: load vendor bill: %w", err)
	}
	state := stateOf(rb)
	link.Problem = "" // set again below by whatever is still wrong
	if rb.DeepLink != "" {
		link.DeepLink = rb.DeepLink
	}
	if link.Origin == originRamp && state != stateVoid && bill.StatusCode != "VOID" {
		if bill, err = a.copyBill(ctx, conn, &link, bill, rb, state); err != nil {
			return err
		}
	}
	if state == stateVoid {
		err = a.followVoid(ctx, conn, &link, bill)
	} else {
		err = a.followPayment(ctx, conn, &link, bill, rb, state)
	}
	if err != nil {
		return err
	}
	if bill, err = vendorbill.Get(ctx, a.pool, link.LocalID); err != nil {
		return fmt.Errorf("ramp: reload vendor bill: %w", err)
	}
	link.State = state
	link.Done = (state == statePaid || state == stateVoid) && settledStatus[bill.StatusCode]
	if bill.StatusCode == "VOID" && state != stateVoid {
		a.warn(ctx, &link, bill.Number+" is void in StoneSuite but still open in Ramp. Archive it there so it is not paid.")
		link.Done = true
	}
	if (state == statePending || state == stateApproved || state == statePayError) && link.Problem == "" {
		if problem, perr := a.vendorStateProblem(ctx, bill.VendorUUID, rb.Vendor.ID); perr == nil && problem != "" {
			link.Problem = problem // still missing: keep it on the bill, not logged again
		}
	}
	if bill.StatusCode == "PAID" && state != statePaid && state != stateVoid && link.PaymentID == "" {
		a.warn(ctx, &link, bill.Number+" was paid in StoneSuite but is still open in Ramp. Archive it there so it is not paid twice.")
	}
	return saveBillLink(ctx, a.pool, link)
}

// warn lists a problem and puts it on the link; saving the link keeps it on the bill.
func (a *api) warn(ctx context.Context, link *billLink, message string) {
	link.Problem = message
	logQuiet(ctx, a.pool, LogEntry{ObjectType: ObjectBill, Direction: DirectionPull, LocalID: link.LocalID,
		RampID: link.rampID(), Status: StatusError, Message: message})
}

func (a *api) note(ctx context.Context, link billLink, message string) {
	logQuiet(ctx, a.pool, LogEntry{ObjectType: ObjectBill, Direction: DirectionPull, LocalID: link.LocalID,
		RampID: link.rampID(), Status: StatusOK, Message: message})
}

// copyBill keeps a bill made in Ramp as it is there: its details while StoneSuite has
// not approved it, and its approval status.
func (a *api) copyBill(ctx context.Context, conn connection, link *billLink, bill *vendorbill.VendorBill, rb rampBill, state string) (*vendorbill.VendorBill, error) {
	if hash := rampContentHash(rb); hash != link.Hash {
		if bill.StatusCode != "DRFT" && bill.StatusCode != "PAPV" {
			// The hash is left as it was, so this stays flagged while the two differ.
			a.warn(ctx, link, bill.Number+" changed in Ramp after it was approved. Check the two match.")
		} else {
			if err := a.rewrite(ctx, conn, bill, rb); err != nil {
				return nil, err
			}
			a.note(ctx, *link, "Updated "+bill.Number+" from Ramp")
			link.Hash = hash
		}
	}
	current, err := vendorbill.Get(ctx, a.pool, link.LocalID)
	if err != nil {
		return nil, fmt.Errorf("ramp: reload vendor bill: %w", err)
	}
	want := "PAPV"
	if state != statePending {
		want = "APPV"
	}
	behind := current.StatusCode == "DRFT" || (current.StatusCode == "PAPV" && want == "APPV")
	if !behind || current.StatusCode == want {
		return current, nil
	}
	if err := vendorbill.SetExternalStatus(ctx, a.pool, link.LocalID, want, conn.Actor); err != nil {
		return nil, fmt.Errorf("copy the status of %s: %w", current.Number, err)
	}
	if want == "APPV" {
		a.note(ctx, *link, current.Number+" was approved in Ramp")
	}
	return vendorbill.Get(ctx, a.pool, link.LocalID)
}

// rewrite replaces an unapproved bill's details with Ramp's.
func (a *api) rewrite(ctx context.Context, conn connection, bill *vendorbill.VendorBill, rb rampBill) error {
	if bill.StatusCode == "PAPV" {
		if err := vendorbill.SetExternalStatus(ctx, a.pool, bill.ID, "DRFT", conn.Actor); err != nil {
			return fmt.Errorf("reopen %s: %w", bill.Number, err)
		}
	}
	created, err := a.createInput(ctx, bill.Vendor.ID, rb)
	if err != nil {
		return err
	}
	var in vendorbill.UpdateVendorBillInput
	in.VendorInvoiceNumber, in.ReferenceNumber = created.VendorInvoiceNumber, created.ReferenceNumber
	in.BillDate, in.DueDate, in.Memo = created.BillDate, created.DueDate, created.Memo
	in.CurrencyID, in.Items, in.Adjustment = created.CurrencyID, created.Items, created.Adjustment
	if _, err := vendorbill.Update(ctx, a.pool, bill.ID, in, conn.Actor); err != nil {
		return fmt.Errorf("update %s: %w", bill.Number, err)
	}
	return nil
}

// followVoid applies a Ramp bill that was rejected or archived. A bill made in Ramp is
// voided with it; one made here stays, and a person decides.
func (a *api) followVoid(ctx context.Context, conn connection, link *billLink, bill *vendorbill.VendorBill) error {
	if err := a.cancelPayment(ctx, conn, link, "Ramp cancelled the bill"); err != nil {
		return err
	}
	if bill.StatusCode == "VOID" {
		return nil
	}
	if link.Origin != originRamp {
		a.warn(ctx, link, bill.Number+" was rejected or removed in Ramp. It is unchanged in StoneSuite.")
		return nil
	}
	err := vendorbill.SetExternalStatus(ctx, a.pool, link.LocalID, "VOID", conn.Actor)
	if errors.Is(err, vendorbill.ErrInvalidTransition) {
		a.warn(ctx, link, bill.Number+" was removed in Ramp but has payments here, so it was not voided.")
		return nil
	}
	if err != nil {
		return fmt.Errorf("void %s: %w", bill.Number, err)
	}
	a.note(ctx, *link, "Voided "+bill.Number+": removed in Ramp")
	return nil
}
