// approvalchain/settle.go
package approvalchain

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/workflow"
)

// SettleSatisfiedGates finalizes every record of cfg still waiting at
// statusCode whose existing sign-offs already satisfy that status's quorum,
// and reports how many it advanced.
//
// Quorum is only ever compared at the moment a sign-off is recorded (see
// Approve), so shrinking a status's approver set leaves records stranded
// behind it: two approvers configured, one signs off, then an admin removes
// the other. Required drops to 1, the record already has 1 -- but nothing
// re-ran the comparison, so its stored approval-status column stays "pending".
// GetInfo then reports it gated with every listed approver already approved
// (nobody left to ask) and CheckTransitionGate keeps blocking every move,
// since both read that column. The record cannot move and no approver can
// unblock it; only a super admin override could. Calling this right after the
// approver set changes closes that window at its source.
//
// Only records that have *earned* their sign-offs advance:
//   - required == 0 (every approver removed) leaves records alone. They are no
//     longer gated, so they are free to move on manually, and advancing them
//     here would record an approval nobody actually gave.
//   - an orphaned gate (approvers configured, none able to act) stays shut,
//     matching RequiredApprovals' fail-closed rule.
//
// Each record is settled in its own transaction and re-checked under FOR
// UPDATE, so a concurrent Approve or Transition either loses the row or is
// seen by it -- never both. A failure on one record aborts the sweep and is
// returned with the count settled so far; the approver change itself has
// already committed by then, so callers log rather than fail their request.
func SettleSatisfiedGates(ctx context.Context, pool *pgxpool.Pool, cfg ModuleConfig, statusCode string) (int, error) {
	gate, ok := cfg.GateFor(statusCode)
	if !ok {
		return 0, nil
	}
	recordTypeID, err := recordTypeIDByCode(ctx, pool, cfg.RecordTypeCode)
	if err != nil {
		return 0, err
	}
	statusID, _, err := statusIDAndLabelByCode(ctx, pool, recordTypeID, statusCode)
	if err != nil {
		return 0, err
	}
	configured, live, err := approverCounts(ctx, pool, cfg.ApproverTable, recordTypeID, statusID)
	if err != nil {
		return 0, err
	}
	required := RequiredApprovals(configured, live)
	if !settleableGate(configured, live) {
		return 0, nil
	}

	stranded, err := pendingRecordsAt(ctx, pool, cfg, statusID)
	if err != nil {
		return 0, err
	}

	settled := 0
	for _, rec := range stranded {
		done, err := settleOne(ctx, pool, cfg, gate, recordTypeID, statusID, required, rec)
		if err != nil {
			return settled, err
		}
		if done {
			settled++
		}
	}
	return settled, nil
}

// settleableGate reports whether a status's current approver configuration is
// one whose records can be settled at all.
//
// A gate nobody is configured on (required == 0) is excluded because its
// records are no longer gated: they are free to move on, and advancing them
// would record an approval nobody gave. An orphaned gate -- approvers
// configured, none able to act -- is excluded because it fails closed by
// design (see RequiredApprovals), so only a super admin override may clear it.
func settleableGate(configured, live int) bool {
	return RequiredApprovals(configured, live) > 0 && !IsOrphaned(configured, live)
}

// strandedRecord is one candidate for settling: a record of cfg's table
// sitting at the gated status with a pending approval status.
type strandedRecord struct {
	internalID int
	uuid       string
}

