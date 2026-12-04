package hubspot

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Per-record sync states shown on a record's page.
const (
	// RecordSynced: the record has a HubSpot contact and nothing has failed since.
	RecordSynced = "synced"
	// RecordFailed: the newest sync attempt went wrong. Message carries the reason.
	RecordFailed = "failed"
	// RecordNotSynced: the record has no HubSpot contact yet and nothing has failed.
	RecordNotSynced = "not_synced"
)

// MaxRecordStatusIDs caps one lookup; a list page asks for its visible rows only.
const MaxRecordStatusIDs = 100

// RecordStatus is where one lead, prospect or customer stands with HubSpot.
type RecordStatus struct {
	ID           string     `json:"id"`
	State        string     `json:"state"`
	ContactID    string     `json:"contactId,omitempty"`
	LastSyncedAt *time.Time `json:"lastSyncedAt,omitempty"`
	Message      string     `json:"message,omitempty"`
}

// recordFacts is what the database says about one record: its contact link and the
// newest log row about it. Every field is nil when there is no such row.
type recordFacts struct {
	contactID *string
	syncedAt  *time.Time
	logStatus *string
	logMsg    *string
	logAt     *time.Time
}

// deriveRecordStatus turns the facts into a state. A failure only counts while it is
// newer than the last time the contact was in step.
func deriveRecordStatus(id string, f recordFacts) RecordStatus {
	out := RecordStatus{ID: id, State: RecordNotSynced, LastSyncedAt: f.syncedAt}
	if f.contactID != nil {
		out.ContactID = *f.contactID
	}
	failed := f.logStatus != nil && *f.logStatus == StatusError &&
		(f.syncedAt == nil || f.logAt == nil || f.logAt.After(*f.syncedAt))
	switch {
	case failed:
		out.State = RecordFailed
		if f.logMsg != nil {
			out.Message = *f.logMsg
		}
	case f.contactID != nil:
		out.State = RecordSynced
	}
	return out
}

// RecordStatuses reports where each record stands with HubSpot, in the order of ids,
// which must be valid UUIDs. One HubSpot contact follows a person from lead to
// prospect to customer, so each id answers for the newest record it was converted
// into (what a sync pushes, see latestStage), using the contact linked nearest to
// that one (what the push would update, see chainMapping).
func RecordStatuses(ctx context.Context, pool *pgxpool.Pool, ids []string) ([]RecordStatus, error) {
	if len(ids) == 0 {
		return []RecordStatus{}, nil
	}
	rows, err := pool.Query(ctx, `
		WITH RECURSIVE ids AS (
			SELECT id, ord FROM unnest($1::text[]::uuid[]) WITH ORDINALITY AS u(id, ord)
		), down AS (
			SELECT i.ord, c.customer_id, c.customer_parent_id, c.customer_uuid, 0 AS depth
			FROM ids i JOIN customer c ON c.customer_uuid = i.id AND c.customer_deleted_at IS NULL
			UNION ALL
			SELECT down.ord, k.customer_id, k.customer_parent_id, k.customer_uuid, down.depth + 1
			FROM customer k JOIN down ON k.customer_parent_id = down.customer_id
			WHERE k.customer_deleted_at IS NULL AND down.depth < $3
		), tip AS (
			SELECT DISTINCT ON (ord) ord, customer_parent_id, customer_uuid
			FROM down ORDER BY ord, depth DESC
		), chain AS (
			SELECT ord, customer_parent_id, customer_uuid::text AS local_id, 0 AS depth FROM tip
			UNION ALL
			SELECT chain.ord, p.customer_parent_id, p.customer_uuid::text, chain.depth + 1
			FROM customer p JOIN chain ON p.customer_id = chain.customer_parent_id
			WHERE chain.depth < $3
		)
		SELECT i.id::text, m.hs_id, m.last_synced_at, l.status, l.message, l.created_at
		FROM ids i
		LEFT JOIN LATERAL (
			SELECT e.hs_id, e.last_synced_at FROM chain
			JOIN hs_entity_map e ON e.object_type = $2 AND e.local_id = chain.local_id
			WHERE chain.ord = i.ord ORDER BY chain.depth LIMIT 1
		) m ON true
		LEFT JOIN LATERAL (
			SELECT g.status, g.message, g.created_at FROM chain
			JOIN hs_sync_log g ON g.object_type = $2 AND g.local_id = chain.local_id
			WHERE chain.ord = i.ord ORDER BY g.id DESC LIMIT 1
		) l ON true
		ORDER BY i.ord`, ids, ObjectContact, maxChainDepth)
	if err != nil {
		return nil, fmt.Errorf("hubspot: load record status: %w", err)
	}
	defer rows.Close()
	out := make([]RecordStatus, 0, len(ids))
	for rows.Next() {
		var (
			id string
			f  recordFacts
		)
		if err := rows.Scan(&id, &f.contactID, &f.syncedAt, &f.logStatus, &f.logMsg, &f.logAt); err != nil {
			return nil, fmt.Errorf("hubspot: scan record status: %w", err)
		}
		out = append(out, deriveRecordStatus(id, f))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("hubspot: read record status: %w", err)
	}
	return out, nil
}
