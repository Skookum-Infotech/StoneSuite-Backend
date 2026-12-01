package quickbooks

import "testing"

// TestVoidedNote pins how a voided QuickBooks transaction is recognised from its
// memo. QuickBooks zeroes the total and sets the memo to "Voided"; when the
// transaction already had a memo it keeps it after a "Voided - " prefix (seen on a
// payment whose memo became "Voided - Amy claims the pest control did not occur").
func TestVoidedNote(t *testing.T) {
	tests := []struct {
		name string
		note string
		want bool
	}{
		{"plain", "Voided", true},
		{"lower case", "voided", true},
		{"padded", "  Voided  ", true},
		{"original memo kept after the marker", "Voided - Amy claims the pest control did not occur", true},
		{"marker in upper case with memo", "VOIDED - duplicate", true},
		{"empty", "", false},
		{"ordinary memo", "Thanks for your business", false},
		{"word that only starts the same way", "Voidedness", false},
		{"marker not at the start", "Was Voided - later", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := voidedNote(tc.note); got != tc.want {
				t.Fatalf("voidedNote(%q) = %v, want %v", tc.note, got, tc.want)
			}
		})
	}
}
