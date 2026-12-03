package salesforce

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Salesforce object types the sync links StoneSuite records to.
const (
	ObjectLead    = "lead"
	ObjectAccount = "account"
	ObjectContact = "contact"
)

// Sync directions recorded in the log.
const (
	DirectionPush = "push" // StoneSuite -> Salesforce
	DirectionPull = "pull" // Salesforce -> StoneSuite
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
	// maxLogMessage keeps one log row small; long Salesforce error text is cut.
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
	SFID       string    `json:"sfId,omitempty"`
	Status     string    `json:"status"`
	Message    string    `json:"message,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

// mapping is the stored link of one StoneSuite row.
type mapping struct {
	SFID string
	Hash string
}

// chainMapping returns the Salesforce id linked to this row or, failing that, to
// the nearest row it was converted from (a customer reuses its prospect's contact
// or lead).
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
		SELECT m.sf_id FROM chain
		JOIN sf_entity_map m ON m.object_type = $2 AND m.local_id = chain.customer_uuid::text
		ORDER BY chain.depth LIMIT 1`, uuid, objectType, maxChainDepth).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("salesforce: load %s link: %w", objectType, err)
	}
	return id, nil
}

// contactMappings loads every row's own Contact link, keyed by local id.
func contactMappings(ctx context.Context, pool *pgxpool.Pool) (map[string]mapping, error) {
	rows, err := pool.Query(ctx, `SELECT local_id, sf_id, content_hash FROM sf_entity_map WHERE object_type = $1`, ObjectContact)
	if err != nil {
		return nil, fmt.Errorf("salesforce: list links: %w", err)
	}
	defer rows.Close()
	out := map[string]mapping{}
	for rows.Next() {
		var id string
		var m mapping
		if err := rows.Scan(&id, &m.SFID, &m.Hash); err != nil {
			return nil, fmt.Errorf("salesforce: scan link: %w", err)
		}
		out[id] = m
	}
	return out, rows.Err()
}

// saveMapping creates or updates the link of one row.
func saveMapping(ctx context.Context, pool *pgxpool.Pool, objectType, localID, sfID, hash string) error {
	if _, err := pool.Exec(ctx, `
		INSERT INTO sf_entity_map (object_type, local_id, sf_id, content_hash, last_synced_at)
		VALUES ($1, $2, $3, $4, NOW())
		ON CONFLICT (object_type, local_id) DO UPDATE SET sf_id = EXCLUDED.sf_id,
			content_hash = EXCLUDED.content_hash, last_synced_at = NOW()`,
		objectType, localID, sfID, hash); err != nil {
		return fmt.Errorf("salesforce: save %s link: %w", objectType, err)
	}
	return nil
}

// forgetObject drops every link to a Salesforce object that no longer exists
// there, so the next push finds or creates a replacement.
func forgetObject(ctx context.Context, pool *pgxpool.Pool, objectType, sfID string) error {
	if _, err := pool.Exec(ctx, `DELETE FROM sf_entity_map WHERE object_type = $1 AND sf_id = $2`, objectType, sfID); err != nil {
		return fmt.Errorf("salesforce: forget %s link: %w", objectType, err)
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
		INSERT INTO sf_sync_log (object_type, direction, local_id, sf_id, status, message)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		e.ObjectType, e.Direction, e.LocalID, e.SFID, e.Status, msg); err != nil {
		return fmt.Errorf("salesforce: write sync log: %w", err)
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
		SELECT id, object_type, direction, local_id, sf_id, status, message, created_at
		FROM sf_sync_log ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("salesforce: list sync log: %w", err)
	}
	defer rows.Close()
	out := []LogEntry{}
	for rows.Next() {
		var e LogEntry
		if err := rows.Scan(&e.ID, &e.ObjectType, &e.Direction, &e.LocalID, &e.SFID, &e.Status, &e.Message, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("salesforce: scan sync log: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("salesforce: read sync log: %w", err)
	}
	return out, nil
}
