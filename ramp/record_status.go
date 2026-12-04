package ramp

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Per-record sync states shown on a record's page.
const (
	// RecordSynced: the record is in Ramp and nothing has failed since.
	RecordSynced = "synced"
	// RecordFailed: the newest sync attempt went wrong. Message carries the reason.
	RecordFailed = "failed"
	// RecordNotSynced: the record is not in Ramp yet and nothing has failed.
	RecordNotSynced = "not_synced"
)

// MaxRecordStatusIDs caps one lookup; a list page asks for its visible rows only.
const MaxRecordStatusIDs = 100

// RecordStatus is where one vendor or vendor bill stands with Ramp.
type RecordStatus struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	RampID string `json:"rampId,omitempty"`
	// Origin says where a bill was made: "stonesuite" or "ramp".
	Origin string `json:"origin,omitempty"`
	// Draft is true while the bill is still a draft in Ramp.
	Draft bool `json:"draft,omitempty"`
	// RampState is where the bill stands in Ramp, e.g. "paying" or "paid".
	RampState    string     `json:"rampState,omitempty"`
	URL          string     `json:"url,omitempty"`
	LastSyncedAt *time.Time `json:"lastSyncedAt,omitempty"`
	Message      string     `json:"message,omitempty"`
}

// recordFacts is what the database says about one record. A field is nil when there is
// no such row.
type recordFacts struct {
	rampID, origin, draftID, billID, rampState, url *string
	syncedAt                                        *time.Time
	problem                                         *string
	logStatus, logMsg                               *string
	logAt                                           *time.Time
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// deriveRecordStatus turns the facts into a state. A failure only counts while it is
// not older than the record's last successful sync.
func deriveRecordStatus(id string, f recordFacts) RecordStatus {
	out := RecordStatus{ID: id, State: RecordNotSynced, RampID: deref(f.rampID), Origin: deref(f.origin),
		RampState: deref(f.rampState), URL: deref(f.url), LastSyncedAt: f.syncedAt}
	if billID := deref(f.billID); billID != "" {
		out.RampID = billID
	} else if draft := deref(f.draftID); draft != "" {
		out.RampID, out.Draft = draft, true
	}
	failed := deref(f.logStatus) == StatusError &&
		(f.syncedAt == nil || f.logAt == nil || !f.logAt.Before(*f.syncedAt))
	switch {
	case deref(f.problem) != "":
		out.State, out.Message = RecordFailed, deref(f.problem)
	case failed:
		out.State, out.Message = RecordFailed, deref(f.logMsg)
	case out.RampID != "":
		out.State = RecordSynced
	}
	return out
}

// latestLog joins the newest log row about each id that was not merely skipped.
const latestLog = ` LEFT JOIN LATERAL (
		SELECT g.status, g.message, g.created_at FROM ramp_sync_log g
		WHERE g.local_id = i.id AND g.object_type = $2 AND g.status <> $3 ORDER BY g.id DESC LIMIT 1
	) l ON true ORDER BY i.ord`

const idList = ` FROM unnest($1::text[]) WITH ORDINALITY AS i(id, ord)`

const billStatusQuery = `SELECT i.id, NULL::text, k.origin, k.ramp_draft_id, k.ramp_bill_id, k.ramp_state, k.deep_link,
	k.last_synced_at, k.problem, l.status, l.message, l.created_at` + idList +
	` LEFT JOIN ramp_bill_link k ON k.local_id = i.id` + latestLog

const vendorStatusQuery = `SELECT i.id, k.ramp_id, NULL::text, NULL::text, NULL::text, NULL::text, NULL::text,
	k.last_synced_at, NULL::text, l.status, l.message, l.created_at` + idList +
	` LEFT JOIN ramp_vendor_link k ON k.local_id = i.id` + latestLog

// RecordStatuses reports where each record stands with Ramp, in the order of ids.
// objectType is ObjectBill or ObjectVendor.
func RecordStatuses(ctx context.Context, pool *pgxpool.Pool, objectType string, ids []string) ([]RecordStatus, error) {
	if len(ids) == 0 {
		return []RecordStatus{}, nil
	}
	query := billStatusQuery
	if objectType == ObjectVendor {
		query = vendorStatusQuery
	}
	rows, err := pool.Query(ctx, query, ids, objectType, StatusSkipped)
	if err != nil {
		return nil, fmt.Errorf("ramp: load record status: %w", err)
	}
	defer rows.Close()
	out := make([]RecordStatus, 0, len(ids))
	for rows.Next() {
		var (
			id string
			f  recordFacts
		)
		if err := rows.Scan(&id, &f.rampID, &f.origin, &f.draftID, &f.billID, &f.rampState, &f.url,
			&f.syncedAt, &f.problem, &f.logStatus, &f.logMsg, &f.logAt); err != nil {
			return nil, fmt.Errorf("ramp: scan record status: %w", err)
		}
		out = append(out, deriveRecordStatus(id, f))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ramp: read record status: %w", err)
	}
	return out, nil
}
