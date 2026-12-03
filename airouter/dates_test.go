package airouter

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refToday is the reference date the date-table tests are written for.
var refToday = time.Date(2026, time.November, 29, 0, 0, 0, 0, time.UTC)

func TestDateRulesTable(t *testing.T) {
	want := map[string][2]string{
		phraseToday:       {"2026-11-29", "2026-11-29"},
		phraseThisWeek:    {"2026-11-23", "2026-11-29"},
		phraseLastWeek:    {"2026-11-16", "2026-11-22"},
		phraseThisMonth:   {"2026-11-01", "2026-11-29"},
		phraseLastMonth:   {"2026-10-01", "2026-10-31"},
		phraseMonthName:   {"2026-03-01", "2026-03-31"},
		phraseThisQuarter: {"2026-10-01", "2026-11-29"},
		phraseLastQuarter: {"2026-07-01", "2026-09-30"},
		phraseThisYear:    {"2026-01-01", "2026-11-29"},
		phraseLast30Days:  {"2026-10-31", "2026-11-29"},
		phraseLast7Days:   {"2026-11-23", "2026-11-29"},
	}
	rules := dateRules()
	require.Len(t, rules, len(want))
	for _, r := range rules {
		from, to, err := dateRange(refToday, r.Phrase)
		require.NoError(t, err)
		assert.Equal(t, want[r.Phrase], [2]string{from, to}, r.Phrase)
	}
}

func TestDueDateRules(t *testing.T) {
	tests := []struct {
		phrase, field, to string
	}{
		{phraseThisWeek, DateFieldDue, "2026-11-29"},
		{phraseThisMonth, DateFieldDue, "2026-11-30"},
		{phraseThisQuarter, DateFieldDue, "2026-12-31"},
		{phraseThisYear, DateFieldDue, "2026-12-31"},
		{phraseThisMonth, DateFieldCreated, "2026-11-29"},
		{phraseThisMonth, DateFieldUpdated, "2026-11-29"},
		{phraseThisQuarter, DateFieldCreated, "2026-11-29"},
		{phraseThisYear, "", "2026-11-29"},
		{phraseLastMonth, DateFieldDue, "2026-10-31"},
		{phraseLast30Days, DateFieldDue, "2026-11-29"},
	}
	for _, tc := range tests {
		t.Run(tc.phrase+"/"+tc.field, func(t *testing.T) {
			_, to, err := dateRangeFor(refToday, tc.phrase, tc.field)
			require.NoError(t, err)
			assert.Equal(t, tc.to, to)
		})
	}
	_, _, err := dateRangeFor(refToday, "next decade", DateFieldDue)
	assert.Error(t, err)
}

func TestDateRulesAcrossYearBoundary(t *testing.T) {
	jan := time.Date(2027, time.January, 5, 0, 0, 0, 0, time.UTC) // a Tuesday
	tests := []struct {
		phrase, from, to string
	}{
		{phraseLastMonth, "2026-12-01", "2026-12-31"},
		{phraseLastQuarter, "2026-10-01", "2026-12-31"},
		{phraseThisWeek, "2027-01-04", "2027-01-10"},
		{phraseLastWeek, "2026-12-28", "2027-01-03"},
	}
	for _, tc := range tests {
		t.Run(tc.phrase, func(t *testing.T) {
			from, to, err := dateRange(jan, tc.phrase)
			require.NoError(t, err)
			assert.Equal(t, tc.from, from)
			assert.Equal(t, tc.to, to)
		})
	}
}

func TestRenderDateTable(t *testing.T) {
	table := renderDateTable(refToday)
	assert.Contains(t, table, "last week: 2026-11-16..2026-11-22\n")
	assert.Contains(t, table, "this month: 2026-11-01..2026-11-29 (date_field=due: ..2026-11-30)")
	assert.Len(t, dateRules(), len(splitLines(table)))
}

// splitLines splits s on newlines, dropping the trailing empty element.
func splitLines(s string) []string {
	var out []string
	start := 0
	for i := range s {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return out
}
