package quickbooks

import "testing"

// TestHoldsCursor pins when a skipped record keeps the pull cursor where it was.
// A QuickBooks record that could not be imported (no StoneSuite record yet) is
// skipped because something on this side is missing, e.g. its customer is still a
// Draft. If the cursor moved past it, activating the customer later would never
// bring the record in, since the next pull only asks for records edited after the
// cursor.
func TestHoldsCursor(t *testing.T) {
	tests := []struct {
		name      string
		direction string
		localID   string
		want      bool
	}{
		{"import skipped: nothing local yet", DirectionPull, "", true},
		{"pull skipped on a linked record: a QuickBooks edit re-surfaces it", DirectionPull, "local-1", false},
		{"push skipped: pushes never use the pull cursor", DirectionPush, "local-1", false},
		{"push skipped with no local id", DirectionPush, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := holdsCursor(tc.direction, tc.localID); got != tc.want {
				t.Fatalf("holdsCursor(%q, %q) = %v, want %v", tc.direction, tc.localID, got, tc.want)
			}
		})
	}
}
