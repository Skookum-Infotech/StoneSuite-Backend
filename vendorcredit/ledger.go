package vendorcredit

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"stonesuite-backend/approvalchain"
	"stonesuite-backend/glpost"
)

// ledgerStatuses are the statuses at or beyond approval, where the cost a
// vendor credit takes back is on the books.
var ledgerStatuses = map[string]bool{"APPV": true, "APPL": true}

// ledgerVoid is the terminal void status code.
const ledgerVoid = "VOID"

// syncLedger brings the general ledger in line with the vendor credit after a
// change, inside the change's own transaction (so a refused posting rolls the
// change back):
//   - entering a ledger status from a non-ledger one posts the credit (Dr
//     Accounts Payable, Cr Cost of Goods Sold);
//   - a void or a delete reverses that entry, if the credit has one. Unlike an
//     approved vendor bill, an approved credit can be deleted without voiding it.
//
// prevCode is the status before the change ("" when unknown, which the approval
// path never needs). Keying on the transition keeps a credit approved before
// posting existed from being posted retroactively when it is later touched.
func syncLedger(ctx context.Context, tx pgx.Tx, internalID, actorEmployeeID int, prevCode string) error {
	var uuid, number, code string
	var date time.Time
	var grand float64
	var deleted bool
	if err := tx.QueryRow(ctx, `
		SELECT vc.vendor_credit_uuid::text, COALESCE(vc.vendor_credit_number, ''), rs.record_status_code, vc.vendor_credit_date,
		       vc.vendor_credit_grand_total, vc.vendor_credit_deleted_at IS NOT NULL
		FROM vendor_credit vc
		JOIN lkp_record_status rs ON rs.record_status_id = vc.vendor_credit_status
		WHERE vc.vendor_credit_id = $1`, internalID,
	).Scan(&uuid, &number, &code, &date, &grand, &deleted); err != nil {
		return fmt.Errorf("load vendor credit for ledger: %w", err)
	}
	var err error
	switch {
	case deleted:
		_, err = glpost.ReverseIfPosted(ctx, tx, glpost.SourceVendorCredit, uuid, glpost.Today(),
			"Deletion of vendor credit "+number, actorEmployeeID)
	case code == ledgerVoid:
		_, err = glpost.ReverseIfPosted(ctx, tx, glpost.SourceVendorCredit, uuid, glpost.Today(),
			"Void of vendor credit "+number, actorEmployeeID)
	case ledgerStatuses[code] && !ledgerStatuses[prevCode]:
		_, err = glpost.PostOnce(ctx, tx, glpost.Posting{
			SourceType: glpost.SourceVendorCredit, SourceID: uuid, Date: date,
			Memo: "Vendor credit " + number, Actor: actorEmployeeID,
			Legs: glpost.VendorCreditLegs(glpost.Cents(grand)),
		})
	}
	if ue, ok := glpost.AsUserError(err); ok {
		return ClientError{Msg: ue.Msg}
	}
	return err
}

// approvalConfig is moduleConfig plus the in-transaction hook that posts the
// credit to the ledger when an approval commits. The controller still writes
// this module's audit row.
func approvalConfig(actorEmployeeID int) approvalchain.ModuleConfig {
	cfg := moduleConfig()
	cfg.AuditTx = func(ctx context.Context, tx pgx.Tx, internalID int, _, action string) error {
		if action != glpost.ApprovalAction {
			return nil
		}
		// An approval always leaves Draft, a non-ledger status.
		return syncLedger(ctx, tx, internalID, actorEmployeeID, "")
	}
	return cfg
}
