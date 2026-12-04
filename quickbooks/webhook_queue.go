package quickbooks

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// drainBatch is how many pending events one drain takes. A webhook's own
	// request drains at most this many so the response stays quick; the next
	// request or the daily tick picks up the rest.
	drainBatch = 200
	// maxEventAttempts is how often one event is retried before it is given up on,
	// until a new change to the same record arrives. This only stops one poisonous
	// event blocking the queue.
	maxEventAttempts = 5
	// eventRetention is how long processed events are kept for the audit trail.
	eventRetention = 14 * 24 * time.Hour
)

// QueueWebhookEvents records events for later pulling and returns how many rows are
// now pending. Repeat events for the same record collapse onto the one pending row,
// so a record edited five times in a burst still costs one pull. A new change also
// resets that row's attempts, so a record given up on after earlier failures is
// pulled again.
func QueueWebhookEvents(ctx context.Context, pool *pgxpool.Pool, events []WebhookEvent) (int, error) {
	queued := 0
	for _, e := range events {
		var lastUpdated any
		if !e.LastUpdated.IsZero() {
			lastUpdated = e.LastUpdated
		}
		tag, err := pool.Exec(ctx, `
			INSERT INTO qbo_webhook_event (realm_id, entity_type, qbo_id, operation, last_updated)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (entity_type, qbo_id) WHERE processed_at IS NULL
			DO UPDATE SET operation = EXCLUDED.operation,
				last_updated = GREATEST(qbo_webhook_event.last_updated, EXCLUDED.last_updated),
				received_at = NOW(), attempts = 0, last_error = ''`,
			e.RealmID, e.EntityType, e.QBOID, e.Operation, lastUpdated)
		if err != nil {
			return queued, fmt.Errorf("quickbooks: queue webhook event: %w", err)
		}
		queued += int(tag.RowsAffected())
	}
	return queued, nil
}

// PendingWebhookEvents returns the events still to be pulled, oldest first, in the
// order AutoSync applies entity types.
func PendingWebhookEvents(ctx context.Context, pool *pgxpool.Pool, limit int) ([]WebhookEvent, []int64, error) {
	if limit <= 0 {
		limit = drainBatch
	}
	rows, err := pool.Query(ctx, `
		SELECT id, realm_id, entity_type, qbo_id, operation, last_updated
		FROM qbo_webhook_event
		WHERE processed_at IS NULL AND attempts < $1
		ORDER BY received_at, id LIMIT $2`, maxEventAttempts, limit)
	if err != nil {
		return nil, nil, fmt.Errorf("quickbooks: list webhook events: %w", err)
	}
	defer rows.Close()
	var (
		events []WebhookEvent
		ids    []int64
	)
	for rows.Next() {
		var (
			id          int64
			e           WebhookEvent
			lastUpdated *time.Time
		)
		if err := rows.Scan(&id, &e.RealmID, &e.EntityType, &e.QBOID, &e.Operation, &lastUpdated); err != nil {
			return nil, nil, fmt.Errorf("quickbooks: scan webhook event: %w", err)
		}
		if lastUpdated != nil {
			e.LastUpdated = *lastUpdated
		}
		events = append(events, e)
		ids = append(ids, id)
	}
	return events, ids, rows.Err()
}

// markWebhookEvents closes the pending rows for the given records. A failed batch
// records the reason and counts an attempt instead, so it is tried again.
func markWebhookEvents(ctx context.Context, pool *pgxpool.Pool, entityType string, ids []string, failure error) error {
	if len(ids) == 0 {
		return nil
	}
	stmt := `UPDATE qbo_webhook_event SET processed_at = NOW(), attempts = attempts + 1, last_error = ''
		WHERE processed_at IS NULL AND entity_type = $1 AND qbo_id = ANY($2)`
	args := []any{entityType, ids}
	if failure != nil {
		stmt = `UPDATE qbo_webhook_event SET attempts = attempts + 1, last_error = $3
			WHERE processed_at IS NULL AND entity_type = $1 AND qbo_id = ANY($2)`
		msg := failure.Error()
		if len(msg) > maxLogMessage {
			msg = msg[:maxLogMessage]
		}
		args = append(args, msg)
	}
	if _, err := pool.Exec(ctx, stmt, args...); err != nil {
		return fmt.Errorf("quickbooks: close webhook events: %w", err)
	}
	return nil
}

// DrainWebhookEvents pulls every queued record into StoneSuite and returns what the
// pulls did. It is safe to call at any time and does nothing when the queue is empty,
// so both the webhook request and the daily tick can call it: whichever runs first
// clears the backlog.
//
// A sync already running (ErrSyncInProgress) is not an error — that run covers the
// same ground, so the events stay pending and the next drain picks up whatever is left.
func (s *Service) DrainWebhookEvents(ctx context.Context, pool *pgxpool.Pool) (SyncResult, error) {
	events, _, err := PendingWebhookEvents(ctx, pool, drainBatch)
	if err != nil || len(events) == 0 {
		return SyncResult{}, err
	}
	// One run per entity type, in AutoSync's order, so an invoice's customer and
	// items are linked before the invoice is pulled and the payments that settle
	// it come after.
	SortWebhookEvents(events)
	var (
		total  SyncResult
		order  []string
		byType = map[string][]string{}
	)
	for _, e := range events {
		if _, seen := byType[e.EntityType]; !seen {
			order = append(order, e.EntityType)
		}
		byType[e.EntityType] = append(byType[e.EntityType], e.QBOID)
	}
	for _, entityType := range order {
		ids := byType[entityType]
		res, runErr := s.PullByQBOID(ctx, pool, entityType, ids)
		total.add(res)
		if errors.Is(runErr, ErrSyncInProgress) {
			// Leave everything pending; the run in flight covers it.
			return total, nil
		}
		if markErr := markWebhookEvents(ctx, pool, entityType, ids, runErr); markErr != nil {
			return total, markErr
		}
		if runErr != nil {
			return total, fmt.Errorf("quickbooks: pull %s from webhook: %w", entityType, runErr)
		}
	}
	if err := purgeWebhookEvents(ctx, pool, s.now()); err != nil {
		return total, err
	}
	return total, nil
}

// purgeWebhookEvents drops processed events older than eventRetention.
func purgeWebhookEvents(ctx context.Context, pool *pgxpool.Pool, now time.Time) error {
	if _, err := pool.Exec(ctx,
		`DELETE FROM qbo_webhook_event WHERE processed_at IS NOT NULL AND processed_at < $1`,
		now.Add(-eventRetention)); err != nil {
		return fmt.Errorf("quickbooks: purge webhook events: %w", err)
	}
	return nil
}
