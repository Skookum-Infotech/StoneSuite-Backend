package creditmemo

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/approvalchain"
	"stonesuite-backend/invoice"
)

// Transition moves a credit memo to toStatusCode after validating the move
// against the static transition map. Moving to VOID first reverses every live
// application on this memo, restoring each affected invoice's balance.
//
// VOID is only reachable from DRFT/APPV (spec AD-14) — an APPL memo must be
// unapplied first — so the cascade below only ever runs on a partially applied
// APPV memo.
func Transition(ctx context.Context, pool *pgxpool.Pool, id, toStatusCode string, actorEmployeeID int) (*CreditMemo, error) {
	internalID, curStatusCode, err := internalIDByUUID(ctx, pool, id)
	if err != nil {
		return nil, err
	}
	if err := ValidateTransition(curStatusCode, toStatusCode); err != nil {
		return nil, err
	}
	typeID, err := typeIDByCode(ctx, pool, "CRDT")
	if err != nil {
		return nil, err
	}
	fromStatusID, err := statusIDByCode(ctx, pool, typeID, curStatusCode)
	if err != nil {
		return nil, err
	}
	toStatusID, err := statusIDByCode(ctx, pool, typeID, toStatusCode)
	if err != nil {
		return nil, ClientError{Msg: "Unknown target status: " + toStatusCode}
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin transition: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the memo first — the global order is credit_memo < payment < invoice.
	var approvalStatus string
	var sourcePaymentID *int
	if err := tx.QueryRow(ctx,
		`SELECT credit_memo_approval_status, credit_memo_source_payment_id FROM credit_memo WHERE credit_memo_id = $1 FOR UPDATE`, internalID,
	).Scan(&approvalStatus, &sourcePaymentID); err != nil {
		return nil, fmt.Errorf("lock credit memo for transition: %w", err)
	}

	before, err := getQ(ctx, tx, id)
	if err != nil {
		return nil, err
	}

	// AD-8 approval gate: a credit memo may not leave a status that has
	// configured approvers until it has been approved (except into an
	// always-allowed exit like Void -- approvalchain.AlwaysAllowedExitCodes).
	// Credit Memo has no separate pending status -- the gate sits on DRFT
	// itself, so Void stays reachable from an unapproved draft.
	approverTable := moduleConfig().ApproverTable
	requiredHere, err := approvalchain.ActiveApproverCount(ctx, tx, approverTable, typeID, fromStatusID)
	if err != nil {
		return nil, err
	}
	if err := approvalchain.CheckTransitionGate(requiredHere, approvalStatus, toStatusCode); err != nil {
		return nil, ErrApprovalRequired
	}
	targetApprovers, err := approvalchain.ActiveApproverCount(ctx, tx, approverTable, typeID, toStatusID)
	if err != nil {
		return nil, err
	}
	newApprovalStatus := approvalchain.StatusNone
	if targetApprovers > 0 {
		newApprovalStatus = approvalchain.StatusPending
	}

	if toStatusCode == "VOID" {
		// Lock order is credit_memo < payment < invoice, so the source payment is
		// locked before any invoice below.
		if sourcePaymentID != nil {
			if _, err := lockLinkedPayment(ctx, tx, *sourcePaymentID); err != nil {
				return nil, err
			}
		}
		// ORDER BY invoice_id fixes a global lock order across invoices so two
		// concurrent VOID cascades touching the same two invoices can't lock
		// them in opposite orders and deadlock.
		rows, err := tx.Query(ctx, `
			SELECT invoice_id FROM credit_memo_application
			WHERE credit_memo_id = $1 AND application_deleted_at IS NULL ORDER BY invoice_id`, internalID)
		if err != nil {
			return nil, fmt.Errorf("list live applications: %w", err)
		}
		var invoiceInternalIDs []int
		for rows.Next() {
			var iid int
			if err := rows.Scan(&iid); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan application invoice id: %w", err)
			}
			invoiceInternalIDs = append(invoiceInternalIDs, iid)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("list live applications: %w", err)
		}

		for _, invInternalID := range invoiceInternalIDs {
			li, err := invoice.LockForUpdateByID(ctx, tx, invInternalID)
			if err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE credit_memo_application SET application_deleted_at = NOW(), application_deleted_by = $1
				WHERE credit_memo_id = $2 AND invoice_id = $3 AND application_deleted_at IS NULL`,
				actorOrSystem(actorEmployeeID), internalID, invInternalID); err != nil {
				return nil, fmt.Errorf("cascade-unapply: %w", err)
			}
			if err := invoice.RecomputeBalance(ctx, tx, li, "uncredit", actorEmployeeID); err != nil {
				return nil, err
			}
		}
		if len(invoiceInternalIDs) > 0 {
			// Every live application on this memo was just reversed, so its own
			// rollup needs recomputing. Do it directly rather than via
			// recomputeMemo: that would re-derive the status back to APPV, and
			// this transition is on its way to VOID.
			if _, err := tx.Exec(ctx, `
				UPDATE credit_memo SET credit_memo_applied_total = 0,
					credit_memo_unapplied_amount = credit_memo_grand_total
				WHERE credit_memo_id = $1`, internalID); err != nil {
				return nil, fmt.Errorf("reset credit memo rollup on void: %w", err)
			}
		}
	}

	if _, err := tx.Exec(ctx, `
		UPDATE credit_memo SET credit_memo_status = $1, credit_memo_approval_status = $2, credit_memo_approved_by = NULL,
			credit_memo_updated_at = NOW(), credit_memo_updated_by = $3, credit_memo_record_version = credit_memo_record_version + 1
		WHERE credit_memo_id = $4`,
		toStatusID, newApprovalStatus, nullableInt(actorEmployeeID), internalID); err != nil {
		return nil, fmt.Errorf("update credit memo status: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO credit_memo_history (credit_memo_id, from_status_id, to_status_id, action, actor_employee_id)
		VALUES ($1, $2, $3, 'transition', $4)`,
		internalID, fromStatusID, toStatusID, nullableInt(actorEmployeeID)); err != nil {
		return nil, fmt.Errorf("insert credit memo transition history: %w", err)
	}
	if toStatusCode == "VOID" && sourcePaymentID != nil {
		// The memo is VOID now, so the recompute stops counting it: its money goes
		// back to the payment's overpayment.
		if err := recomputePaymentCredited(ctx, tx, *sourcePaymentID, actorEmployeeID); err != nil {
			return nil, err
		}
	}
	// Any move takes the memo out of the state a Reject left it in.
	if err := approvalchain.ClearRejection(ctx, tx, typeID, internalID); err != nil {
		return nil, err
	}

	if err := syncLedger(ctx, tx, internalID, actorEmployeeID, curStatusCode); err != nil {
		return nil, err
	}
	if err := auditTx(ctx, tx, auditTransition, id, before, employeeExtra(actorEmployeeID)); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit transition: %w", err)
	}
	notifyTransition(ctx, pool, id, internalID, typeID, toStatusID, toStatusCode, requiredHere, approvalStatus, targetApprovers, actorEmployeeID)
	return Get(ctx, pool, id)
}

