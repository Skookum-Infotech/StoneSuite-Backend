package accountingperiod

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestNeedsRollForward(t *testing.T) {
	date := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	latestEnd, today := date(2026, 12, 31), date(2026, 12, 4)
	tests := []struct {
		name string
		date time.Time
		want bool
	}{
		{"inside the calendar", date(2026, 6, 1), false},
		{"last day", date(2026, 12, 31), false},
		{"last day, late in the day", date(2026, 12, 31).Add(23 * time.Hour), false},
		{"first day past it", date(2027, 1, 1), true},
		{"a year from today", date(2027, 12, 4), true},
		{"beyond the horizon", date(2027, 12, 5), false},
		{"mistyped year", date(2062, 1, 4), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, needsRollForward(latestEnd, tt.date, today))
		})
	}
}
