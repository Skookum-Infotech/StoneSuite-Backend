package ramp

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"stonesuite-backend/vendorbill"
)

const (
	// cursorOverlap looks a little before the last run, so a bill that appeared late
	// in Ramp's list is not missed.
	cursorOverlap = 10 * time.Minute
	// maxChecksPerRun bounds how many linked bills one run reads again; the longest
	// unlooked-at go first, so every bill gets its turn.
	maxChecksPerRun = 100
	// importKey namespaces the create idempotency keys of what Ramp brings in.
	importKey = "ramp:"
)

func plain(err error) string { return strings.TrimPrefix(err.Error(), "ramp: ") }

// importNewBills brings in bills made in Ramp since the last look. The cursor only
// moves past bills that were dealt with, so a failed one is tried again.
func (a *api) importNewBills(ctx context.Context, conn connection, started time.Time, res *SyncResult) error {
	from := conn.Since
	if conn.Cursor != nil && conn.Cursor.Add(-cursorOverlap).After(from) {
		from = conn.Cursor.Add(-cursorOverlap)
	}
	found, err := a.bills(ctx, url.Values{"from_created_at": {from.UTC().Format(time.RFC3339)}})
	if err != nil {
		return err
	}
	next := started
	for _, rb := range found {
		imported, err := a.takeIn(ctx, conn, rb)
		if imported {
			res.Imported++
		}
		if err == nil {
			continue
		}
		res.Failed++
		logQuiet(ctx, a.pool, LogEntry{ObjectType: ObjectBill, Direction: DirectionPull, RampID: rb.ID, Status: StatusError,
			Message: fmt.Sprintf("Could not bring in Ramp bill %s from %s: %s", rb.InvoiceNumber, rb.Vendor.Name, plain(err))})
		at, perr := time.Parse(time.RFC3339, rb.CreatedAt)
		if perr != nil {
			at = from
		}
		if at.Before(next) {
			next = at
		}
	}
	if _, err := a.pool.Exec(ctx, `UPDATE ramp_connection SET bill_cursor = $1 WHERE id = 1`, next); err != nil {
		return fmt.Errorf("ramp: save bill cursor: %w", err)
	}
	return nil
}

// takeIn deals with one bill of Ramp's list: ignore one already linked, recognise a
// submitted StoneSuite draft, and otherwise bring it in.
func (a *api) takeIn(ctx context.Context, conn connection, rb rampBill) (imported bool, err error) {
	if _, ok, err := findBillLink(ctx, a.pool, "ramp_bill_id", rb.ID); err != nil || ok {
		return false, err
	}
	draft, ok, err := findBillLink(ctx, a.pool, "ramp_draft_id", rb.DraftBillID)
	if err != nil {
		return false, err
	}
	if ok {
		draft.BillID, draft.DeepLink, draft.Done = rb.ID, rb.DeepLink, false
		return false, saveBillLink(ctx, a.pool, draft)
	}
	if stateOf(rb) == stateVoid {
		return false, nil // a bill that is already dead is not worth bringing in
	}
	vendorUUID, err := a.localVendor(ctx, rb.Vendor.ID, rb.Vendor.Name, conn.Actor)
	if err != nil {
		return false, err
	}
	in, err := a.createInput(ctx, vendorUUID, rb)
	if err != nil {
		return false, err
	}
	link := billLink{Origin: originRamp, BillID: rb.ID, DraftID: rb.DraftBillID, DeepLink: rb.DeepLink, Hash: rampContentHash(rb)}
	bill, err := vendorbill.Create(ctx, a.pool, in, conn.Actor)
	var dup *vendorbill.DuplicateDocumentError
	if errors.As(err, &dup) {
		return false, a.linkExisting(ctx, conn, link, rb, dup)
	}
	if err != nil {
		return false, err
	}
	link.LocalID = bill.ID
	if err := saveBillLink(ctx, a.pool, link); err != nil {
		return true, err
	}
	a.note(ctx, link, fmt.Sprintf("Brought in %s (%s) from Ramp", bill.Number, bill.Vendor.Name))
	// Its status and any payment follow at once.
	return true, a.follow(ctx, conn, link, rb)
}

