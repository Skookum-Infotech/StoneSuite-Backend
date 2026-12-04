package salesforce

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"stonesuite-backend/syncrule"
)

// pullRetryFor is how long a record that cannot be received holds the cursor back, so
// it is tried again, before the sync moves on without it.
const pullRetryFor = 24 * time.Hour

// pullCounts is what one look at Salesforce brought into StoneSuite.
type pullCounts struct {
	Received int // records changed
	Imported int // new leads
	Failed   int
}

// WithPulledHooks sets what runs after a Salesforce edit changed StoneSuite, so the
// other integrations can be told: customer after a customer changed, record after any
// lead, prospect or customer did. Set once at boot; either may be nil.
func (s *Service) WithPulledHooks(customer, record func(pool *pgxpool.Pool)) *Service {
	s.customerPulled, s.recordPulled = customer, record
	return s
}

func (s *Service) notifyPulled(pool *pgxpool.Pool, typeCode string) {
	if typeCode == typeCustomer && s.customerPulled != nil {
		s.customerPulled(pool)
	}
	if s.recordPulled != nil {
		s.recordPulled(pool)
	}
}

// fatalPull reports an error that ends the whole sync rather than one record.
func fatalPull(err error) bool {
	return errors.Is(err, ErrReauthRequired) || errors.Is(err, ErrNotConnected) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// pullFirst brings in what Salesforce changed before a push goes out. A problem here
// is logged and counted but does not stop the push, which sends only what StoneSuite
// changed, unless the connection itself is gone.
func (s *Service) pullFirst(ctx context.Context, pool *pgxpool.Pool, a *api) (pullCounts, error) {
	res, err := s.pullChanged(ctx, pool, a)
	if err == nil || fatalPull(err) {
		return res, err
	}
	slog.WarnContext(ctx, "salesforce: could not look for changed records", "err", err)
	res.Failed++
	s.logQuiet(ctx, pool, LogEntry{ObjectType: ObjectLead, Direction: DirectionPull, Status: StatusError, Message: err.Error()})
	return res, nil
}

// pullChanged reads every Lead, Account and Contact Salesforce changed since the last
// look, oldest edit first, and applies the ones that concern StoneSuite.
func (s *Service) pullChanged(ctx context.Context, pool *pgxpool.Pool, a *api) (pullCounts, error) {
	var res pullCounts
	var since, importSince time.Time
	if err := pool.QueryRow(ctx, `SELECT COALESCE(pull_cursor, import_since), import_since FROM sf_connection WHERE id = 1`).
		Scan(&since, &importSince); err != nil {
		return res, fmt.Errorf("salesforce: read pull cursor: %w", err)
	}
	next := s.now().Add(-pollOverlap)
	var changed []sfRecord
	for _, objectType := range []string{ObjectLead, ObjectAccount, ObjectContact} {
		recs, more, err := a.changedSince(ctx, objectType, since)
		if err != nil {
			return res, err
		}
		if more {
			// Carry on from where the list was cut.
			next = earlier(next, recs[len(recs)-1].StampedAt)
		}
		changed = append(changed, recs...)
	}
	slices.SortStableFunc(changed, func(a, b sfRecord) int { return a.ModifiedAt.Compare(b.ModifiedAt) })
	linked, err := linkedIDs(ctx, pool)
	if err != nil {
		return res, err
	}
	for _, rec := range changed {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		one, err := s.pullOne(ctx, pool, a, rec, linked[rec.Type+"/"+rec.ID], importSince)
		res.Received += one.Received
		res.Imported += one.Imported
		if err == nil {
			continue
		}
		if fatalPull(err) {
			return res, err
		}
		res.Failed++
		s.logQuiet(ctx, pool, LogEntry{ObjectType: rec.Type, Direction: DirectionPull, SFID: rec.ID,
			Status: StatusError, Message: err.Error()})
		if s.now().Sub(rec.StampedAt) < pullRetryFor {
			next = earlier(next, rec.StampedAt)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE sf_connection SET pull_cursor = GREATEST(pull_cursor, $1::timestamptz) WHERE id = 1`, next); err != nil {
		return res, fmt.Errorf("salesforce: save pull cursor: %w", err)
	}
	return res, nil
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// pullOne handles one changed Salesforce record. localIDs are the StoneSuite rows
// linked to it.
func (s *Service) pullOne(ctx context.Context, pool *pgxpool.Pool, a *api, rec sfRecord, localIDs []string, importSince time.Time) (pullCounts, error) {
	var res pullCounts
	if len(localIDs) == 0 {
		if rec.Type != ObjectLead || rec.Converted || rec.CreatedAt.Before(importSince) {
			return res, nil
		}
		imported, err := s.importLead(ctx, pool, rec)
		if imported {
			res.Imported++
		}
		return res, err
	}
	tips, err := currentStages(ctx, pool, localIDs)
	if err != nil {
		return res, err
	}
	for _, tip := range tips {
		if rec.Converted {
			if err := s.followConversion(ctx, pool, a, tip, rec); err != nil {
				return res, err
			}
			continue
		}
		changed, err := s.pullRecord(ctx, pool, tip, rec, rec.Type == ObjectAccount && len(tips) > 1)
		if err != nil {
			return res, err
		}
		if changed {
			res.Received++
		}
	}
	return res, nil
}

// currentStages returns the newest stage of each linked row, once each. Rows deleted
// in StoneSuite are left out.
func currentStages(ctx context.Context, pool *pgxpool.Pool, localIDs []string) ([]localRecord, error) {
	var tips []localRecord
	for _, id := range localIDs {
		rec, err := latestStage(ctx, pool, id)
		if errors.Is(err, ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(tips, func(t localRecord) bool { return t.UUID == rec.UUID }) {
			tips = append(tips, rec)
		}
	}
	return tips, nil
}

// pullRecord applies one Salesforce record's newer values to one StoneSuite record.
func (s *Service) pullRecord(ctx context.Context, pool *pgxpool.Pool, r localRecord, rec sfRecord, sharedAccount bool) (bool, error) {
	lnk, err := chainLink(ctx, pool, rec.Type, r.UUID)
	if err != nil {
		return false, err
	}
	if lnk.SFID != rec.ID {
		return false, nil // this record has since moved to another Salesforce one
	}
	editedAt, err := editedAt(ctx, pool, r.UUID)
	if err != nil {
		return false, err
	}
	in := mergeInput{Rec: r, Remote: rec, Snap: lnk.Snap, EditedAt: editedAt, SharedAccount: sharedAccount}
	values, fields := in.incoming()
	entry := LogEntry{ObjectType: rec.Type, Direction: DirectionPull, LocalID: r.UUID, SFID: rec.ID}
	var took, refused []string
	after := r
	if len(values) > 0 {
		may := true
		if r.TypeCode == typeCustomer {
			if may, err = syncrule.MayChange(ctx, pool, syncrule.EntityCustomer, syncrule.SourceSalesforce); err != nil {
				return false, err
			}
		}
		if !may {
			refused = []string{"the sync rule does not let Salesforce change customers"}
		} else if took, refused, err = applyIncoming(ctx, pool, r, values); err != nil {
			return false, fmt.Errorf("%s: %w", r.label(), err)
		}
		if after, err = latestStage(ctx, pool, r.UUID); err != nil {
			return false, err
		}
	}
	if err := saveSnapshot(ctx, pool, rec.Type, r.UUID, link{SFID: rec.ID, Snap: in.merged(after, fields)}); err != nil {
		return false, err
	}
	if len(refused) > 0 {
		note := entry
		note.Status, note.Message = StatusSkipped, r.label()+": "+strings.Join(refused, "; ")
		s.logQuiet(ctx, pool, note)
	}
	if len(took) == 0 {
		return false, nil
	}
	entry.Status, entry.Message = StatusOK, "Updated "+after.label()+" ("+fieldLabelList(took)+")"
	s.logQuiet(ctx, pool, entry)
	s.notifyPulled(pool, r.TypeCode)
	return true, nil
}

// editedAt is when a person last edited a record: its creation when nobody has.
func editedAt(ctx context.Context, pool *pgxpool.Pool, uuid string) (time.Time, error) {
	var at time.Time
	// These columns have no time zone; the cast reads them in the session's, which is
	// the one NOW() wrote them in.
	err := pool.QueryRow(ctx, `SELECT COALESCE(customer_edited_at, customer_created_at)::timestamptz
		FROM customer WHERE customer_uuid = $1::uuid`, uuid).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return at, ErrRecordNotFound
	}
	if err != nil {
		return at, fmt.Errorf("salesforce: load record edit time: %w", err)
	}
	return at, nil
}

// pullLinked brings in Salesforce's newer edits to one record before it is sent, and
// returns whether the record changed. A linked object deleted in Salesforce is
// forgotten, so the send makes a new one.
func (s *Service) pullLinked(ctx context.Context, pool *pgxpool.Pool, a *api, r localRecord) (bool, error) {
	types := []string{ObjectAccount, ObjectContact}
	account, err := chainLink(ctx, pool, ObjectAccount, r.UUID)
	if err != nil {
		return false, err
	}
	if account.SFID == "" {
		types = []string{ObjectLead}
	}
	var recs []sfRecord
	for _, objectType := range types {
		lnk, err := chainLink(ctx, pool, objectType, r.UUID)
		if err != nil {
			return false, err
		}
		if lnk.SFID == "" {
			continue
		}
		rec, ok, err := a.read(ctx, objectType, lnk.SFID)
		if err != nil {
			return false, fmt.Errorf("salesforce: read %s before sending: %w", objectType, err)
		}
		if ok {
			recs = append(recs, rec)
		} else if err := forgetObject(ctx, pool, objectType, lnk.SFID); err != nil {
			return false, err
		}
	}
	slices.SortStableFunc(recs, func(a, b sfRecord) int { return a.ModifiedAt.Compare(b.ModifiedAt) })
	linked, err := linkedIDs(ctx, pool)
	if err != nil {
		return false, err
	}
	received := 0
	for _, rec := range recs {
		one, err := s.pullOne(ctx, pool, a, rec, linked[rec.Type+"/"+rec.ID], s.now())
		if err != nil {
			return false, fmt.Errorf("salesforce: receive %s before sending: %w", rec.Type, err)
		}
		received += one.Received
	}
	return received > 0, nil
}
