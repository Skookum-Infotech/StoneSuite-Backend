package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync/atomic"

	"github.com/jackc/pgx/v5"

	"stonesuite-backend/provenance"
)

// AuditEvent describes one audit row LogAuditFull wrote.
type AuditEvent struct {
	Action      string
	Resource    string
	ResourceID  string
	ActorUserID string // may be empty (several human write paths pass ""); the automation loop guard must use automation.IsSystemActor(ctx), never an empty actor
	Via         string // provenance channel (provenance.From(ctx)); "user" for direct human writes
}

// AuditObserver is told about every audit row LogAuditFull writes, after the
// insert succeeded. It is how one write hook re-indexes every module for the
// AI assistant (and feeds the automation outbox) without each module's
// controller knowing about either. It must be best-effort: the primary
// operation has already committed. A panic is recovered and logged.
type AuditObserver func(ctx context.Context, q Querier, ev AuditEvent)

// auditObservers is copy-on-write so LogAuditFull never takes a lock.
var auditObservers atomic.Pointer[[]AuditObserver]

// RegisterAuditObserver adds an observer at boot, before the server takes
// traffic. It is process-wide because audit writes carry no
// dependency-injection seam. A nil observer is ignored.
func RegisterAuditObserver(o AuditObserver) {
	if o == nil {
		return
	}
	for {
		old := auditObservers.Load()
		var next []AuditObserver
		if old != nil {
			next = append(next, *old...)
		}
		next = append(next, o)
		if auditObservers.CompareAndSwap(old, &next) {
			return
		}
	}
}

// resetAuditObservers clears the registry; tests only.
func resetAuditObservers() { auditObservers.Store(nil) }

// notifyAuditObservers runs every observer, isolating panics so one
// misbehaving observer cannot starve the others or fail the write.
func notifyAuditObservers(ctx context.Context, q Querier, ev AuditEvent) {
	obs := auditObservers.Load()
	if obs == nil {
		return
	}
	tx, inTx := q.(pgx.Tx)
	for _, o := range *obs {
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("audit observer panicked", "panic", r, "resource", ev.Resource, "action", ev.Action)
				}
			}()
			if !inTx {
				o(ctx, q, ev)
				return
			}
			runObserverInSavepoint(ctx, tx, o, ev)
		}()
	}
}

// auditObserverSavepoint names the savepoint wrapped around each observer that
// runs on a transaction.
const auditObserverSavepoint = "audit_observer"

// runObserverInSavepoint runs o on tx inside a savepoint so an observer whose
// SQL fails cannot abort the caller's transaction. pgx nested transactions are
// deliberately not used: their Commit marks them closed even on failure, so
// they could not be rolled back afterwards.
func runObserverInSavepoint(ctx context.Context, tx pgx.Tx, o AuditObserver, ev AuditEvent) {
	if _, err := tx.Exec(ctx, "SAVEPOINT "+auditObserverSavepoint); err != nil {
		slog.Warn("audit observer skipped: savepoint failed", "error", err, "resource", ev.Resource, "action", ev.Action)
		return
	}
	// A panic must still leave the savepoint resolved; the outer recover logs it.
	panicked := true
	defer func() {
		if panicked {
			rollbackObserverSavepoint(ctx, tx, ev)
		}
	}()
	o(ctx, tx, ev)
	panicked = false
	if _, err := tx.Exec(ctx, "RELEASE SAVEPOINT "+auditObserverSavepoint); err != nil {
		slog.Warn("audit observer aborted its statement; rolled back to savepoint", "error", err, "resource", ev.Resource, "action", ev.Action)
		rollbackObserverSavepoint(ctx, tx, ev)
	}
}

// rollbackObserverSavepoint undoes whatever the observer did and releases the savepoint.
func rollbackObserverSavepoint(ctx context.Context, tx pgx.Tx, ev AuditEvent) {
	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+auditObserverSavepoint); err != nil {
		slog.Warn("audit observer savepoint rollback failed", "error", err, "resource", ev.Resource, "action", ev.Action)
		return
	}
	if _, err := tx.Exec(ctx, "RELEASE SAVEPOINT "+auditObserverSavepoint); err != nil {
		slog.Warn("audit observer savepoint release failed", "error", err, "resource", ev.Resource, "action", ev.Action)
	}
}

// LogAuditFull writes one enriched row to the unified audit_logs table (the
// columns added by tenant migration 020): a before/after change record with
// request provenance. Called with a pool it is best-effort — callers log a
// failure but never surface it to the client, because auditing must not break
// the primary operation. Money modules instead call LogAuditTx inside the store
// transaction, where a failure rolls the write back.
//
// oldVal/newVal are marshalled to JSONB (nil → SQL NULL). ipAddress is cast to
// INET; an empty or unparseable string stores NULL. tableName names the mutated table (e.g.
// "customer") so the trail is filterable per entity. extraMeta keys are merged
// into the details JSONB alongside "new" (e.g. {"reason": "..."} for deletes).
func LogAuditFull(
	ctx context.Context, q Querier,
	actorUserID, action, resource, resourceID, tableName string,
	oldVal, newVal map[string]any,
	extraMeta map[string]any,
	ipAddress, sessionID, appVersion string,
) error {
	if unchangedSave(action, resource, oldVal, newVal, extraMeta) {
		return nil
	}
	var oldRaw, newRaw any
	if oldVal != nil {
		b, _ := json.Marshal(oldVal)
		oldRaw = b
	}
	if newVal != nil {
		b, _ := json.Marshal(newVal)
		newRaw = b
	}
	via := string(provenance.From(ctx))
	detailsMap := auditDetails(newVal, extraMeta, via)
	details, _ := json.Marshal(detailsMap)
	_, err := q.Exec(ctx, `
		INSERT INTO audit_logs (
			actor_user_id, action, resource, resource_id, details,
			table_name, old_value, new_value, ip_address, session_id, app_version)
		VALUES ($1,$2,$3,$4,$5::jsonb,$6,$7::jsonb,$8::jsonb,$9::inet,$10,$11)`,
		nullIfEmpty(actorUserID), action, resource, resourceID, details,
		nullIfEmpty(tableName), oldRaw, newRaw, nullIfEmpty(auditIP(ipAddress)),
		nullIfEmpty(sessionID), nullIfEmpty(appVersion))
	if err != nil {
		return fmt.Errorf("log audit (full): %w", err)
	}
	notifyAuditObservers(ctx, q, AuditEvent{
		Action: action, Resource: resource, ResourceID: resourceID, ActorUserID: actorUserID, Via: via,
	})
	return nil
}

// auditDetailsViaKey is the details JSONB key carrying non-user provenance.
const auditDetailsViaKey = "via"

// auditDetails builds the details JSONB map; "via" is added only for non-user
// provenance so rows written by direct human actions are unchanged.
func auditDetails(newVal, extraMeta map[string]any, via string) map[string]any {
	detailsMap := map[string]any{"new": newVal}
	for k, v := range extraMeta {
		detailsMap[k] = v
	}
	if via != string(provenance.User) {
		detailsMap[auditDetailsViaKey] = via
	}
	return detailsMap
}
