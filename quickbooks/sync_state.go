package quickbooks

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrSyncInProgress means another sync of this tenant is already running.
var ErrSyncInProgress = errors.New("a QuickBooks sync is already running")

// syncLockKey is the Postgres advisory-lock key serialising syncs. Each tenant
// has its own database, so one constant key is enough.
const syncLockKey int64 = 0x51424f53 // "QBOS"

// lockSync takes the sync lock on a dedicated connection and returns a release
// function. Two overlapping syncs would both create the same missing customer.
func lockSync(ctx context.Context, pool *pgxpool.Pool) (release func(), err error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: acquire connection: %w", err)
	}
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, syncLockKey).Scan(&got); err != nil {
		conn.Release()
		return nil, fmt.Errorf("quickbooks: take sync lock: %w", err)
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

// getCursor returns the pull cursor for an entity type, or the zero time.
func getCursor(ctx context.Context, pool *pgxpool.Pool, entityType string) (time.Time, error) {
	var t time.Time
	err := pool.QueryRow(ctx, `SELECT cursor_at FROM qbo_sync_state WHERE entity_type = $1`, entityType).Scan(&t)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("quickbooks: load sync cursor: %w", err)
	}
	return t, nil
}

func setCursor(ctx context.Context, pool *pgxpool.Pool, entityType string, t time.Time) error {
	if _, err := pool.Exec(ctx, `
		INSERT INTO qbo_sync_state (entity_type, cursor_at) VALUES ($1, $2)
		ON CONFLICT (entity_type) DO UPDATE SET cursor_at = EXCLUDED.cursor_at, updated_at = NOW()`,
		entityType, t); err != nil {
		return fmt.Errorf("quickbooks: save sync cursor: %w", err)
	}
	return nil
}

// holdsCursor reports whether a skipped record must keep the pull cursor where it
// was. A QuickBooks record skipped with no local record (an import that did not
// happen) is waiting on something on this side, such as its customer being
// activated or its items being synced. The next pull only asks QuickBooks for
// records edited after the cursor, so moving past it would never retry it. A
// skip on a record that is already linked is not held: it was decided by an edit,
// and another edit re-surfaces it.
func holdsCursor(direction, localID string) bool {
	return direction == DirectionPull && localID == ""
}

// mappingIndex holds an entity type's links both ways and keeps them current as
// a sync run adds or changes them.
type mappingIndex struct {
	byLocal map[string]Mapping
	byQBO   map[string]Mapping
}

func loadMappings(ctx context.Context, pool *pgxpool.Pool, entityType string) (*mappingIndex, error) {
	rows, err := pool.Query(ctx, `
		SELECT entity_type, local_id, qbo_id, sync_token, content_hash, last_synced_at
		FROM qbo_entity_map WHERE entity_type = $1`, entityType)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: list mappings: %w", err)
	}
	defer rows.Close()
	idx := &mappingIndex{byLocal: map[string]Mapping{}, byQBO: map[string]Mapping{}}
	for rows.Next() {
		var m Mapping
		if err := rows.Scan(&m.EntityType, &m.LocalID, &m.QBOID, &m.SyncToken, &m.ContentHash, &m.LastSyncedAt); err != nil {
			return nil, fmt.Errorf("quickbooks: scan mapping: %w", err)
		}
		idx.set(m)
	}
	return idx, rows.Err()
}

func (i *mappingIndex) set(m Mapping) {
	i.byLocal[m.LocalID] = m
	i.byQBO[m.QBOID] = m
}
