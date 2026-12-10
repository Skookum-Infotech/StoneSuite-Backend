package quickbooks

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Sync directions recorded in the log.
const (
	DirectionPush  = "push"  // StoneSuite -> QuickBooks
	DirectionPull  = "pull"  // QuickBooks -> StoneSuite
	DirectionCheck = "check" // connection check, no entity
)

// Sync outcomes recorded in the log.
const (
	StatusOK    = "ok"
	StatusError = "error"
)

const (
	// DefaultLogLimit / MaxLogLimit bound the recent-activity list.
	DefaultLogLimit = 20
	MaxLogLimit     = 100
	// maxLogMessage keeps one log row small; long QBO fault text is cut.
	maxLogMessage = 500
)

// Mapping links one StoneSuite record to its QuickBooks counterpart.
type Mapping struct {
	EntityType   string
	LocalID      string
	QBOID        string
	SyncToken    string // QBO SyncToken needed to update the QBO object
	ContentHash  string // hash of the last synced content, to skip no-op pushes
	LastSyncedAt time.Time
}

// LogEntry is one sync attempt, shown in the UI's recent activity.
type LogEntry struct {
	ID         int64     `json:"id"`
	EntityType string    `json:"entityType"`
	Direction  string    `json:"direction"`
	LocalID    string    `json:"localId,omitempty"`
	QBOID      string    `json:"qboId,omitempty"`
	Status     string    `json:"status"`
	Message    string    `json:"message,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	// Dismissed marks a row an admin cleared from Needs attention. The row is still in
	// the log and still shows in recent activity.
	Dismissed bool `json:"dismissed,omitempty"`
}

// GetMappingByLocal returns the mapping for a StoneSuite record, or ok=false.
func GetMappingByLocal(ctx context.Context, pool *pgxpool.Pool, entityType, localID string) (m Mapping, ok bool, err error) {
	return scanMapping(pool.QueryRow(ctx, `
		SELECT entity_type, local_id, qbo_id, sync_token, content_hash, last_synced_at
		FROM qbo_entity_map WHERE entity_type = $1 AND local_id = $2`, entityType, localID))
}

// GetMappingByQBO returns the mapping for a QuickBooks object, or ok=false.
func GetMappingByQBO(ctx context.Context, pool *pgxpool.Pool, entityType, qboID string) (m Mapping, ok bool, err error) {
	return scanMapping(pool.QueryRow(ctx, `
		SELECT entity_type, local_id, qbo_id, sync_token, content_hash, last_synced_at
		FROM qbo_entity_map WHERE entity_type = $1 AND qbo_id = $2`, entityType, qboID))
}

func scanMapping(row pgx.Row) (Mapping, bool, error) {
	var m Mapping
	err := row.Scan(&m.EntityType, &m.LocalID, &m.QBOID, &m.SyncToken, &m.ContentHash, &m.LastSyncedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Mapping{}, false, nil
	}
	if err != nil {
		return Mapping{}, false, fmt.Errorf("quickbooks: load mapping: %w", err)
	}
	return m, true, nil
}

// UpsertMapping creates or updates the link for (EntityType, LocalID).
// QuickBooks ids are unique per entity type, so linking one QBO object to two
// StoneSuite records fails with a constraint error rather than duplicating.
func UpsertMapping(ctx context.Context, pool *pgxpool.Pool, m Mapping) error {
	if m.EntityType == "" || m.LocalID == "" || m.QBOID == "" {
		return errors.New("quickbooks: mapping needs entity type, local id and qbo id")
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO qbo_entity_map (entity_type, local_id, qbo_id, sync_token, content_hash, last_synced_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (entity_type, local_id) DO UPDATE SET qbo_id = EXCLUDED.qbo_id,
			sync_token = EXCLUDED.sync_token, content_hash = EXCLUDED.content_hash, last_synced_at = NOW()`,
		m.EntityType, m.LocalID, m.QBOID, m.SyncToken, m.ContentHash); err != nil {
		return fmt.Errorf("quickbooks: save mapping: %w", err)
	}
	return nil
}

// DeleteMapping forgets the link of one StoneSuite record. No row is not an error.
func DeleteMapping(ctx context.Context, pool *pgxpool.Pool, entityType, localID string) error {
	if _, err := pool.Exec(ctx, `DELETE FROM qbo_entity_map WHERE entity_type = $1 AND local_id = $2`, entityType, localID); err != nil {
		return fmt.Errorf("quickbooks: delete mapping: %w", err)
	}
	return nil
}

