package salesforce

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/safego"
)

// ErrSyncInProgress means another Salesforce sync of this tenant is already running.
var ErrSyncInProgress = errors.New("salesforce: a sync is already running")

// syncLockKey is the Postgres advisory-lock key serialising Salesforce syncs. Each
// tenant has its own database, so one constant key is enough.
const syncLockKey int64 = 0x53465053 // "SFPS"

// maxAutoRounds bounds how many MaxPushPerRun batches one automatic sync sends.
const maxAutoRounds = 5

// An unattended run that meets another one waits for it: busyTries looks, busyWait
// apart.
const (
	busyTries = 12
	busyWait  = 5 * time.Second
)

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// retryWhileBusy runs fn again while it answers ErrSyncInProgress, up to busyTries.
func retryWhileBusy(ctx context.Context, fn func() error) error {
	for try := 1; ; try++ {
		err := fn()
		if !errors.Is(err, ErrSyncInProgress) || try == busyTries {
			return err
		}
		if err := sleepCtx(ctx, busyWait); err != nil {
			return err
		}
	}
}

// lockSync takes the sync lock on a dedicated connection and returns a release
// function. Two overlapping pushes of a new record would both create its Lead.
func lockSync(ctx context.Context, pool *pgxpool.Pool) (release func(), err error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("salesforce: acquire connection: %w", err)
	}
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, syncLockKey).Scan(&got); err != nil {
		conn.Release()
		return nil, fmt.Errorf("salesforce: take sync lock: %w", err)
	}
	if !got {
		conn.Release()
		return nil, ErrSyncInProgress
	}
	return func() {
		// Unlock on a fresh context: the request's may already be cancelled.
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, syncLockKey)
		conn.Release()
	}, nil
}

// SetAutoSync switches automatic syncing on or off for the tenant's connection.
func (s *Service) SetAutoSync(ctx context.Context, pool *pgxpool.Pool, enabled bool) error {
	tag, err := pool.Exec(ctx, `UPDATE sf_connection SET auto_sync = $1, updated_at = NOW() WHERE id = 1`, enabled)
	if err != nil {
		return fmt.Errorf("salesforce: set auto sync: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotConnected
	}
	return nil
}

// autoSyncOn reports whether the tenant is connected with automatic syncing on.
func autoSyncOn(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	var on bool
	err := pool.QueryRow(ctx, `SELECT auto_sync FROM sf_connection WHERE id = 1`).Scan(&on)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("salesforce: read auto sync: %w", err)
	}
	return on, nil
}

const (
	// triggerDelay is how long a change waits before pushing, so a burst of saves
	// (create, then a status change, then an edit) becomes one push.
	triggerDelay = 5 * time.Second
	// triggerRunTimeout bounds one triggered push (up to maxAutoRounds batches).
	triggerRunTimeout = 10 * time.Minute
)

// AutoSyncTrigger pushes leads, prospects and customers to Salesforce shortly
// after they change. Calls for the same tenant database are coalesced: while one
// is waiting or running, further calls only ask for one more run afterwards. The
// work happens in the background, so it never slows the save. A change missed
// because the machine stopped first goes out with the next change or Sync now,
// since every run pushes everything that changed since its last push.
//
// This is hubspot.AutoSyncTrigger (itself copied from quickbooks.AutoSyncTrigger)
// with Salesforce's run.
type AutoSyncTrigger struct {
	ctx    context.Context
	cancel context.CancelFunc
	run    func(ctx context.Context, pool *pgxpool.Pool) error
	delay  time.Duration

	mu     sync.Mutex
	active map[*pgxpool.Pool]*triggerState
	wg     sync.WaitGroup
}

// triggerState is one tenant's pending work; again means "run once more after this one".
type triggerState struct{ again bool }

// NewAutoSyncTrigger builds a trigger that pushes through svc. Stop it at shutdown.
func NewAutoSyncTrigger(svc *Service) *AutoSyncTrigger {
	return newAutoSyncTrigger(svc.AutoSync, triggerDelay)
}

func newAutoSyncTrigger(run func(context.Context, *pgxpool.Pool) error, delay time.Duration) *AutoSyncTrigger {
	ctx, cancel := context.WithCancel(context.Background())
	return &AutoSyncTrigger{ctx: ctx, cancel: cancel, run: run, delay: delay, active: map[*pgxpool.Pool]*triggerState{}}
}

// Trigger asks for a push of the tenant database behind pool. A nil trigger ignores it.
func (a *AutoSyncTrigger) Trigger(pool *pgxpool.Pool) {
	if a == nil || pool == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if st, ok := a.active[pool]; ok {
		st.again = true
		return
	}
	st := &triggerState{}
	a.active[pool] = st
	a.wg.Add(1)
	safego.Go(a.ctx, "salesforce.auto_sync", func() {
		defer a.wg.Done()
		a.loop(pool, st)
	})
}

// loop waits, pushes, and repeats while changes arrived during the run.
func (a *AutoSyncTrigger) loop(pool *pgxpool.Pool, st *triggerState) {
	for {
		select {
		case <-a.ctx.Done():
			a.finish(pool)
			return
		case <-time.After(a.delay):
		}
		a.mu.Lock()
		st.again = false
		a.mu.Unlock()

		ctx, cancel := context.WithTimeout(a.ctx, triggerRunTimeout)
		if err := a.run(ctx, pool); err != nil {
			slog.Warn("salesforce triggered sync failed", "err", err)
		}
		cancel()

		a.mu.Lock()
		if !st.again {
			delete(a.active, pool)
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()
	}
}

func (a *AutoSyncTrigger) finish(pool *pgxpool.Pool) {
	a.mu.Lock()
	delete(a.active, pool)
	a.mu.Unlock()
}

// Stop cancels waiting pushes and blocks until running ones have exited.
func (a *AutoSyncTrigger) Stop() {
	a.cancel()
	a.wg.Wait()
}

// AutoSync is the unattended sync run shortly after a lead, prospect or customer
// changes, and on the daily tick. It sends every changed record in batches of
// MaxPushPerRun while batches keep making progress. It does nothing, without
// error, when the tenant is not connected, has switched automatic sync off, or
// another sync outlasts the wait for it; an expired connection is logged and
// left for a person to reconnect.
func (s *Service) AutoSync(ctx context.Context, pool *pgxpool.Pool) error {
	on, err := autoSyncOn(ctx, pool)
	if err != nil || !on {
		return err
	}
	for round := 0; round < maxAutoRounds; round++ {
		var res SyncResult
		err := retryWhileBusy(ctx, func() (err error) {
			res, err = s.SyncAll(ctx, pool)
			return err
		})
		switch {
		case errors.Is(err, ErrSyncInProgress), errors.Is(err, ErrNotConnected):
			return nil
		case errors.Is(err, ErrReauthRequired):
			slog.WarnContext(ctx, "salesforce automatic sync skipped: connection expired, reconnect required")
			return nil
		case err != nil:
			return err
		}
		if res.Remaining == 0 || res.Created+res.Updated == 0 {
			return nil
		}
	}
	return nil
}
