package hubspot

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// drainBatch is how many queued contacts one drain takes; the rest wait for the next.
	drainBatch = 200
	// maxEventAttempts stops one contact that always fails from being retried forever.
	maxEventAttempts = 5
	// eventRetention is how long processed events are kept.
	eventRetention = 14 * 24 * time.Hour
)

// queuedEvent is one pending row. ReceivedAt identifies the version that was read:
// an event arriving while the contact is being pulled bumps it, so the row stays
// pending and the newer change is pulled too.
type queuedEvent struct {
	ID         int64
	HSID       string
	MergedInto string
	ReceivedAt time.Time
}

// QueueWebhookEvents records contacts to pull and returns how many were queued.
// Contacts StoneSuite has no record for are dropped, as are events for a HubSpot
// account this tenant is no longer connected to.
func QueueWebhookEvents(ctx context.Context, pool *pgxpool.Pool, events []WebhookEvent) (int, error) {
	queued := 0
	for _, e := range events {
		tag, err := pool.Exec(ctx, `
			INSERT INTO hs_webhook_event (hs_id, merged_into)
			SELECT $1::text, $2::text
			WHERE EXISTS (SELECT 1 FROM hs_entity_map WHERE object_type = $3 AND hs_id = $1::text)
			  AND EXISTS (SELECT 1 FROM hs_connection WHERE id = 1 AND hub_id::text = $4::text)
			ON CONFLICT (hs_id) WHERE processed_at IS NULL DO UPDATE SET
				merged_into = COALESCE(NULLIF(EXCLUDED.merged_into, ''), hs_webhook_event.merged_into),
				received_at = clock_timestamp(), attempts = 0`,
			e.HSID, e.MergedInto, ObjectContact, e.HubID)
		if err != nil {
			return queued, fmt.Errorf("hubspot: queue webhook event: %w", err)
		}
		queued += int(tag.RowsAffected())
	}
	return queued, nil
}

func pendingEvents(ctx context.Context, pool *pgxpool.Pool) ([]queuedEvent, error) {
	rows, err := pool.Query(ctx, `
		SELECT id, hs_id, merged_into, received_at FROM hs_webhook_event
		WHERE processed_at IS NULL AND attempts < $1
		ORDER BY received_at, id LIMIT $2`, maxEventAttempts, drainBatch)
	if err != nil {
		return nil, fmt.Errorf("hubspot: list webhook events: %w", err)
	}
	defer rows.Close()
	var out []queuedEvent
	for rows.Next() {
		var e queuedEvent
		if err := rows.Scan(&e.ID, &e.HSID, &e.MergedInto, &e.ReceivedAt); err != nil {
			return nil, fmt.Errorf("hubspot: scan webhook event: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// closeEvent marks one event done, or counts a failed attempt so it is tried again.
func closeEvent(ctx context.Context, pool *pgxpool.Pool, e queuedEvent, failure error) error {
	var err error
	if failure != nil {
		_, err = pool.Exec(ctx, `UPDATE hs_webhook_event SET attempts = attempts + 1, last_error = $2 WHERE id = $1`,
			e.ID, truncate(failure.Error()))
	} else {
		_, err = pool.Exec(ctx, `UPDATE hs_webhook_event SET processed_at = NOW(), last_error = ''
			WHERE id = $1 AND received_at = $2`, e.ID, e.ReceivedAt)
	}
	if err != nil {
		return fmt.Errorf("hubspot: close webhook event: %w", err)
	}
	return nil
}

// fatalPull reports an error that concerns the whole run, not one contact.
func fatalPull(err error) bool {
	return errors.Is(err, ErrReauthRequired) || errors.Is(err, ErrNotConnected) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// DrainWebhookEvents pulls every queued contact change into StoneSuite. With
// automatic sync off, or while nobody is connected, the events stay queued for the
// next Sync now. A sync already running is waited for; if it outlasts the wait the
// events stay queued for the next run.
func (s *Service) DrainWebhookEvents(ctx context.Context, pool *pgxpool.Pool) (PullResult, error) {
	var res PullResult
	on, err := autoSyncOn(ctx, pool)
	if err != nil || !on {
		return res, err
	}
	err = retryWhileBusy(ctx, func() error {
		events, err := pendingEvents(ctx, pool)
		if err != nil || len(events) == 0 {
			return err
		}
		release, err := lockSync(ctx, pool)
		if err != nil {
			return err
		}
		defer release()
		a, custom, err := s.prepare(ctx, pool)
		if err != nil {
			return err
		}
		res, err = s.drain(ctx, pool, a, custom)
		return err
	})
	if errors.Is(err, ErrSyncInProgress) || errors.Is(err, ErrNotConnected) {
		return res, nil
	}
	return res, err
}

// drain pulls the queued contacts. The caller holds the sync lock. One contact
// failing does not stop the others.
func (s *Service) drain(ctx context.Context, pool *pgxpool.Pool, a *api, custom bool) (PullResult, error) {
	var total PullResult
	events, err := pendingEvents(ctx, pool)
	if err != nil || len(events) == 0 {
		return total, err
	}
	for _, e := range events {
		res, pullErr := s.pullContact(ctx, pool, a, e, custom)
		total.Received += res.Received
		total.Skipped += res.Skipped
		if pullErr != nil {
			if fatalPull(pullErr) {
				return total, pullErr
			}
			total.Failed++
			s.logQuiet(ctx, pool, LogEntry{ObjectType: ObjectContact, Direction: DirectionPull, HSID: e.HSID,
				Status: StatusError, Message: pullErr.Error()})
		}
		if err := closeEvent(ctx, pool, e, pullErr); err != nil {
			return total, err
		}
	}
	if _, err := pool.Exec(ctx, `DELETE FROM hs_webhook_event WHERE processed_at < $1`, s.now().Add(-eventRetention)); err != nil {
		return total, fmt.Errorf("hubspot: purge webhook events: %w", err)
	}
	return total, nil
}
