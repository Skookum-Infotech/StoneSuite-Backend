package glpost

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"stonesuite-backend/accountingperiod"
	"stonesuite-backend/journal"
)

// unreversedEntrySQL selects a document's entry that is still in effect: not
// itself a reversal, and not reversed since.
const unreversedEntrySQL = `
	SELECT je.journal_entry_id, je.entry_date FROM journal_entry je
	 WHERE je.source_type = ANY($1) AND je.source_id = $2::uuid AND NOT je.is_reversal
	   AND NOT EXISTS (SELECT 1 FROM journal_entry r WHERE r.reverses_journal_entry_id = je.journal_entry_id)
	 ORDER BY je.journal_entry_id LIMIT 1`

func unreversedEntry(ctx context.Context, q querier, sourceID string, sourceTypes []string) (id int, date time.Time, found bool, err error) {
	err = q.QueryRow(ctx, unreversedEntrySQL, sourceTypes, sourceID).Scan(&id, &date)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, time.Time{}, false, nil
	}
	if err != nil {
		return 0, time.Time{}, false, fmt.Errorf("find ledger entry in effect for %s: %w", sourceID, err)
	}
	return id, date, true, nil
}

// OnTheBooks reports whether any of the document's entries of sourceTypes is
// still in effect. Such a document must not be deleted: its money would stay in
// the accounts with nothing behind it.
func OnTheBooks(ctx context.Context, q querier, sourceID string, sourceTypes ...string) (bool, error) {
	_, _, found, err := unreversedEntry(ctx, q, sourceID, sourceTypes)
	return found, err
}

// Repost replaces the entry a document has in effect with p, for a document
// whose amounts or date changed after it was posted. The old entry is reversed
// on its own date, so each accounting period keeps the right figures; either
// date falling in a closed period refuses the whole change. A document with no
// entry in effect is left alone: it was never on the books.
//
// The caller MUST hold a lock on the document row, as for PostOnce.
func Repost(ctx context.Context, q querier, p Posting) error {
	originalID, originalDate, found, err := unreversedEntry(ctx, q, p.SourceID, []string{p.SourceType})
	if err != nil || !found {
		return err
	}
	if _, err := journal.ReverseEntry(ctx, q, originalID, originalDate, "Correction: "+p.Memo, p.Actor); err != nil {
		return translate(err, originalDate)
	}
	legs, err := activeLegs(p.Legs)
	if err != nil {
		return err
	}
	if len(legs) < 2 {
		return nil // the new total is zero: the reversal is the whole change
	}
	lines, err := resolveLines(ctx, q, legs)
	if err != nil {
		return err
	}
	if err := accountingperiod.RollForward(ctx, q, p.Date, p.Actor); err != nil {
		return err
	}
	if _, err := journal.CreateEntry(ctx, q, journal.CreateEntryInput{
		EntryDate: p.Date, Memo: p.Memo, SourceType: p.SourceType, SourceID: p.SourceID,
		CreatedBy: p.Actor, Lines: lines,
	}); err != nil {
		return translate(err, p.Date)
	}
	return nil
}
