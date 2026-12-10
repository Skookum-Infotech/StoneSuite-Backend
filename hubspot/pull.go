package hubspot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/syncrule"
)

// PullResult counts what one drain brought into StoneSuite.
type PullResult struct {
	Received int // records changed
	Skipped  int // changes StoneSuite did not take, with the reason in the log
	Failed   int
}

// WithPulledHooks sets what runs after a HubSpot edit changed StoneSuite, so the
// other integrations can be told: customer after a customer changed, record after any
// lead, prospect or customer did. Set once at boot; either may be nil.
func (s *Service) WithPulledHooks(customer, record func(pool *pgxpool.Pool)) *Service {
	s.customerPulled, s.recordPulled = customer, record
	return s
}

// pullContact brings one HubSpot contact's edits into the records linked to it.
// Only contact details come back: stages and statuses are StoneSuite's to change.
func (s *Service) pullContact(ctx context.Context, pool *pgxpool.Pool, a *api, e queuedEvent, custom bool) (PullResult, error) {
	var res PullResult
	hsID := e.HSID
	if e.MergedInto != "" {
		if err := relinkContact(ctx, pool, hsID, e.MergedInto); err != nil {
			return res, err
		}
		hsID = e.MergedInto
	}
	obj, ok, err := a.getHistory(ctx, ObjectContact, hsID, pullProps...)
	if err != nil {
		return res, fmt.Errorf("read contact: %w", err)
	}
	if !ok {
		// The StoneSuite record stays. The link does too, so the contact is only made
		// again if somebody edits that record.
		res.Skipped++
		s.logQuiet(ctx, pool, LogEntry{ObjectType: ObjectContact, Direction: DirectionPull, HSID: hsID,
			Status: StatusSkipped, Message: "The contact was deleted in HubSpot. The StoneSuite record was kept."})
		return res, nil
	}
	if obj.ID != "" && obj.ID != hsID {
		// HubSpot answers a merged-away id with the surviving contact.
		if err := relinkContact(ctx, pool, hsID, obj.ID); err != nil {
			return res, err
		}
		hsID = obj.ID
	}
	tips, since, err := linkedRecords(ctx, pool, hsID)
	if err != nil {
		return res, err
	}
	in := pullInput{Remote: obj.fields(), Since: since, Shared: len(tips) > 1}
	for _, uuid := range tips {
		changed, skipped, err := s.pullRecord(ctx, pool, uuid, hsID, in, custom)
		if err != nil {
			return res, err
		}
		if changed {
			res.Received++
		}
		if skipped {
			res.Skipped++
		}
	}
	return res, nil
}

