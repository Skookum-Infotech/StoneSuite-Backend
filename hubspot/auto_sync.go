package hubspot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrSyncInProgress means another HubSpot sync of this tenant is already running.
var ErrSyncInProgress = errors.New("hubspot: a sync is already running")

// syncLockKey is the Postgres advisory-lock key serialising HubSpot syncs. Each
// tenant has its own database, so one constant key is enough.
const syncLockKey int64 = 0x48535053 // "HSPS"

// maxAutoRounds bounds how many MaxPushPerRun batches one automatic sync sends.
const maxAutoRounds = 5

// An unattended run that meets another one waits for it: busyTries looks, busyWait
// apart. Both directions share the lock, so the run in the way may well be a pull
// that will not send this run's change.
const (
	busyTries = 12
	busyWait  = 5 * time.Second
)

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
// function. Two overlapping pushes of a new record would both create its contact.
func lockSync(ctx context.Context, pool *pgxpool.Pool) (release func(), err error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("hubspot: acquire connection: %w", err)
	}
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, syncLockKey).Scan(&got); err != nil {
		conn.Release()
		return nil, fmt.Errorf("hubspot: take sync lock: %w", err)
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
	tag, err := pool.Exec(ctx, `UPDATE hs_connection SET auto_sync = $1, updated_at = NOW() WHERE id = 1`, enabled)
	if err != nil {
		return fmt.Errorf("hubspot: set auto sync: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotConnected
	}
	return nil
}

// autoSyncOn reports whether the tenant is connected with automatic syncing on.
func autoSyncOn(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	var on bool
	err := pool.QueryRow(ctx, `SELECT auto_sync FROM hs_connection WHERE id = 1`).Scan(&on)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("hubspot: read auto sync: %w", err)
	}
	return on, nil
}

// AutoSync is the unattended sync run shortly after a lead, prospect or customer
// changes, and on the daily tick. It pulls HubSpot's edits, then sends every changed
// record in batches of MaxPushPerRun while batches keep making progress. It does
// nothing, without error, when the tenant is not connected, has switched automatic
// sync off, or another sync outlasts the wait for it (the next change or the daily
// tick picks the record up); an expired
// connection is logged and left for a person to reconnect.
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
			slog.WarnContext(ctx, "hubspot automatic sync skipped: connection expired, reconnect required")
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
