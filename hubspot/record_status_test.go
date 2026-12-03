package hubspot

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDeriveRecordStatus(t *testing.T) {
	contact, okStatus, errStatus, skipped, msg := "7", StatusOK, StatusError, StatusSkipped, "boom"
	tests := []struct {
		name  string
		facts recordFacts
		want  RecordStatus
	}{
		{"never sent", recordFacts{}, RecordStatus{ID: "u", State: RecordNotSynced}},
		{"in step", recordFacts{contactID: &contact, syncedAt: &syncedAt, logStatus: &okStatus, logAt: &after},
			RecordStatus{ID: "u", State: RecordSynced, ContactID: "7", LastSyncedAt: &syncedAt}},
		{"failed since", recordFacts{contactID: &contact, syncedAt: &syncedAt, logStatus: &errStatus, logMsg: &msg, logAt: &after},
			RecordStatus{ID: "u", State: RecordFailed, ContactID: "7", LastSyncedAt: &syncedAt, Message: "boom"}},
		{"put right since", recordFacts{contactID: &contact, syncedAt: &syncedAt, logStatus: &errStatus, logMsg: &msg, logAt: &before},
			RecordStatus{ID: "u", State: RecordSynced, ContactID: "7", LastSyncedAt: &syncedAt}},
		{"first send failed", recordFacts{logStatus: &errStatus, logMsg: &msg, logAt: &after},
			RecordStatus{ID: "u", State: RecordFailed, Message: "boom"}},
		{"a skipped HubSpot edit is not a failure",
			recordFacts{contactID: &contact, syncedAt: &syncedAt, logStatus: &skipped, logMsg: &msg, logAt: &after},
			RecordStatus{ID: "u", State: RecordSynced, ContactID: "7", LastSyncedAt: &syncedAt}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, deriveRecordStatus("u", tc.facts))
		})
	}
}