// pullRecord applies the contact's newer values to one record.
func (s *Service) pullRecord(ctx context.Context, pool *pgxpool.Pool, uuid, hsID string, in pullInput, custom bool) (changed, skipped bool, err error) {
	rec, editedAt, storedHash, err := recordForPull(ctx, pool, uuid)
	if errors.Is(err, ErrRecordNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	in.Rec, in.EditedAt = rec, editedAt
	in.Dirty = storedHash != rec.contentHash(custom)
	incoming := in.incoming()
	if len(incoming) == 0 {
		return false, false, nil
	}
	entry := LogEntry{ObjectType: ObjectContact, Direction: DirectionPull, LocalID: uuid, HSID: hsID}
	entity, noun := ruleEntity(rec.TypeCode)
	may, err := syncrule.MayChange(ctx, pool, entity, syncrule.SourceHubSpot)
	if err != nil {
		return false, false, err
	}
	if !may {
		entry.Status = StatusSkipped
		entry.Message = rec.label() + ": the sync rule does not let HubSpot change " + noun
		s.logQuiet(ctx, pool, entry)
		return false, true, nil
	}
	took, refused, err := applyIncoming(ctx, pool, rec, incoming)
	if err != nil {
		return false, false, fmt.Errorf("%s: %w", rec.label(), err)
	}
	if !in.Dirty {
		// Remember what StoneSuite now holds, so this pull is not pushed straight back.
		fresh, err := latestStage(ctx, pool, uuid)
		if err != nil {
			return false, false, err
		}
		if err := savePulled(ctx, pool, uuid, hsID, fresh.contentHash(custom), newestChange(in.Remote)); err != nil {
			return false, false, err
		}
	}
	if len(refused) > 0 {
		note := entry
		note.Status, note.Message = StatusSkipped, rec.label()+": "+strings.Join(refused, "; ")
		s.logQuiet(ctx, pool, note)
	}
	if len(took) == 0 {
		return false, len(refused) > 0, nil
	}
	entry.Status, entry.Message = StatusOK, "Updated "+rec.label()+" ("+strings.Join(took, ", ")+")"
	s.logQuiet(ctx, pool, entry)
	if rec.TypeCode == typeCustomer && s.customerPulled != nil {
		s.customerPulled(pool)
	}
	if s.recordPulled != nil {
		s.recordPulled(pool)
	}
	return true, len(refused) > 0, nil
}

func newestChange(remote map[string]remoteField) time.Time {
	var t time.Time
	for _, f := range remote {
		if f.ChangedAt.After(t) {
			t = f.ChangedAt
		}
	}
	return t
}

// linkedRecords returns the current stage of every record linked to a contact, and
// when the contact was last in step with any of them.
func linkedRecords(ctx context.Context, pool *pgxpool.Pool, hsID string) (tips []string, since time.Time, err error) {
	ids, since, err := linkedIDs(ctx, pool, hsID)
	if err != nil {
		return nil, since, err
	}
	seen := map[string]bool{}
	for _, id := range ids {
		rec, err := latestStage(ctx, pool, id)
		if errors.Is(err, ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return nil, since, err
		}
		if !seen[rec.UUID] {
			seen[rec.UUID] = true
			tips = append(tips, rec.UUID)
		}
	}
	return tips, since, nil
}

func linkedIDs(ctx context.Context, pool *pgxpool.Pool, hsID string) (ids []string, since time.Time, err error) {
	rows, err := pool.Query(ctx, `SELECT local_id, last_synced_at FROM hs_entity_map
		WHERE object_type = $1 AND hs_id = $2 ORDER BY local_id`, ObjectContact, hsID)
	if err != nil {
		return nil, since, fmt.Errorf("hubspot: list linked records: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var at time.Time
		if err := rows.Scan(&id, &at); err != nil {
			return nil, since, fmt.Errorf("hubspot: scan linked record: %w", err)
		}
		ids = append(ids, id)
		if at.After(since) {
			since = at
		}
	}
	if err := rows.Err(); err != nil {
		return nil, since, fmt.Errorf("hubspot: read linked records: %w", err)
	}
	return ids, since, nil
}

// recordForPull loads a record, when a person last edited it, and the content hash
// of its last sync ("" when it has none of its own yet).
func recordForPull(ctx context.Context, pool *pgxpool.Pool, uuid string) (rec localRecord, editedAt time.Time, hash string, err error) {
	if rec, err = latestStage(ctx, pool, uuid); err != nil {
		return rec, editedAt, "", err
	}
	// customer_edited_at has no time zone; the cast reads it in the session's, which
	// is the one NOW() wrote it in.
	err = pool.QueryRow(ctx, `
		SELECT COALESCE(c.customer_edited_at, c.customer_updated_at)::timestamptz,
			COALESCE((SELECT content_hash FROM hs_entity_map WHERE object_type = $2 AND local_id = c.customer_uuid::text), '')
		FROM customer c WHERE c.customer_uuid = $1::uuid`, rec.UUID, ObjectContact).Scan(&editedAt, &hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return rec, editedAt, "", ErrRecordNotFound
	}
	if err != nil {
		return rec, editedAt, "", fmt.Errorf("hubspot: load record edit time: %w", err)
	}
	return rec, editedAt, hash, nil
}

// relinkContact moves every link of a merged-away contact to the surviving one.
func relinkContact(ctx context.Context, pool *pgxpool.Pool, from, to string) error {
	if _, err := pool.Exec(ctx, `UPDATE hs_entity_map SET hs_id = $3 WHERE object_type = $1 AND hs_id = $2`,
		ObjectContact, from, to); err != nil {
		return fmt.Errorf("hubspot: relink merged contact: %w", err)
	}
	return nil
}

// savePulled records that a record is in step with everything HubSpot changed up to
// upTo. HubSpot's own clock is used, so an edit made while the pull ran is not missed.
func savePulled(ctx context.Context, pool *pgxpool.Pool, uuid, hsID, hash string, upTo time.Time) error {
	if _, err := pool.Exec(ctx, `
		UPDATE hs_entity_map SET hs_id = $3, content_hash = $4, last_synced_at = GREATEST(last_synced_at, $5::timestamptz)
		WHERE object_type = $1 AND local_id = $2`, ObjectContact, uuid, hsID, hash, upTo); err != nil {
		return fmt.Errorf("hubspot: save pulled link: %w", err)
	}
	return nil
}