// pendingRecordsAt lists cfg's live records currently at statusID whose
// approval is still pending. A rejected record is deliberately not included:
// it has to be edited and resubmitted, quorum or no quorum.
func pendingRecordsAt(ctx context.Context, pool *pgxpool.Pool, cfg ModuleConfig, statusID int) ([]strandedRecord, error) {
	rec := cfg.Record
	rows, err := pool.Query(ctx, fmt.Sprintf(
		`SELECT %s, %s FROM %s WHERE %s = $1 AND %s = $2 AND %s IS NULL`,
		rec.IDColumn, rec.UUIDColumn, rec.Table, rec.StatusColumn, rec.ApprovalStatusColumn, rec.DeletedAtColumn,
	), statusID, StatusPending)
	if err != nil {
		return nil, fmt.Errorf("list pending %s at gate: %w", rec.Table, err)
	}
	defer rows.Close()
	var out []strandedRecord
	for rows.Next() {
		var r strandedRecord
		if err := rows.Scan(&r.internalID, &r.uuid); err != nil {
			return nil, fmt.Errorf("scan pending %s at gate: %w", rec.Table, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending %s at gate: %w", rec.Table, err)
	}
	return out, nil
}

// settleOne advances a single stranded record if its sign-offs meet required,
// in its own transaction. Reports whether it advanced.
func settleOne(
	ctx context.Context, pool *pgxpool.Pool, cfg ModuleConfig, gate Gate,
	recordTypeID, statusID, required int, rec strandedRecord,
) (bool, error) {
	spec := cfg.Record
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin settle %s: %w", spec.Table, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Re-read under the row lock: the record may have been approved,
	// transitioned, rejected or deleted since pendingRecordsAt listed it.
	var curStatusID int
	var approvalStatus string
	err = tx.QueryRow(ctx, fmt.Sprintf(
		`SELECT %s, %s FROM %s WHERE %s = $1 AND %s IS NULL FOR UPDATE`,
		spec.StatusColumn, spec.ApprovalStatusColumn, spec.Table, spec.IDColumn, spec.DeletedAtColumn,
	), rec.internalID).Scan(&curStatusID, &approvalStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("load %s for settle: %w", spec.Table, err)
	}
	if curStatusID != statusID || approvalStatus != StatusPending {
		return false, nil
	}

	approved, err := signOffCount(ctx, tx, cfg.ApprovalTable, cfg.ApproverTable, spec.IDColumn, recordTypeID, rec.internalID, statusID)
	if err != nil {
		return false, err
	}
	if approved < required {
		return false, nil
	}

	// Credit the sign-off that completed quorum, so the record's approved-by
	// column names an approver who actually approved it rather than whoever
	// edited the approver list.
	actor, err := lastSignOff(ctx, tx, cfg, spec.IDColumn, recordTypeID, rec.internalID, statusID)
	if err != nil {
		return false, err
	}
	// "approve" is the only sign-off action every module's history-action CHECK
	// constraint accepts (requisition_history, for one, has no
	// "approve_override"), so the settle reuses it rather than introducing a
	// value that would fail at INSERT on some modules.
	if err := finalize(ctx, tx, cfg, recordTypeID, rec.internalID, statusID, gate.TargetStatusCode, actor, "approve"); err != nil {
		return false, err
	}
	if err := runAuditTx(ctx, tx, cfg, rec.internalID, rec.uuid, auditActionApprove); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit settle %s: %w", spec.Table, err)
	}
	notifyApproved(ctx, pool, cfg, rec.uuid, rec.internalID, actor)
	return true, nil
}

// lastSignOff returns the employee whose sign-off landed most recently among
// the approvers still live and configured for this gate, or 0 when there is
// none (finalize stores 0 as NULL).
func lastSignOff(
	ctx context.Context, q workflow.Querier, cfg ModuleConfig,
	idColumn string, recordTypeID, internalID, statusID int,
) (int, error) {
	var employeeID int
	err := q.QueryRow(ctx, fmt.Sprintf(`
		SELECT ap.approver_employee_id FROM %s ap
		WHERE ap.%s = $1 AND ap.record_status_id = $2
		  AND EXISTS(SELECT 1 FROM %s ea %s
			WHERE ea.record_type_id = $3 AND ea.record_status_id = ap.record_status_id
			  AND ea.approver_employee_id = ap.approver_employee_id AND ea.is_active)
		ORDER BY ap.approved_at DESC, ap.approver_employee_id DESC
		LIMIT 1`,
		cfg.ApprovalTable, idColumn, cfg.ApproverTable, LiveApproverJoin,
	), internalID, statusID, recordTypeID).Scan(&employeeID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("resolve last sign-off in %s: %w", cfg.ApprovalTable, err)
	}
	return employeeID, nil
}