// notifyTransition best-effort-notifies approvers/owner around a manual
// status move (AD-8): approvers when the record just entered a gated
// status, or the owner when a gated-unapproved record escaped via an
// always-allowed exit (void/cancel/reject) instead of clearing approval.
func notifyTransition(ctx context.Context, pool *pgxpool.Pool, uuid string, internalID, recordTypeID, toStatusID int, toStatusCode string, requiredHere int, approvalStatus string, targetApprovers int, actorEmployeeID int) {
	cfg := moduleConfig()
	rec := cfg.Record
	if targetApprovers > 0 {
		approvalchain.NotifyApprovalRequested(ctx, pool, approvalchain.EventContext{
			Table: rec.Table, IDColumn: rec.IDColumn, NumberColumn: rec.NumberColumn,
			ApproverTable: cfg.ApproverTable, RecordTypeID: recordTypeID, StatusID: toStatusID,
			InternalID: internalID, ActorEmployeeID: actorEmployeeID,
			Resource: cfg.Resource, DisplayName: cfg.DisplayName, RecordUUID: uuid,
		})
	}
	if requiredHere > 0 && approvalStatus != approvalchain.StatusApproved && approvalchain.AlwaysAllowedExitCodes[toStatusCode] {
		approvalchain.NotifyApprovalRejected(ctx, pool, approvalchain.EventContext{
			Table: rec.Table, IDColumn: rec.IDColumn, NumberColumn: rec.NumberColumn, OwnerColumn: rec.OwnerColumn,
			InternalID: internalID, ActorEmployeeID: actorEmployeeID,
			Resource: cfg.Resource, DisplayName: cfg.DisplayName, RecordUUID: uuid,
		})
	}
}

// notifyCreated best-effort-notifies the actor who created a new credit memo
// that the creation succeeded.
func notifyCreated(ctx context.Context, pool *pgxpool.Pool, uuid string, internalID, actorEmployeeID int) {
	cfg := moduleConfig()
	approvalchain.NotifyCreated(ctx, pool, approvalchain.EventContext{
		Table: cfg.Record.Table, IDColumn: cfg.Record.IDColumn, NumberColumn: cfg.Record.NumberColumn,
		InternalID: internalID, ActorEmployeeID: actorEmployeeID,
		Resource: cfg.Resource, DisplayName: cfg.DisplayName, RecordUUID: uuid,
	})
}

// notifyDeleted best-effort-notifies the actor who deleted a credit memo, and
// its owner, that the soft delete succeeded.
func notifyDeleted(ctx context.Context, pool *pgxpool.Pool, uuid string, internalID, actorEmployeeID int) {
	cfg := moduleConfig()
	approvalchain.NotifyDeleted(ctx, pool, approvalchain.EventContext{
		Table: cfg.Record.Table, IDColumn: cfg.Record.IDColumn, NumberColumn: cfg.Record.NumberColumn, OwnerColumn: cfg.Record.OwnerColumn,
		InternalID: internalID, ActorEmployeeID: actorEmployeeID,
		Resource: cfg.Resource, DisplayName: cfg.DisplayName, RecordUUID: uuid,
	})
}
