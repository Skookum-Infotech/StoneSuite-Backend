package salesforce

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/workflow"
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

// link is one StoneSuite row's Salesforce object.
type link struct {
	SFID string // "" when there is none
	Hash string // fingerprint of the row at its last push; on the Lead or Contact link
	Snap snapshot
}

// chainLink returns the Salesforce object linked to this row or, failing that, to the
// nearest row it was converted from (a customer reuses its prospect's contact).
func chainLink(ctx context.Context, q workflow.Querier, objectType, uuid string) (link, error) {
	var l link
	var raw []byte
	err := q.QueryRow(ctx, `
		WITH RECURSIVE chain AS (
			SELECT customer_id, customer_parent_id, customer_uuid, 0 AS depth
			FROM customer WHERE customer_uuid = $1::uuid
			UNION ALL
			SELECT p.customer_id, p.customer_parent_id, p.customer_uuid, chain.depth + 1
			FROM customer p JOIN chain ON p.customer_id = chain.customer_parent_id
			WHERE chain.depth < $3
		)
		SELECT m.sf_id, m.content_hash, m.snapshot FROM chain
		JOIN sf_entity_map m ON m.object_type = $2 AND m.local_id = chain.customer_uuid::text
		ORDER BY chain.depth LIMIT 1`, uuid, objectType, maxChainDepth).Scan(&l.SFID, &l.Hash, &raw)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return l, fmt.Errorf("salesforce: load %s link: %w", objectType, err)
	}
	l.Snap, err = parseSnapshot(raw)
	return l, err
}

// pushedHashes loads the content hash each row was last pushed with, by local id. A
// row that is an Account and Contact keeps it on the Contact link; a lead on its Lead.
func pushedHashes(ctx context.Context, q workflow.Querier) (map[string]string, error) {
	rows, err := q.Query(ctx, `SELECT DISTINCT ON (local_id) local_id, content_hash FROM sf_entity_map
		WHERE object_type IN ($1, $2) ORDER BY local_id, object_type = $1 DESC`, ObjectContact, ObjectLead)
	if err != nil {
		return nil, fmt.Errorf("salesforce: list links: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, hash string
		if err := rows.Scan(&id, &hash); err != nil {
			return nil, fmt.Errorf("salesforce: scan link: %w", err)
		}
		out[id] = hash
	}
	return out, rows.Err()
}

// linkedIDs loads every link the other way round: local ids by "type/Salesforce id".
func linkedIDs(ctx context.Context, q workflow.Querier) (map[string][]string, error) {
	rows, err := q.Query(ctx, `SELECT object_type || '/' || sf_id, local_id FROM sf_entity_map ORDER BY local_id`)
	if err != nil {
		return nil, fmt.Errorf("salesforce: list linked records: %w", err)
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var key, id string
		if err := rows.Scan(&key, &id); err != nil {
			return nil, fmt.Errorf("salesforce: scan linked record: %w", err)
		}
		out[key] = append(out[key], id)
	}
	return out, rows.Err()
}

// saveLink creates or replaces the link of one row.
func saveLink(ctx context.Context, q workflow.Querier, objectType, localID string, l link) error {
	return writeLink(ctx, q, objectType, localID, l, `content_hash = EXCLUDED.content_hash,`)
}

// saveSnapshot is saveLink for a pull: the row's push hash stays as it is, so a change
// StoneSuite has not sent yet is still sent.
func saveSnapshot(ctx context.Context, q workflow.Querier, objectType, localID string, l link) error {
	return writeLink(ctx, q, objectType, localID, l, "")
}

func writeLink(ctx context.Context, q workflow.Querier, objectType, localID string, l link, setHash string) error {
	raw, err := json.Marshal(l.Snap)
	if err != nil {
		return fmt.Errorf("salesforce: encode link snapshot: %w", err)
	}
	if _, err := q.Exec(ctx, `
		INSERT INTO sf_entity_map (object_type, local_id, sf_id, content_hash, snapshot, last_synced_at)
		VALUES ($1, $2, $3, $4, $5::jsonb, NOW())
		ON CONFLICT (object_type, local_id) DO UPDATE SET sf_id = EXCLUDED.sf_id, `+setHash+`
			snapshot = EXCLUDED.snapshot, last_synced_at = NOW()`,
		objectType, localID, l.SFID, l.Hash, string(raw)); err != nil {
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
