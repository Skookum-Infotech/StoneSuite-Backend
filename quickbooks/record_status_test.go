package quickbooks

import (
	"strconv"
	"testing"
	"time"
)

func ptr[T any](v T) *T { return &v }

func TestDeriveRecordStatus(t *testing.T) {
	synced := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	before, after := synced.Add(-time.Minute), synced.Add(time.Minute)

	tests := []struct {
		name      string
		facts     recordFacts
		wantState string
		wantMsg   string
	}{
		{name: "never seen by the sync", facts: recordFacts{}, wantState: RecordNotSynced},
		{
			name:      "linked, nothing in the log",
			facts:     recordFacts{qboID: ptr("9"), syncedAt: &synced},
			wantState: RecordSynced,
		},
		{
			name:      "linked, newest log row is a success",
			facts:     recordFacts{qboID: ptr("9"), syncedAt: &synced, logStatus: ptr(StatusOK), logAt: &after},
			wantState: RecordSynced,
		},
		{
			name:      "an old failure that a later sync has put right",
			facts:     recordFacts{qboID: ptr("9"), syncedAt: &synced, logStatus: ptr(StatusError), logMsg: ptr("old"), logAt: &before},
			wantState: RecordSynced,
		},
		{
			name:      "linked, then a newer failure",
			facts:     recordFacts{qboID: ptr("9"), syncedAt: &synced, logStatus: ptr(StatusError), logMsg: ptr("QuickBooks said no"), logAt: &after},
			wantState: RecordFailed,
			wantMsg:   "QuickBooks said no",
		},
		{
			name:      "never linked and it failed",
			facts:     recordFacts{logStatus: ptr(StatusError), logMsg: ptr("Skipped Invoice 7: its customer is not in QuickBooks"), logAt: &after},
			wantState: RecordFailed,
			wantMsg:   "Skipped Invoice 7: its customer is not in QuickBooks",
		},
		{
			name:      "never linked, only a success row (an unlinked void, say)",
			facts:     recordFacts{logStatus: ptr(StatusOK), logAt: &after},
			wantState: RecordNotSynced,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := deriveRecordStatus("rec-1", tc.facts)
			if got.State != tc.wantState {
				t.Fatalf("state = %q, want %q", got.State, tc.wantState)
			}
			if got.Message != tc.wantMsg {
				t.Fatalf("message = %q, want %q", got.Message, tc.wantMsg)
			}
			if got.ID != "rec-1" {
				t.Fatalf("id = %q", got.ID)
			}
			if tc.facts.qboID != nil && got.QBOID != *tc.facts.qboID {
				t.Fatalf("qboId = %q", got.QBOID)
			}
		})
	}
}

func TestCleanRecordIDs(t *testing.T) {
	t.Run("trims, drops blanks and repeats, keeps order", func(t *testing.T) {
		got := cleanRecordIDs([]string{" a ", "", "b", "a", "  ", "c"})
		want := []string{"a", "b", "c"}
		if len(got) != len(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("got %v, want %v", got, want)
			}
		}
	})
	t.Run("caps one lookup", func(t *testing.T) {
		in := make([]string, MaxRecordStatusIDs+25)
		for i := range in {
			in[i] = strconv.Itoa(i)
		}
		if got := cleanRecordIDs(in); len(got) != MaxRecordStatusIDs {
			t.Fatalf("len = %d, want %d", len(got), MaxRecordStatusIDs)
		}
	})
	t.Run("nothing in, nothing out", func(t *testing.T) {
		if got := cleanRecordIDs(nil); len(got) != 0 {
			t.Fatalf("got %v", got)
		}
	})
}

func TestIsRecordEntity(t *testing.T) {
	for _, et := range []string{EntityCustomer, EntityItem, EntityInvoice, EntityPayment, EntityCreditMemo, EntityRefund} {
		if !IsRecordEntity(et) {
			t.Errorf("%q should be a record entity", et)
		}
	}
	for _, et := range []string{EntityCreditApp, "company", "", "estimate"} {
		if IsRecordEntity(et) {
			t.Errorf("%q should not be a record entity", et)
		}
	}
}
