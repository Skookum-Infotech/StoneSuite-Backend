package salesforce

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Per-record sync states shown on a record's page.
const (
	// RecordSynced: the record has a Salesforce object and nothing has failed since.
	RecordSynced = "synced"
	// RecordFailed: the newest sync attempt went wrong. Message carries the reason.
	RecordFailed = "failed"
	// RecordNotSynced: the record is not in Salesforce yet and nothing has failed.
	RecordNotSynced = "not_synced"
)

// MaxRecordStatusIDs caps one lookup; a list page asks for its visible rows only.
const MaxRecordStatusIDs = 100

// RecordStatus is where one lead, prospect or customer stands with Salesforce. Before
// the Lead is converted only LeadID is set, after that AccountID and ContactID are.
type RecordStatus struct {
	ID           string     `json:"id"`
	State        string     `json:"state"`
	LeadID       string     `json:"leadId,omitempty"`
	AccountID    string     `json:"accountId,omitempty"`
	ContactID    string     `json:"contactId,omitempty"`
	LastSyncedAt *time.Time `json:"lastSyncedAt,omitempty"`
	Message      string     `json:"message,omitempty"`
}

// recordFacts is what the database says about one record: its links and the newest log
// row about it. A field is nil when there is no such row.
type recordFacts struct {
	leadID, accountID, contactID *string
	leadAt, accountAt, contactAt *time.Time
	logStatus, logMsg            *string
	logAt                        *time.Time
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// deriveRecordStatus turns the facts into a state. The Contact link is saved last in a
// push, so its time says when the whole record was last in step; a failure only counts
// while it is newer than that.
func deriveRecordStatus(id string, f recordFacts) RecordStatus {
	out := RecordStatus{ID: id, State: RecordNotSynced, AccountID: deref(f.accountID), ContactID: deref(f.contactID)}
	switch {
	case f.contactID != nil:
		out.LastSyncedAt = f.contactAt
	case f.accountID != nil:
		out.LastSyncedAt = f.accountAt
	default:
		// A converted Lead can no longer be opened in Salesforce, so it is only
		// reported while it is all there is.
		out.LeadID, out.LastSyncedAt = deref(f.leadID), f.leadAt
	}
	failed := deref(f.logStatus) == StatusError &&
		(out.LastSyncedAt == nil || f.logAt == nil || f.logAt.After(*out.LastSyncedAt))
	switch {
	case failed:
		out.State, out.Message = RecordFailed, deref(f.logMsg)
	case out.LeadID != "" || out.AccountID != "" || out.ContactID != "":
		out.State = RecordSynced
	}
	return out
}

// RecordStatuses reports where each record stands with Salesforce, in the order of ids,
// which must be valid UUIDs. The same Salesforce objects follow a person from lead to
// prospect to customer, so each id answers for the newest record it was converted into
// (what a sync pushes, see latestStage), using the objects linked nearest to that one
// (what the push would update, see chainLink).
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
			WHERE k.customer_deleted_at IS NULL AND down.depth < $2
		), tip AS (
			SELECT DISTINCT ON (ord) ord, customer_parent_id, customer_uuid
			FROM down ORDER BY ord, depth DESC
		), chain AS (
			SELECT ord, customer_parent_id, customer_uuid::text AS local_id, 0 AS depth FROM tip
			UNION ALL
			SELECT chain.ord, p.customer_parent_id, p.customer_uuid::text, chain.depth + 1
			FROM customer p JOIN chain ON p.customer_id = chain.customer_parent_id
			WHERE chain.depth < $2
		), linked AS (
			SELECT DISTINCT ON (chain.ord, e.object_type) chain.ord, e.object_type, e.sf_id, e.last_synced_at
			FROM chain JOIN sf_entity_map e ON e.local_id = chain.local_id
			ORDER BY chain.ord, e.object_type, chain.depth
		)
		SELECT i.id::text, le.sf_id, le.last_synced_at, ac.sf_id, ac.last_synced_at, co.sf_id, co.last_synced_at,
			l.status, l.message, l.created_at
		FROM ids i
		LEFT JOIN linked le ON le.ord = i.ord AND le.object_type = $3
		LEFT JOIN linked ac ON ac.ord = i.ord AND ac.object_type = $4
		LEFT JOIN linked co ON co.ord = i.ord AND co.object_type = $5
		LEFT JOIN LATERAL (
			SELECT g.status, g.message, g.created_at FROM chain
			JOIN sf_sync_log g ON g.local_id = chain.local_id AND g.status <> $6
			WHERE chain.ord = i.ord ORDER BY g.id DESC LIMIT 1
		) l ON true
		ORDER BY i.ord`, ids, maxChainDepth, ObjectLead, ObjectAccount, ObjectContact, StatusSkipped)
	if err != nil {
		return nil, fmt.Errorf("salesforce: load record status: %w", err)
	}
	defer rows.Close()
	out := make([]RecordStatus, 0, len(ids))
	for rows.Next() {
		var (
			id string
			f  recordFacts
		)
		if err := rows.Scan(&id, &f.leadID, &f.leadAt, &f.accountID, &f.accountAt, &f.contactID, &f.contactAt,
			&f.logStatus, &f.logMsg, &f.logAt); err != nil {
			return nil, fmt.Errorf("salesforce: scan record status: %w", err)
		}
		out = append(out, deriveRecordStatus(id, f))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("salesforce: read record status: %w", err)
	}
	return out, nil
}
