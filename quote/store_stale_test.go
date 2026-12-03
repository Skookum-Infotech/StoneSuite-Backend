package quote

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestClampStaleLimit(t *testing.T) {
	tests := []struct {
		name string
		in   int
		want int
	}{
		{"zero defaults to cap", 0, StaleSentMaxRows},
		{"negative defaults to cap", -3, StaleSentMaxRows},
		{"within range kept", 25, 25},
		{"at cap kept", StaleSentMaxRows, StaleSentMaxRows},
		{"over cap clamped", StaleSentMaxRows + 1, StaleSentMaxRows},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, clampStaleLimit(tc.in))
		})
	}
}

func TestStaleUpperBound(t *testing.T) {
	cutoff := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC), staleUpperBound(cutoff))
}