// LogSync appends one row to the sync log. A failure that repeats the record's
// latest row word for word (the same skip on every sync) refreshes that row's
// time instead of adding another, so the same problems do not push real events
// out of the log. Logging failures are returned so callers can decide; they must
// never mask the sync's own outcome.
func LogSync(ctx context.Context, pool *pgxpool.Pool, e LogEntry) error {
	msg := e.Message
	if len(msg) > maxLogMessage {
		msg = msg[:maxLogMessage]
	}
	if _, err := pool.Exec(ctx, `
		WITH last AS (
			SELECT id, direction, status, message FROM qbo_sync_log
			WHERE entity_type = $1 AND local_id = $3 AND qbo_id = $4
			ORDER BY id DESC LIMIT 1
		), repeat AS (
			UPDATE qbo_sync_log l SET created_at = NOW()
			FROM last
			WHERE l.id = last.id AND $5 = $7
			  AND last.direction = $2 AND last.status = $5 AND last.message = $6
			RETURNING l.id
		)
		INSERT INTO qbo_sync_log (entity_type, direction, local_id, qbo_id, status, message)
		SELECT $1, $2, $3, $4, $5, $6
		WHERE NOT EXISTS (SELECT 1 FROM repeat)`,
		e.EntityType, e.Direction, e.LocalID, e.QBOID, e.Status, msg, StatusError); err != nil {
		return fmt.Errorf("quickbooks: write sync log: %w", err)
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
		SELECT l.id, l.entity_type, l.direction, l.local_id, l.qbo_id, l.status, l.message, l.created_at,
		       l.id <= COALESCE((SELECT attention_cleared_through FROM qbo_connection WHERE id = 1), 0)
		FROM qbo_sync_log l ORDER BY l.id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: list sync log: %w", err)
	}
	defer rows.Close()
	out := []LogEntry{}
	for rows.Next() {
		var e LogEntry
		if err := rows.Scan(&e.ID, &e.EntityType, &e.Direction, &e.LocalID, &e.QBOID, &e.Status, &e.Message, &e.CreatedAt, &e.Dismissed); err != nil {
			return nil, fmt.Errorf("quickbooks: scan sync log: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("quickbooks: read sync log: %w", err)
	}
	return out, nil
}

// ClearAttention hides every failure logged so far from the Needs attention list. It
// moves a watermark rather than deleting or flagging rows: the log stays complete. The
// same problem repeating word for word stays cleared (LogSync refreshes the old row);
// a different problem, or one coming back after a success, is a newer row and shows up.
// ErrNotConnected when there is no connection to hold the watermark.
func ClearAttention(ctx context.Context, pool *pgxpool.Pool) error {
	tag, err := pool.Exec(ctx, `
		UPDATE qbo_connection
		SET attention_cleared_through = COALESCE((SELECT MAX(id) FROM qbo_sync_log), 0)
		WHERE id = 1`)
	if err != nil {
		return fmt.Errorf("quickbooks: clear attention: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotConnected
	}
	return nil
}

// Check makes a live CompanyInfo call through the normal token/retry path and
// records the outcome in the sync log. It proves the stored connection still
// works end to end.
func (s *Service) Check(ctx context.Context, pool *pgxpool.Pool) (CompanyInfo, error) {
	st, err := s.Status(ctx, pool)
	if err != nil {
		return CompanyInfo{}, err
	}
	if !st.Connected {
		return CompanyInfo{}, ErrNotConnected
	}
	var resp struct {
		CompanyInfo CompanyInfo `json:"CompanyInfo"`
	}
	callErr := s.Call(ctx, pool, http.MethodGet, "companyinfo/"+st.RealmID, nil, nil, &resp)
	entry := LogEntry{EntityType: "company", Direction: DirectionCheck, QBOID: st.RealmID, Status: StatusOK, Message: resp.CompanyInfo.CompanyName}
	if callErr != nil {
		entry.Status, entry.Message = StatusError, callErr.Error()
	}
	if logErr := LogSync(ctx, pool, entry); logErr != nil && callErr == nil {
		return resp.CompanyInfo, logErr
	}
	return resp.CompanyInfo, callErr
}
