package ramp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// MaxPushPerRun bounds one Sync now; the rest go on the next run.
const MaxPushPerRun = 100

// SyncResult is what one Sync now did.
type SyncResult struct {
	Created   int `json:"created"`   // drafts made in Ramp
	Updated   int `json:"updated"`   // drafts brought up to date, or linked
	Imported  int `json:"imported"`  // bills brought in from Ramp
	Checked   int `json:"checked"`   // linked bills read again
	Failed    int `json:"failed"`    // see the activity list
	Remaining int `json:"remaining"` // bills left to send on the next run
}

// SyncAll brings in new Ramp bills, reads the open linked ones again, then sends the
// StoneSuite bills Ramp does not have. One bill failing does not stop the run: it is
// counted and written to the log.
func (s *Service) SyncAll(ctx context.Context, pool *pgxpool.Pool) (SyncResult, error) {
	var res SyncResult
	release, err := lockSync(ctx, pool)
	if err != nil {
		return res, err
	}
	defer release()
	a, conn, err := s.prepare(ctx, pool)
	if err != nil {
		return res, err
	}
	started := a.s.now()
	if err := a.pullChanges(ctx, conn, &res); err != nil {
		return res, err
	}
	if err := closeEvents(ctx, pool, started, a.s.now()); err != nil {
		return res, err
	}
	ids, err := billsToSend(ctx, pool, conn.Since)
	if err != nil {
		return res, err
	}
	if len(ids) > MaxPushPerRun {
		res.Remaining = len(ids) - MaxPushPerRun
		ids = ids[:MaxPushPerRun]
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		out, err := a.pushLogged(ctx, conn, id)
		switch {
		case err != nil:
			res.Failed++
		case out.Action == ActionCreated:
			res.Created++
		case out.Action != ActionUnchanged:
			res.Updated++
		}
	}
	return res, nil
}

// prepare resolves the connection for one run, failing early when it cannot be used.
func (s *Service) prepare(ctx context.Context, pool *pgxpool.Pool) (*api, connection, error) {
	if _, err := s.accessToken(ctx, pool, false); err != nil {
		return nil, connection{}, err
	}
	conn, err := loadConnection(ctx, pool)
	if err != nil {
		return nil, connection{}, err
	}
	return &api{s: s, pool: pool}, conn, nil
}

// pullChanges is everything that comes from Ramp: new bills, then the open linked ones.
func (a *api) pullChanges(ctx context.Context, conn connection, res *SyncResult) error {
	if err := a.importNewBills(ctx, conn, a.s.now(), res); err != nil {
		return err
	}
	links, err := openBillLinks(ctx, a.pool, maxChecksPerRun)
	if err != nil {
		return err
	}
	for _, link := range links {
		if err := ctx.Err(); err != nil {
			return err
		}
		res.Checked++
		if err := a.checkLinked(ctx, conn, link); err != nil {
			res.Failed++
			a.checkFailed(ctx, link, err)
		}
	}
	return nil
}

// checkFailed flags a linked bill that could not be checked.
func (a *api) checkFailed(ctx context.Context, link billLink, cause error) {
	a.warn(ctx, &link, a.billLabel(ctx, link.LocalID)+": "+plain(cause))
	if err := setProblem(ctx, a.pool, link.LocalID, link.Problem); err != nil {
		slog.Warn("ramp bill problem not saved", "err", err)
	}
}

// SyncRecord syncs one vendor bill now: a linked one is read from Ramp, and an
// approved, unpaid one Ramp does not have yet is sent as a draft.
func (s *Service) SyncRecord(ctx context.Context, pool *pgxpool.Pool, uuid string) (RecordResult, error) {
	release, err := lockSync(ctx, pool)
	if err != nil {
		return RecordResult{}, err
	}
	defer release()
	a, conn, err := s.prepare(ctx, pool)
	if err != nil {
		return RecordResult{}, err
	}
	link, linked, err := findBillLink(ctx, pool, "local_id", uuid)
	if err != nil {
		return RecordResult{}, err
	}
	if linked {
		if err := a.checkLinked(ctx, conn, link); err != nil {
			a.checkFailed(ctx, link, err)
			return RecordResult{}, fmt.Errorf("ramp: check bill: %w", err)
		}
	}
	ok, err := maySend(ctx, pool, uuid)
	if err != nil {
		return RecordResult{}, err
	}
	if ok {
		return a.pushLogged(ctx, conn, uuid)
	}
	if linked {
		return RecordResult{Action: ActionUnchanged, RampID: link.rampID()}, nil
	}
	if _, err := loadLocalBill(ctx, pool, uuid); err != nil {
		return RecordResult{}, err
	}
	return RecordResult{}, ErrNothingToSync
}

// SyncVendor sends one vendor to Ramp now, or confirms it is there.
func (s *Service) SyncVendor(ctx context.Context, pool *pgxpool.Pool, uuid string) (RecordResult, error) {
	release, err := lockSync(ctx, pool)
	if err != nil {
		return RecordResult{}, err
	}
	defer release()
	a, _, err := s.prepare(ctx, pool)
	if err != nil {
		return RecordResult{}, err
	}
	id, action, err := a.ensureVendor(ctx, uuid)
	entry := LogEntry{ObjectType: ObjectVendor, Direction: DirectionPush, LocalID: uuid, RampID: id, Status: StatusOK}
	switch {
	case errors.Is(err, ErrRecordNotFound):
		return RecordResult{}, err
	case err != nil:
		entry.Status, entry.Message = StatusError, plain(err)
		logQuiet(ctx, pool, entry)
		return RecordResult{}, err
	}
	switch action {
	case ActionCreated:
		entry.Message = "Created a vendor in Ramp"
	case ActionUpdated:
		entry.Message = "Set the vendor's state in Ramp"
	default:
		entry.Message = "Linked a vendor to Ramp"
	}
	logQuiet(ctx, pool, entry)
	return RecordResult{Action: action, RampID: id}, nil
}

// lookInterval is how often someone opening vendor bills may make StoneSuite look at Ramp.
const lookInterval = 2 * time.Minute

// PullIfDue brings in what changed in Ramp when someone opens vendor bills. It looks at
// most once per lookInterval, and not at all while automatic sync is off. changed says
// whether the page should load its records again.
func (s *Service) PullIfDue(ctx context.Context, pool *pgxpool.Pool) (changed bool, err error) {
	tag, err := pool.Exec(ctx, `UPDATE ramp_connection SET looked_at = $1
		WHERE id = 1 AND auto_sync AND (looked_at IS NULL OR looked_at < $2)`, s.now(), s.now().Add(-lookInterval))
	if err != nil {
		return false, fmt.Errorf("ramp: claim look: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	release, err := lockSync(ctx, pool)
	if errors.Is(err, ErrSyncInProgress) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer release()
	a, conn, err := s.prepare(ctx, pool)
	if err != nil {
		return false, err
	}
	// The log only grows when something happened, which is what a page cares about.
	before, err := lastLogID(ctx, pool)
	if err != nil {
		return false, err
	}
	var res SyncResult
	started := s.now()
	if err := a.pullChanges(ctx, conn, &res); err != nil {
		return false, err
	}
	if err := closeEvents(ctx, pool, started, s.now()); err != nil {
		return false, err
	}
	after, err := lastLogID(ctx, pool)
	return after != before, err
}

func lastLogID(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	var id int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(MAX(id), 0) FROM ramp_sync_log`).Scan(&id); err != nil {
		return 0, fmt.Errorf("ramp: read sync log position: %w", err)
	}
	return id, nil
}
