package main

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// maxPromptTokens is the budget for the system prompt (approximate, len/4).
const maxPromptTokens = 1400

// readmeToday is the date the README date table is written for.
var readmeToday = time.Date(2026, time.November, 29, 0, 0, 0, 0, time.UTC)

func TestDateRulesMatchReadmeTable(t *testing.T) {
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
		from, to, err := dateRange(readmeToday, r.Phrase)
		require.NoError(t, err)
		assert.Equal(t, want[r.Phrase], [2]string{from, to}, r.Phrase)
	}
}

func TestDueDateRules(t *testing.T) {
	tests := []struct {
		phrase, field, to string
	}{
		{phraseThisWeek, "due", "2026-11-29"},
		{phraseThisMonth, "due", "2026-11-30"},
		{phraseThisQuarter, "due", "2026-12-31"},
		{phraseThisYear, "due", "2026-12-31"},
		{phraseThisMonth, "created", "2026-11-29"},
		{phraseThisMonth, "updated", "2026-11-29"},
		{phraseThisQuarter, "created", "2026-11-29"},
		{phraseThisYear, "", "2026-11-29"},
		{phraseLastMonth, "due", "2026-10-31"},
		{phraseLast30Days, "due", "2026-11-29"},
	}
	for _, tc := range tests {
		t.Run(tc.phrase+"/"+tc.field, func(t *testing.T) {
			_, to, err := dateRangeFor(readmeToday, tc.phrase, tc.field)
			require.NoError(t, err)
			assert.Equal(t, tc.to, to)
		})
	}
	_, _, err := dateRangeFor(readmeToday, "next decade", "due")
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

func TestRenderDateTableMatchesReadme(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	require.NoError(t, err)
	for _, r := range dateRules() {
		from, to, err := dateRange(readmeToday, r.Phrase)
		require.NoError(t, err)
		// README rows look like "| last week | 2026-11-16 | 2026-11-22 |"; the March row has a trailing note.
		assert.Contains(t, string(readme), "| "+r.Phrase+" | "+from+" | "+to, r.Phrase)
		_, dueTo, err := dateRangeFor(readmeToday, r.Phrase, dateFieldDue)
		require.NoError(t, err)
		if dueTo != to {
			assert.Contains(t, string(readme), "| "+r.Phrase+" | "+from+" | "+to+" | "+dueTo+" |", r.Phrase+" due column")
		}
	}
	table := renderDateTable(readmeToday)
	assert.Contains(t, table, "last week: 2026-11-16..2026-11-22\n")
	assert.Contains(t, table, "this month: 2026-11-01..2026-11-29 (date_field=due: ..2026-11-30)")
	assert.Equal(t, len(dateRules()), strings.Count(table, "\n"))
}

func TestSystemPrompt(t *testing.T) {
	p, err := buildSystemPrompt(readmeToday)
	require.NoError(t, err)
	assert.Contains(t, p, "2026-11-29 (Sunday)")
	assert.LessOrEqual(t, approxTokens(p), maxPromptTokens)
	for _, name := range templateNames() {
		assert.Contains(t, p, name)
	}
	for _, rt := range recordTypes {
		assert.Contains(t, p, rt)
	}
	assert.Contains(t, p, renderDateTable(readmeToday))
	t.Logf("system prompt: %d chars, ~%d tokens", len(p), approxTokens(p))
}
