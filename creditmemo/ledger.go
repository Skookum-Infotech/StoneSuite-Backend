package creditmemo

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"stonesuite-backend/glpost"
)

// ledgerStatuses are the statuses at or beyond approval, where the revenue a
// credit memo gives back is on the books.
var ledgerStatuses = map[string]bool{"APPV": true, "APPL": true}

// ledgerVoid is the terminal void status code.
const ledgerVoid = "VOID"

// syncLedger brings the general ledger in line with the credit memo after a
// change, inside the change's own transaction (so a refused posting rolls the
// change back):
//   - entering a ledger status from a non-ledger one posts the memo (Dr Sales
//     Returns + Sales Tax Payable, Cr Accounts Receivable);
//   - a void or a delete reverses that entry, if the memo has one. Unlike an
//     approved vendor bill, an approved memo can be deleted without voiding it.
//
// A memo issued from a payment's overpayment never posts: that money was never
// revenue, and the payment already credited it to Accounts Receivable.
//
// prevCode is the status before the change ("" when unknown, which the approval
// path never needs). Keying on the transition keeps a memo approved before
// posting existed from being posted retroactively when it is later touched.
func syncLedger(ctx context.Context, tx pgx.Tx, internalID, actorEmployeeID int, prevCode string) error {
	var uuid, number, code string
	var date time.Time
	var tax, grand float64
	var fromOverpayment, deleted bool
	if err := tx.QueryRow(ctx, `
		SELECT cm.credit_memo_uuid::text, COALESCE(cm.credit_memo_number, ''), rs.record_status_code, cm.credit_memo_date,
		       cm.credit_memo_tax_total, cm.credit_memo_grand_total,
		       cm.credit_memo_source_payment_id IS NOT NULL, cm.credit_memo_deleted_at IS NOT NULL
		FROM credit_memo cm
		JOIN lkp_record_status rs ON rs.record_status_id = cm.credit_memo_status
		WHERE cm.credit_memo_id = $1`, internalID,
	).Scan(&uuid, &number, &code, &date, &tax, &grand, &fromOverpayment, &deleted); err != nil {
		return fmt.Errorf("load credit memo for ledger: %w", err)
	}
	var err error
	switch {
	case deleted:
		_, err = glpost.ReverseIfPosted(ctx, tx, glpost.SourceCreditMemo, uuid, glpost.Today(),
			"Deletion of credit memo "+number, actorEmployeeID)
	case code == ledgerVoid:
		_, err = glpost.ReverseIfPosted(ctx, tx, glpost.SourceCreditMemo, uuid, glpost.Today(),
			"Void of credit memo "+number, actorEmployeeID)
	case ledgerStatuses[code] && !ledgerStatuses[prevCode] && !fromOverpayment:
		_, err = glpost.PostOnce(ctx, tx, glpost.Posting{
			SourceType: glpost.SourceCreditMemo, SourceID: uuid, Date: date,
			Memo: "Credit memo " + number, Actor: actorEmployeeID,
			Legs: glpost.CreditMemoLegs(glpost.CreditMemoAmounts{Tax: glpost.Cents(tax), Grand: glpost.Cents(grand)}),
		})
	}
	if ue, ok := glpost.AsUserError(err); ok {
		return ClientError{Msg: ue.Msg}
	}
	return err
}
