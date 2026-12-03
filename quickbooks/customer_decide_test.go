package quickbooks

import (
	"testing"
	"time"
)

func TestDecide(t *testing.T) {
	early := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	late := early.Add(time.Hour)

	tests := []struct {
		name string
		in   decideInput
		want action
	}{
		{"nothing changed", decideInput{LocalHash: "a", QBOHash: "a", Stored: "a"}, actNone},
		{"only StoneSuite changed", decideInput{LocalHash: "b", QBOHash: "a", Stored: "a"}, actPush},
		{"only QuickBooks changed", decideInput{LocalHash: "a", QBOHash: "b", Stored: "a"}, actPull},
		{"both changed to the same thing", decideInput{LocalHash: "b", QBOHash: "b", Stored: "a"}, actRecord},
		{"both changed, QuickBooks newer", decideInput{LocalHash: "b", QBOHash: "c", Stored: "a", LocalAt: early, QBOAt: late}, actPull},
		{"both changed, StoneSuite newer", decideInput{LocalHash: "b", QBOHash: "c", Stored: "a", LocalAt: late, QBOAt: early}, actPush},
		{"both changed, tie goes to StoneSuite", decideInput{LocalHash: "b", QBOHash: "c", Stored: "a", LocalAt: early, QBOAt: early}, actPush},
		{"never synced, identical", decideInput{LocalHash: "a", QBOHash: "a"}, actRecord},
		{"never synced, QuickBooks newer", decideInput{LocalHash: "a", QBOHash: "b", LocalAt: early, QBOAt: late}, actPull},
		{"never synced, StoneSuite newer", decideInput{LocalHash: "a", QBOHash: "b", LocalAt: late, QBOAt: early}, actPush},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := decide(tc.in); got != tc.want {
				t.Errorf("decide(%+v) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestWithoutPull(t *testing.T) {
	early := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	late := early.Add(time.Hour)
	tests := []struct {
		name string
		in   decideInput
		want action
	}{
		{"only QuickBooks changed: left alone", decideInput{LocalHash: "a", QBOHash: "b", Stored: "a"}, actNone},
		{"both changed, QuickBooks newer: StoneSuite wins", decideInput{LocalHash: "b", QBOHash: "c", Stored: "a", LocalAt: early, QBOAt: late}, actPush},
		{"never synced, QuickBooks newer: StoneSuite wins", decideInput{LocalHash: "a", QBOHash: "b", LocalAt: early, QBOAt: late}, actPush},
		{"only StoneSuite changed: still pushed", decideInput{LocalHash: "b", QBOHash: "a", Stored: "a"}, actPush},
		{"both the same: still recorded", decideInput{LocalHash: "b", QBOHash: "b", Stored: "a"}, actRecord},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := withoutPull(decide(tc.in), tc.in); got != tc.want {
				t.Errorf("withoutPull(%+v) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}
