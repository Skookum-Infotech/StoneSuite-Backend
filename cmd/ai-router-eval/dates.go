package main

import (
	"fmt"
	"strings"
	"time"
)

// Phrases in the date-rule table.
const (
	phraseToday       = "today"
	phraseThisWeek    = "this week"
	phraseLastWeek    = "last week"
	phraseThisMonth   = "this month"
	phraseLastMonth   = "last month"
	phraseMonthName   = "in March / March"
	phraseThisQuarter = "this quarter"
	phraseLastQuarter = "last quarter"
	phraseThisYear    = "this year"
	phraseLast30Days  = "last 30 days"
	phraseLast7Days   = "last 7 days"
)

// Calendar constants for the date rules.
const (
	daysPerWeek      = 7
	monthsPerQuarter = 3
	monthsPerYear    = 12
	last30DaysBack   = 29 // "last N days" is N days including today: today-29
	last7DaysBack    = 6  // same rule: today-6
)

// dateFieldDue is the date_field value whose "this ..." periods run to the end of the period.
const dateFieldDue = "due"

// dateRule maps a phrase to an inclusive date range relative to today. DueEnd, when set,
// replaces the range end if date_field is "due" (due dates are in the future).
type dateRule struct {
	Phrase string
	Range  func(today time.Time) (from, to time.Time)
	DueEnd func(today time.Time) time.Time
}

// quarterEnd returns the last day of the calendar quarter containing t.
func quarterEnd(t time.Time) time.Time {
	return monthEnd(quarterStart(t).AddDate(0, monthsPerQuarter-1, 0))
}

// yearEnd returns December 31 of the year containing t.
func yearEnd(t time.Time) time.Time {
	return ymd(t.Year(), time.December, 31)
}

// ymd builds a UTC date.
func ymd(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// monthEnd returns the last day of the month containing t.
func monthEnd(t time.Time) time.Time {
	return ymd(t.Year(), t.Month()+1, 0)
}

// mondayOf returns the Monday of the week containing t (weeks run Monday-Sunday).
func mondayOf(t time.Time) time.Time {
	offset := (int(t.Weekday()) + daysPerWeek - 1) % daysPerWeek
	return t.AddDate(0, 0, -offset)
}

// quarterStart returns the first day of the calendar quarter containing t.
func quarterStart(t time.Time) time.Time {
	q := (int(t.Month()) - 1) / monthsPerQuarter
	return ymd(t.Year(), time.Month(q*monthsPerQuarter+1), 1)
}

// dateRules returns the date-rule table; the prompt and tests are both generated from it.
func dateRules() []dateRule {
	return []dateRule{
		{phraseToday, func(t time.Time) (time.Time, time.Time) { return t, t }, nil},
		{phraseThisWeek, func(t time.Time) (time.Time, time.Time) { return mondayOf(t), mondayOf(t).AddDate(0, 0, daysPerWeek-1) }, nil},
		{phraseLastWeek, func(t time.Time) (time.Time, time.Time) {
			m := mondayOf(t).AddDate(0, 0, -daysPerWeek)
			return m, m.AddDate(0, 0, daysPerWeek-1)
		}, nil},
		{phraseThisMonth, func(t time.Time) (time.Time, time.Time) { return ymd(t.Year(), t.Month(), 1), t }, monthEnd},
		{phraseLastMonth, func(t time.Time) (time.Time, time.Time) {
			first := ymd(t.Year(), t.Month()-1, 1)
			return first, monthEnd(first)
		}, nil},
		{phraseMonthName, func(t time.Time) (time.Time, time.Time) {
			first := ymd(t.Year(), time.March, 1)
			return first, monthEnd(first)
		}, nil},
		{phraseThisQuarter, func(t time.Time) (time.Time, time.Time) { return quarterStart(t), t }, quarterEnd},
		{phraseLastQuarter, func(t time.Time) (time.Time, time.Time) {
			first := quarterStart(t).AddDate(0, -monthsPerQuarter, 0)
			return first, monthEnd(first.AddDate(0, monthsPerQuarter-1, 0))
		}, nil},
		{phraseThisYear, func(t time.Time) (time.Time, time.Time) { return ymd(t.Year(), time.January, 1), t }, yearEnd},
		{phraseLast30Days, func(t time.Time) (time.Time, time.Time) { return t.AddDate(0, 0, -last30DaysBack), t }, nil},
		{phraseLast7Days, func(t time.Time) (time.Time, time.Time) { return t.AddDate(0, 0, -last7DaysBack), t }, nil},
	}
}

// dueTo returns the range end used when date_field is "due"; it equals the normal end unless DueEnd is set.
func (r dateRule) dueTo(today time.Time) time.Time {
	if r.DueEnd != nil {
		return r.DueEnd(today)
	}
	_, to := r.Range(today)
	return to
}

// dateRangeFor returns the from/to strings for a phrase and date_field ("due" extends "this ..." periods to their end).
func dateRangeFor(today time.Time, phrase, field string) (from, to string, err error) {
	for _, r := range dateRules() {
		if r.Phrase == phrase {
			f, t := r.Range(today)
			if field == dateFieldDue {
				t = r.dueTo(today)
			}
			return f.Format(dateLayout), t.Format(dateLayout), nil
		}
	}
	return "", "", fmt.Errorf("unknown date phrase %q", phrase)
}

// dateRange returns the from/to strings for a phrase with the default (created/updated) rule.
func dateRange(today time.Time, phrase string) (from, to string, err error) {
	return dateRangeFor(today, phrase, "")
}

// renderDateTable renders the date rules for today as prompt lines; "due" ends are appended where they differ.
func renderDateTable(today time.Time) string {
	var b strings.Builder
	for _, r := range dateRules() {
		f, t := r.Range(today)
		fmt.Fprintf(&b, "%s: %s..%s", r.Phrase, f.Format(dateLayout), t.Format(dateLayout))
		if due := r.dueTo(today); !due.Equal(t) {
			fmt.Fprintf(&b, " (date_field=due: ..%s)", due.Format(dateLayout))
		}
		b.WriteByte('\n')
	}
	return b.String()
}
