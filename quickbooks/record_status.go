package quickbooks

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Per-record sync states shown on a record's page.
const (
	// RecordSynced: the record is linked to a QuickBooks object and its newest log
	// row is not a failure.
	RecordSynced = "synced"
	// RecordFailed: the newest thing the sync did with this record went wrong, and it
	// has not been put right since. Message carries the reason.
	RecordFailed = "failed"
	// RecordNotSynced: the record is not in QuickBooks yet and nothing has failed. A
	// new record, or one still waiting on something it points at.
	RecordNotSynced = "not_synced"
)

// MaxRecordStatusIDs caps one lookup; a list page asks for its visible rows only.
const MaxRecordStatusIDs = 100

// recordEntityTypes are the entity types that have records of their own to look up.
// credit_application is a link between two records and has no page.
var recordEntityTypes = map[string]bool{
	EntityCustomer:   true,
	EntityItem:       true,
	EntityInvoice:    true,
	EntityPayment:    true,
	EntityCreditMemo: true,
	EntityRefund:     true,
}

// IsRecordEntity reports whether entityType is one whose records can be looked up.
func IsRecordEntity(entityType string) bool { return recordEntityTypes[entityType] }

// RecordStatus is where one StoneSuite record stands with QuickBooks.
type RecordStatus struct {
	ID           string     `json:"id"`
	State        string     `json:"state"`
	QBOID        string     `json:"qboId,omitempty"`
	LastSyncedAt *time.Time `json:"lastSyncedAt,omitempty"`
	Message      string     `json:"message,omitempty"`
}

// recordFacts is what the database says about one record: its link and the newest
// log row that names it. Every field is nil when there is no such row.
type recordFacts struct {
	qboID     *string
	syncedAt  *time.Time
	logStatus *string
	logMsg    *string
	logAt     *time.Time
}

// deriveRecordStatus turns the facts into a state. A failure only counts while it is
// newer than the last successful link: once a later sync stores a fresh mapping the
// record is in step again, even though the old failure is still in the log.
func deriveRecordStatus(id string, f recordFacts) RecordStatus {
	out := RecordStatus{ID: id, State: RecordNotSynced}
	if f.qboID != nil {
		out.QBOID = *f.qboID
	}
	out.LastSyncedAt = f.syncedAt

	failed := f.logStatus != nil && *f.logStatus == StatusError &&
		(f.syncedAt == nil || f.logAt == nil || f.logAt.After(*f.syncedAt))
	switch {
	case failed:
		out.State = RecordFailed
		if f.logMsg != nil {
			out.Message = *f.logMsg
		}
	case f.syncedAt != nil:
		out.State = RecordSynced
	}
	return out
}

// cleanRecordIDs trims, drops blanks and repeats, and caps the list, keeping order.
func cleanRecordIDs(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
		if len(out) == MaxRecordStatusIDs {
			break
		}
	}
	return out
}

// RecordStatuses reports, for each id, where that record stands with QuickBooks. One
// query serves a detail page (one id) or a whole list page, so the badge never costs
// a request per row. The result is in the order of ids, blanks and repeats dropped.
func RecordStatuses(ctx context.Context, pool *pgxpool.Pool, entityType string, ids []string) ([]RecordStatus, error) {
	ids = cleanRecordIDs(ids)
	if len(ids) == 0 {
		return []RecordStatus{}, nil
	}
	rows, err := pool.Query(ctx, `
		SELECT i.id, m.qbo_id, m.last_synced_at, l.status, l.message, l.created_at
		FROM unnest($2::text[]) WITH ORDINALITY AS i(id, ord)
		LEFT JOIN qbo_entity_map m ON m.entity_type = $1 AND m.local_id = i.id
		LEFT JOIN LATERAL (
			SELECT status, message, created_at FROM qbo_sync_log
			WHERE entity_type = $1 AND local_id = i.id
			ORDER BY id DESC LIMIT 1
		) l ON true
		ORDER BY i.ord`, entityType, ids)
	if err != nil {
		return nil, fmt.Errorf("quickbooks: load record status: %w", err)
	}
	defer rows.Close()
	out := make([]RecordStatus, 0, len(ids))
	for rows.Next() {
		var (
			id string
			f  recordFacts
		)
		if err := rows.Scan(&id, &f.qboID, &f.syncedAt, &f.logStatus, &f.logMsg, &f.logAt); err != nil {
			return nil, fmt.Errorf("quickbooks: scan record status: %w", err)
		}
		out = append(out, deriveRecordStatus(id, f))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("quickbooks: read record status: %w", err)
	}
	return out, nil
}
