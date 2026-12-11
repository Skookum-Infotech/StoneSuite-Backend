package approvalchain

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// settleableGate decides which gates SettleSatisfiedGates will even look at.
// The two exclusions matter: a gate nobody approves must not auto-advance its
// records (that would invent an approval), and an orphaned gate must stay shut
// so only a super admin can clear it.
func TestSettleableGate(t *testing.T) {
	tests := []struct {
		name             string
		configured, live int
		want             bool
	}{
		{"nobody configured: records are already ungated", 0, 0, false},
		{"every configured approver deactivated: fails closed", 2, 0, false},
		{"one live approver: settleable", 1, 1, true},
		{"two live approvers: settleable", 2, 2, true},
		{"one of two deactivated: settleable at the lower quorum", 2, 1, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, settleableGate(tc.configured, tc.live))
		})
	}
}

// Every gate SettleSatisfiedGates advances a record through has a target
// status to advance it to -- finalize resolves TargetStatusCode, so a blank
// one would fail at the status lookup rather than being skipped.
func TestEveryRegisteredGateHasATargetStatus(t *testing.T) {
	for key, cfg := range registry {
		for _, gate := range cfg.Gates {
			assert.NotEmptyf(t, gate.TargetStatusCode,
				"%s gate %q has no TargetStatusCode", key, gate.StatusCode)
			assert.NotEqualf(t, gate.StatusCode, gate.TargetStatusCode,
				"%s gate %q targets itself", key, gate.StatusCode)
		}
	}
}