// linkExisting joins a Ramp bill to the StoneSuite bill that already has its vendor and
// invoice number. That bill stays the owner of its details.
func (a *api) linkExisting(ctx context.Context, conn connection, link billLink, rb rampBill, dup *vendorbill.DuplicateDocumentError) error {
	link.LocalID, link.Origin = dup.ExistingUUID, originStoneSuite
	existing, ok, err := findBillLink(ctx, a.pool, "local_id", dup.ExistingUUID)
	if err != nil {
		return err
	}
	if ok && existing.BillID != "" {
		return fmt.Errorf("%s already stands for another Ramp bill with this invoice number", dup.ExistingNumber)
	}
	if ok {
		link.PaymentID, link.PaymentSeq = existing.PaymentID, existing.PaymentSeq
	}
	if err := saveBillLink(ctx, a.pool, link); err != nil {
		return err
	}
	a.note(ctx, link, "Linked Ramp bill "+rb.InvoiceNumber+" to "+dup.ExistingNumber)
	return a.follow(ctx, conn, link, rb)
}

// createInput is the StoneSuite vendor bill for a Ramp bill.
func (a *api) createInput(ctx context.Context, vendorUUID string, rb rampBill) (vendorbill.CreateVendorBillInput, error) {
	var in vendorbill.CreateVendorBillInput
	in.VendorUUID = vendorUUID
	in.VendorInvoiceNumber = clip(rb.InvoiceNumber, maxInvoiceChars)
	in.ReferenceNumber = "Ramp"
	in.BillDate = dateOnly(rb.IssuedAt)
	in.DueDate = dateOnly(rb.DueAt)
	if in.DueDate < in.BillDate {
		in.DueDate = ""
	}
	in.Memo = rb.Memo
	in.Items, in.Adjustment = importedLines(rb)
	cur, err := currencyID(ctx, a.pool, rb.Amount.Currency)
	if err != nil {
		return in, err
	}
	in.CurrencyID = cur
	// Keyed on the Ramp bill, so a run that stopped before saving the link gets the
	// same StoneSuite bill back instead of making another.
	in.IdempotencyKey, in.RequestHash = importKey+rb.ID, importKey+rb.ID
	return in, nil
}

// checkLinked reads one linked bill again and applies what changed.
func (a *api) checkLinked(ctx context.Context, conn connection, link billLink) error {
	if err := touchBillLink(ctx, a.pool, link.LocalID); err != nil {
		return err
	}
	if link.BillID == "" {
		// A draft StoneSuite sent: it becomes a bill once somebody submits it.
		found, err := a.bills(ctx, url.Values{"draft_bill_id": {link.DraftID}})
		if err != nil {
			return err
		}
		if len(found) == 0 {
			return a.checkDraft(ctx, link)
		}
		link.BillID, link.DeepLink = found[0].ID, found[0].DeepLink
	}
	rb, err := a.bill(ctx, link.BillID)
	if notFound(err) {
		rb = rampBill{ID: link.BillID, ArchivedAt: "deleted"}
	} else if err != nil {
		return err
	}
	return a.follow(ctx, conn, link, rb)
}

// checkDraft warns when a bill was settled or voided here while Ramp still holds its
// draft: submitting that draft could pay it twice.
func (a *api) checkDraft(ctx context.Context, link billLink) error {
	bill, err := vendorbill.Get(ctx, a.pool, link.LocalID)
	if errors.Is(err, vendorbill.ErrNotFound) {
		link.Done = true
		return saveBillLink(ctx, a.pool, link)
	}
	if err != nil {
		return fmt.Errorf("ramp: load vendor bill: %w", err)
	}
	if !settledStatus[bill.StatusCode] {
		// Still open: the only thing to show is a vendor state Ramp still needs. Saved
		// like a followed bill, so a draft that is fine again stops reading "failed"
		// from the older log line that flagged it.
		problem, ok := a.draftProblem(ctx, bill.Vendor.ID)
		if !ok {
			return nil
		}
		link.Problem = problem
		return saveBillLink(ctx, a.pool, link)
	}
	a.warn(ctx, &link, bill.Number+" is "+strings.ToLower(bill.StatusName)+
		" in StoneSuite but its draft is still in Ramp. Delete the draft there so it is not paid.")
	link.Done = true
	return saveBillLink(ctx, a.pool, link)
}
