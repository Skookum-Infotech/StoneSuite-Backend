package ramp

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"stonesuite-backend/vendorbill"
)

var (
	// ErrRecordNotFound means the record to sync does not exist.
	ErrRecordNotFound = errors.New("ramp: record not found")
	// ErrNothingToSync means the bill is not in a state that goes to Ramp.
	ErrNothingToSync = errors.New("ramp: only an approved, unpaid vendor bill goes to Ramp")
)

// Push actions reported for one record.
const (
	ActionCreated   = "created"
	ActionUpdated   = "updated"
	ActionLinked    = "linked" // Ramp already had it
	ActionUnchanged = "unchanged"
)

// RecordResult is what syncing one record did.
type RecordResult struct {
	Action string `json:"action"`
	RampID string `json:"rampId"`
}

// pushBill sends one sendable bill to Ramp as a draft, or brings its draft up to date.
func (a *api) pushBill(ctx context.Context, conn connection, uuid string) (RecordResult, error) {
	b, err := loadLocalBill(ctx, a.pool, uuid)
	if err != nil {
		return RecordResult{}, err
	}
	link, linked, err := findBillLink(ctx, a.pool, "local_id", uuid)
	if err != nil {
		return RecordResult{}, err
	}
	if linked && (link.Origin == originRamp || link.BillID != "") {
		// Ramp owns it now: a bill made there, or a draft somebody has submitted.
		return RecordResult{Action: ActionUnchanged, RampID: link.rampID()}, nil
	}
	vendorID, _, err := a.ensureVendor(ctx, b.VendorUUID)
	if err != nil {
		return RecordResult{}, err
	}
	draft := draftFor(b, vendorID, conn.EntityID, conn.Currency)
	hash := contentHash(draft)
	if linked {
		link.Problem = ""
		if link.Hash == hash {
			// Unchanged, but the vendor may still lack the state Ramp needs: keep that on the bill.
			if problem, ok := a.draftProblem(ctx, b.VendorUUID); ok {
				link.Problem = problem
			}
			return RecordResult{Action: ActionUnchanged, RampID: link.DraftID}, saveBillLink(ctx, a.pool, link)
		}
		if err := a.updateDraft(ctx, link.DraftID, draft); err != nil {
			return RecordResult{}, err
		}
		link.Hash, link.Done = hash, false
		return RecordResult{Action: ActionUpdated, RampID: link.DraftID}, saveBillLink(ctx, a.pool, link)
	}
	return a.sendNew(ctx, billLink{LocalID: uuid, Origin: originStoneSuite, Hash: hash}, draft)
}

// sendNew gives Ramp a bill it has no link for. Ramp has no idempotency key, so the
// vendor and invoice number are looked up first: a lost answer never makes a second bill.
func (a *api) sendNew(ctx context.Context, link billLink, draft draftBill) (RecordResult, error) {
	query := func() url.Values {
		return url.Values{"vendor_id": {draft.VendorID}, "invoice_number": {draft.InvoiceNumber}}
	}
	bills, err := a.bills(ctx, query())
	if err != nil {
		return RecordResult{}, err
	}
	if len(bills) > 0 {
		link.BillID, link.DraftID, link.DeepLink = bills[0].ID, bills[0].DraftBillID, bills[0].DeepLink
		return RecordResult{Action: ActionLinked, RampID: link.BillID}, saveBillLink(ctx, a.pool, link)
	}
	drafts, err := a.draftBills(ctx, query())
	if err != nil {
		return RecordResult{}, err
	}
	if len(drafts) > 0 {
		link.DraftID = drafts[0].ID
		return RecordResult{Action: ActionLinked, RampID: link.DraftID}, saveBillLink(ctx, a.pool, link)
	}
	if link.DraftID, err = a.createDraft(ctx, draft); err != nil {
		return RecordResult{}, err
	}
	return RecordResult{Action: ActionCreated, RampID: link.DraftID}, saveBillLink(ctx, a.pool, link)
}

// pushLogged pushes one bill and writes the outcome to the sync log.
func (a *api) pushLogged(ctx context.Context, conn connection, uuid string) (RecordResult, error) {
	out, err := a.pushBill(ctx, conn, uuid)
	if err == nil && out.Action == ActionUnchanged {
		return out, nil
	}
	label := a.billLabel(ctx, uuid)
	entry := LogEntry{ObjectType: ObjectBill, Direction: DirectionPush, LocalID: uuid, RampID: out.RampID, Status: StatusOK}
	switch {
	case err != nil:
		entry.Status, entry.Message = StatusError, label+": "+plain(err)
	case out.Action == ActionCreated:
		entry.Message = "Sent " + label + " to Ramp as a draft"
	case out.Action == ActionLinked:
		entry.Message = "Linked " + label + " to the bill Ramp already had"
	default:
		entry.Message = "Updated the Ramp draft of " + label
	}
	if err == nil {
		a.flagVendorState(ctx, uuid, &entry)
	}
	logQuiet(ctx, a.pool, entry)
	return out, err
}

// flagVendorState puts noVendorStateProblem on a bill just sent when its Ramp vendor
// has no state, so its badge and the log say so instead of "synced". Checking is
// best effort: a failure to check leaves the bill as sent.
func (a *api) flagVendorState(ctx context.Context, uuid string, entry *LogEntry) {
	b, err := loadLocalBill(ctx, a.pool, uuid)
	if err != nil {
		return
	}
	vendorID, err := vendorLink(ctx, a.pool, "local_id", "ramp_id", b.VendorUUID)
	if err != nil {
		return
	}
	problem, err := a.vendorStateProblem(ctx, b.VendorUUID, vendorID)
	if err != nil || problem == "" {
		return
	}
	if setProblem(ctx, a.pool, uuid, problem) == nil {
		entry.Status, entry.Message = StatusError, entry.Message+". "+problem
	}
}

func (a *api) billLabel(ctx context.Context, uuid string) string {
	b, err := vendorbill.Get(ctx, a.pool, uuid)
	if err != nil {
		return "vendor bill"
	}
	return fmt.Sprintf("%s (%s)", b.Number, b.Vendor.Name)
}
