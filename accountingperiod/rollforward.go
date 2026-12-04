package accountingperiod

import (
	"context"
	"fmt"
	"time"
)

// rollForwardHorizonYears bounds how far beyond today a posting date may create
// fiscal years, so that a mistyped year does not extend the calendar by decades.
const rollForwardHorizonYears = 1

// needsRollForward reports whether date lies past a calendar ending on latestEnd
// and near enough to today for the calendar to be extended to it.
func needsRollForward(latestEnd, date, today time.Time) bool {
	return dayOf(date).After(dayOf(latestEnd)) &&
		!dayOf(date).After(dayOf(today).AddDate(rollForwardHorizonYears, 0, 0))
}

// dayOf drops the time of day, keeping the calendar date.
func dayOf(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// RollForward generates the fiscal years needed to cover date when it falls
// after the last one on record, so that a new year starting does not stop
// documents being posted. A tenant with no fiscal calendar, a date the calendar
// already reaches and a date beyond the horizon are all left alone.
//
// tx MUST be the caller's own transaction: the new years commit or roll back
// with the posting that needed them.
func RollForward(ctx context.Context, tx querier, date time.Time, employeeID int) error {
	return rollForward(ctx, tx, date, time.Now().UTC(), employeeID)
}

func rollForward(ctx context.Context, tx querier, date, today time.Time, employeeID int) error {
	// Unlocked first look: almost every posting falls inside the calendar.
	if _, needed, err := nextYearFor(ctx, tx, date, today); err != nil || !needed {
		return err
	}
	cal, err := lockCalendar(ctx, tx)
	if err != nil {
		return err
	}
	if !cal.Configured {
		return nil
	}
	// Looked at again under the lock: a concurrent posting may have just done it.
	start, needed, err := nextYearFor(ctx, tx, date, today)
	if err != nil || !needed {
		return err
	}
	var base *time.Time
	if cal.BasePeriodStart != nil {
		base = &cal.BasePeriodStart.Time
	}
	for i := 0; i < maxGenerateYears && !start.After(dayOf(date)); i++ {
		fy, err := generateYear(ctx, tx, start, base, actionGenerate, employeeID)
		if err != nil {
			return fmt.Errorf("roll the fiscal calendar forward: %w", err)
		}
		start = FirstOfMonth(fy.End.AddDate(0, 0, 1))
	}
	return nil
}

// nextYearFor returns where the next fiscal year would start, and whether date
// calls for generating it.
func nextYearFor(ctx context.Context, q querier, date, today time.Time) (time.Time, bool, error) {
	start, exists, err := nextFiscalYearStart(ctx, q)
	if err != nil || !exists {
		return time.Time{}, false, err
	}
	return start, needsRollForward(start.AddDate(0, 0, -1), date, today), nil
}
