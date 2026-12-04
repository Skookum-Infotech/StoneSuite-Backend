package salesforce

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestDeriveRecordStatus(t *testing.T) {
	synced := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	before, after := synced.Add(-time.Minute), synced.Add(time.Minute)
	lead, account, contact, okStatus, errStatus, msg := "00Q1", "0011", "0031", StatusOK, StatusError, "boom"
	tests := []struct {
		name  string
		facts recordFacts
		want  RecordStatus
	}{
		{"never sent", recordFacts{}, RecordStatus{ID: "u", State: RecordNotSynced}},
		{"a lead in step", recordFacts{leadID: &lead, leadAt: &synced, logStatus: &okStatus, logAt: &after},
			RecordStatus{ID: "u", State: RecordSynced, LeadID: lead, LastSyncedAt: &synced}},
		{"a converted Lead is not offered", recordFacts{leadID: &lead, leadAt: &before, accountID: &account, accountAt: &before, contactID: &contact, contactAt: &synced},
			RecordStatus{ID: "u", State: RecordSynced, AccountID: account, ContactID: contact, LastSyncedAt: &synced}},
		{"converted there without a Contact", recordFacts{leadID: &lead, leadAt: &before, accountID: &account, accountAt: &synced},
			RecordStatus{ID: "u", State: RecordSynced, AccountID: account, LastSyncedAt: &synced}},
		{"the Account went through but the Contact failed",
			recordFacts{accountID: &account, accountAt: &after, contactID: &contact, contactAt: &before, logStatus: &errStatus, logMsg: &msg, logAt: &synced},
			RecordStatus{ID: "u", State: RecordFailed, AccountID: account, ContactID: contact, LastSyncedAt: &before, Message: msg}},
		{"put right since", recordFacts{leadID: &lead, leadAt: &synced, logStatus: &errStatus, logMsg: &msg, logAt: &before},
			RecordStatus{ID: "u", State: RecordSynced, LeadID: lead, LastSyncedAt: &synced}},
		{"first send failed", recordFacts{logStatus: &errStatus, logMsg: &msg, logAt: &after},
			RecordStatus{ID: "u", State: RecordFailed, Message: msg}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, deriveRecordStatus("u", tc.facts))
		})
	}
}
