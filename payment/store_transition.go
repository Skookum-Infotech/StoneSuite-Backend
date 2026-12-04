package payment

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/approvalchain"
	"stonesuite-backend/invoice"
)

// Transition moves a payment to toStatusCode after validating the move
// against the static transition map. Moving to VOID first reverses every
// live application on this payment (spec AD-9) — each reversal is its own
// Unapply-shaped step inside the same transaction as the status change.
func Transition(ctx context.Context, pool *pgxpool.Pool, id, toStatusCode string, actorEmployeeID int) (*Payment, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin transition: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var internalID, curStatusID, typeID int
	var curStatusCode, approvalStatus string
	var credited, refunded float64
	err = tx.QueryRow(ctx, `
		SELECT p.payment_id, p.payment_status, p.record_type, rs.record_status_code, p.payment_approval_status,
		       p.payment_credited_total, p.payment_refunded_total
		FROM payment p
		JOIN lkp_record_status rs ON rs.record_status_id = p.payment_status
		WHERE p.payment_uuid = $1 AND p.payment_deleted_at IS NULL
		FOR UPDATE OF p`, id,
	).Scan(&internalID, &curStatusID, &typeID, &curStatusCode, &approvalStatus, &credited, &refunded)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("resolve payment for transition: %w", err)
	}
	if err := ValidateTransition(curStatusCode, toStatusCode); err != nil {
		return nil, err
	}
	toStatusID, err := statusIDByCode(ctx, pool, typeID, toStatusCode)
	if err != nil {
		return nil, ClientError{Msg: "Unknown target status: " + toStatusCode}
	}

	// AD-8 approval gate: a payment may not leave a status that has
	// configured approvers until it has been approved (except into an
	// always-allowed exit like Void -- approvalchain.AlwaysAllowedExitCodes).
	approverTable := moduleConfig().ApproverTable
	requiredHere, err := approvalchain.ActiveApproverCount(ctx, tx, approverTable, typeID, curStatusID)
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
	// A move onto an approval checkpoint with zero approvers configured
	// skips straight to the gate's approved target instead of parking the
	// payment on a status literally labeled "Pending Approval" that nothing
	// is actually pending on -- mirrors engine.finalize's own floor
	// (StatusApproved) for landing on that target.
	if gate, gated := moduleConfig().GateFor(toStatusCode); gated && targetApprovers == 0 {
		toStatusCode = gate.TargetStatusCode
		toStatusID, err = statusIDByCode(ctx, pool, typeID, toStatusCode)
		if err != nil {
			return nil, fmt.Errorf("resolve %s status: %w", toStatusCode, err)
		}
		targetApprovers, err = approvalchain.ActiveApproverCount(ctx, tx, approverTable, typeID, toStatusID)
		if err != nil {
			return nil, err
		}
		newApprovalStatus = approvalchain.StatusApproved
		if targetApprovers > 0 {
			newApprovalStatus = approvalchain.StatusPending
		}
	}

	if toStatusCode == "VOID" {
		// A credit memo issued from this payment holds part of its money, and
		// voiding the payment would leave that credit backed by nothing.
		if credited > 0 {
			return nil, ClientError{Msg: "Cannot void a payment that has credit memos issued from it; void or delete those credit memos first."}
		}
		// Likewise for money already refunded out of it.
		if refunded > 0 {
			return nil, ClientError{Msg: "Cannot void a payment that has been refunded; unapply or void the refund first."}
		}
		// ORDER BY invoice_id fixes a global lock order across invoices so two
		// concurrent VOID cascades touching the same two invoices can't lock
		// them in opposite orders and deadlock.
		rows, err := tx.Query(ctx, `SELECT invoice_id FROM payment_application WHERE payment_id = $1 AND application_deleted_at IS NULL ORDER BY invoice_id`, internalID)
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
				UPDATE payment_application SET application_deleted_at = NOW(), application_deleted_by = $1
				WHERE payment_id = $2 AND invoice_id = $3 AND application_deleted_at IS NULL`,
				actorOrSystem(actorEmployeeID), internalID, invInternalID); err != nil {
				return nil, fmt.Errorf("cascade-unapply: %w", err)
			}
			if err := invoice.RecomputeBalance(ctx, tx, li, "unapply", actorEmployeeID); err != nil {
				return nil, err
			}
		}
		if len(invoiceInternalIDs) > 0 {
			// Every live application on this payment was just reversed above, so
			// the payment's own rollup needs recomputing too. recomputePayment
			// needs the payment's amount (not yet in scope here), so load it first.
			var amt float64
			if err := tx.QueryRow(ctx, `SELECT payment_amount FROM payment WHERE payment_id = $1`, internalID).Scan(&amt); err != nil {
				return nil, fmt.Errorf("reload payment amount: %w", err)
			}
			if err := recomputePayment(ctx, tx, internalID, amt, actorEmployeeID); err != nil {
				return nil, err
			}
		}
	}

	if _, err := tx.Exec(ctx, `
		UPDATE payment SET payment_status = $1, payment_approval_status = $2, payment_approved_by = NULL,
			payment_updated_at = NOW(), payment_updated_by = $3, payment_record_version = payment_record_version + 1
		WHERE payment_id = $4`, toStatusID, newApprovalStatus, nullableInt(actorEmployeeID), internalID); err != nil {
		return nil, fmt.Errorf("update payment status: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO payment_history (payment_id, from_status_id, to_status_id, action, actor_employee_id)
		VALUES ($1, $2, $3, 'transition', $4)`, internalID, curStatusID, toStatusID, nullableInt(actorEmployeeID)); err != nil {
		return nil, fmt.Errorf("insert payment transition history: %w", err)
	}
	// Any move takes the payment out of the state a Reject left it in.
	if err := approvalchain.ClearRejection(ctx, tx, typeID, internalID); err != nil {
		return nil, err
	}

	// The ledger entry commits or rolls back with the status change itself.
	if err := syncLedger(ctx, tx, internalID, actorEmployeeID, curStatusCode); err != nil {
		return nil, err
	}
	if err := auditTx(ctx, tx, auditTransition, id, nil, employeeExtra(actorEmployeeID)); err != nil {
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

// notifyCreated best-effort-notifies the actor who created a new payment
// that the creation succeeded.
func notifyCreated(ctx context.Context, pool *pgxpool.Pool, uuid string, internalID, actorEmployeeID int) {
	cfg := moduleConfig()
	approvalchain.NotifyCreated(ctx, pool, approvalchain.EventContext{
		Table: cfg.Record.Table, IDColumn: cfg.Record.IDColumn, NumberColumn: cfg.Record.NumberColumn,
		InternalID: internalID, ActorEmployeeID: actorEmployeeID,
		Resource: cfg.Resource, DisplayName: cfg.DisplayName, RecordUUID: uuid,
	})
}

// notifyDeleted best-effort-notifies the actor who deleted a payment, and its
// owner, that the soft delete succeeded.
func notifyDeleted(ctx context.Context, pool *pgxpool.Pool, uuid string, internalID, actorEmployeeID int) {
	cfg := moduleConfig()
	approvalchain.NotifyDeleted(ctx, pool, approvalchain.EventContext{
		Table: cfg.Record.Table, IDColumn: cfg.Record.IDColumn, NumberColumn: cfg.Record.NumberColumn, OwnerColumn: cfg.Record.OwnerColumn,
		InternalID: internalID, ActorEmployeeID: actorEmployeeID,
		Resource: cfg.Resource, DisplayName: cfg.DisplayName, RecordUUID: uuid,
	})
}
