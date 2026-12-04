package hubspot

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// HubSpot object types the sync links StoneSuite records to.
const (
	ObjectContact = "contact"
	ObjectCompany = "company"
	// objectSetup labels log rows about the StoneSuite property group itself.
	objectSetup = "setup"
)

// Sync directions recorded in the log.
const (
	DirectionPush = "push" // StoneSuite -> HubSpot
	DirectionPull = "pull" // HubSpot -> StoneSuite
)

// Sync outcomes recorded in the log.
const (
	StatusOK      = "ok"
	StatusError   = "error"
	StatusSkipped = "skipped"
)

const (
	// DefaultLogLimit / MaxLogLimit bound the recent-activity list.
	DefaultLogLimit = 20
	MaxLogLimit     = 100
	// maxLogMessage keeps one log row small; long HubSpot error text is cut.
	maxLogMessage = 500
	// maxChainDepth bounds the lead -> prospect -> customer lineage walk.
	maxChainDepth = 10
)

// LogEntry is one sync attempt, shown in the UI's recent activity.
type LogEntry struct {
	ID         int64     `json:"id"`
	ObjectType string    `json:"objectType"`
	Direction  string    `json:"direction"`
	LocalID    string    `json:"localId,omitempty"`
	HSID       string    `json:"hsId,omitempty"`
	Status     string    `json:"status"`
	Message    string    `json:"message,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

// mapping is the stored link of one StoneSuite row.
type mapping struct {
	HSID string
	Hash string
}

// chainMapping returns the HubSpot id linked to this row or, failing that, to the
// nearest row it was converted from (a customer reuses its prospect's contact).
func chainMapping(ctx context.Context, pool *pgxpool.Pool, objectType, uuid string) (string, error) {
	var id string
	err := pool.QueryRow(ctx, `
		WITH RECURSIVE chain AS (
			SELECT customer_id, customer_parent_id, customer_uuid, 0 AS depth
			FROM customer WHERE customer_uuid = $1::uuid
			UNION ALL
			SELECT p.customer_id, p.customer_parent_id, p.customer_uuid, chain.depth + 1
			FROM customer p JOIN chain ON p.customer_id = chain.customer_parent_id
			WHERE chain.depth < $3
		)
		SELECT m.hs_id FROM chain
		JOIN hs_entity_map m ON m.object_type = $2 AND m.local_id = chain.customer_uuid::text
		ORDER BY chain.depth LIMIT 1`, uuid, objectType, maxChainDepth).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("hubspot: load %s link: %w", objectType, err)
	}
	return id, nil
}

// contactMappings loads every row's own contact link, keyed by local id.
func contactMappings(ctx context.Context, pool *pgxpool.Pool) (map[string]mapping, error) {
	rows, err := pool.Query(ctx, `SELECT local_id, hs_id, content_hash FROM hs_entity_map WHERE object_type = $1`, ObjectContact)
	if err != nil {
		return nil, fmt.Errorf("hubspot: list links: %w", err)
	}
	defer rows.Close()
	out := map[string]mapping{}
	for rows.Next() {
		var id string
		var m mapping
		if err := rows.Scan(&id, &m.HSID, &m.Hash); err != nil {
			return nil, fmt.Errorf("hubspot: scan link: %w", err)
		}
		out[id] = m
	}
	return out, rows.Err()
}

// saveMapping creates or updates the link of one row.
func saveMapping(ctx context.Context, pool *pgxpool.Pool, objectType, localID, hsID, hash string) error {
	if _, err := pool.Exec(ctx, `
		INSERT INTO hs_entity_map (object_type, local_id, hs_id, content_hash, last_synced_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (object_type, local_id) DO UPDATE SET hs_id = EXCLUDED.hs_id,
			content_hash = EXCLUDED.content_hash, last_synced_at = NOW()`,
		objectType, localID, hsID, hash); err != nil {
		return fmt.Errorf("hubspot: save %s link: %w", objectType, err)
	}
	return nil
}

// forgetObject drops every link to a HubSpot object that no longer exists there,
// so the next push finds or creates a replacement.
func forgetObject(ctx context.Context, pool *pgxpool.Pool, objectType, hsID string) error {
	if _, err := pool.Exec(ctx, `DELETE FROM hs_entity_map WHERE object_type = $1 AND hs_id = $2`, objectType, hsID); err != nil {
		return fmt.Errorf("hubspot: forget %s link: %w", objectType, err)
	}
	return nil
}

// LogSync appends one row to the sync log.
func LogSync(ctx context.Context, pool *pgxpool.Pool, e LogEntry) error {
	msg := e.Message
	if r := []rune(msg); len(r) > maxLogMessage {
		msg = string(r[:maxLogMessage])
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO hs_sync_log (object_type, direction, local_id, hs_id, status, message)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		e.ObjectType, e.Direction, e.LocalID, e.HSID, e.Status, msg); err != nil {
		return fmt.Errorf("hubspot: write sync log: %w", err)
	}
	return nil
}

// RecentLog returns the newest sync log rows, newest first.
func RecentLog(ctx context.Context, pool *pgxpool.Pool, limit int) ([]LogEntry, error) {
	if limit <= 0 {
		limit = DefaultLogLimit
	}
	limit = min(limit, MaxLogLimit)
	rows, err := pool.Query(ctx, `
		SELECT id, object_type, direction, local_id, hs_id, status, message, created_at
		FROM hs_sync_log ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("hubspot: list sync log: %w", err)
	}
	defer rows.Close()
	out := []LogEntry{}
	for rows.Next() {
		var e LogEntry
		if err := rows.Scan(&e.ID, &e.ObjectType, &e.Direction, &e.LocalID, &e.HSID, &e.Status, &e.Message, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("hubspot: scan sync log: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("hubspot: read sync log: %w", err)
	}
	return out, nil
}
