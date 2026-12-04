//go:build dbtest

package salesforce

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecordStatusesFollowTheConversion(t *testing.T) {
	e := newEnv(t)
	const unknown = "00000000-0000-4000-8000-000000000001"
	lead := e.record(typeLead, "SFPull Lead", "lead@sfpull.test", "")
	other := e.record(typeLead, "SFPull Other", "other@sfpull.test", "")
	read := func(ids ...string) []RecordStatus {
		t.Helper()
		got, err := RecordStatuses(e.ctx, e.pool, ids)
		require.NoError(t, err)
		require.Len(t, got, len(ids))
		for i, id := range ids {
			assert.Equal(t, id, got[i].ID, "answers in the order asked")
		}
		return got
	}
	for _, s := range read(other, unknown, lead) {
		assert.Equal(t, RecordNotSynced, s.State)
	}

	e.sync()
	got := read(other, unknown, lead)
	assert.Equal(t, RecordSynced, got[0].State)
	assert.Equal(t, RecordNotSynced, got[1].State)
	assert.Equal(t, RecordSynced, got[2].State)
	assert.Equal(t, e.idOf(ObjectLead, lead), got[2].LeadID)
	assert.NotEqual(t, got[0].LeadID, got[2].LeadID)
	assert.NotNil(t, got[2].LastSyncedAt)

	// Converting sends an Account, then the Contact fails: both records say so, nobody else does.
	prospect := e.record(typeProspect, "SFPull Lead", "lead@sfpull.test", lead)
	e.exec(`UPDATE customer SET customer_primary_phonenum = '555-0300' WHERE customer_uuid = $1::uuid`, prospect)
	e.org.failContacts = true
	assert.Equal(t, 1, e.sync().Failed)
	got = read(lead, prospect, other)
	assert.Equal(t, RecordFailed, got[0].State)
	assert.Equal(t, RecordFailed, got[1].State)
	assert.NotEmpty(t, got[1].Message)
	assert.Equal(t, RecordSynced, got[2].State)

	// A skipped note does not hide the failure.
	require.NoError(t, LogSync(e.ctx, e.pool, LogEntry{ObjectType: ObjectLead, Direction: DirectionPull,
		LocalID: prospect, Status: StatusSkipped, Message: "note"}))
	assert.Equal(t, RecordFailed, read(prospect)[0].State)

	e.org.failContacts = false
	_, err := e.svc.SyncRecord(e.ctx, e.pool, lead)
	require.NoError(t, err)
	got = read(lead, prospect)
	for _, s := range got {
		assert.Equal(t, RecordSynced, s.State, "sending it again puts it right")
		assert.Empty(t, s.LeadID, "the converted Lead is gone")
		assert.Equal(t, e.idOf(ObjectAccount, prospect), s.AccountID)
		assert.Equal(t, e.idOf(ObjectContact, prospect), s.ContactID)
	}
}

func TestAutomaticSyncSwitchedOffDoesNothing(t *testing.T) {
	e := newEnv(t)
	lead := e.record(typeLead, "SFPull Off", "off@sfpull.test", "")
	require.NoError(t, e.svc.SetAutoSync(e.ctx, e.pool, false))
	require.NoError(t, e.svc.AutoSync(e.ctx, e.pool))
	assert.Empty(t, e.idOf(ObjectLead, lead))
	require.NoError(t, e.svc.SetAutoSync(e.ctx, e.pool, true))
	require.NoError(t, e.svc.AutoSync(e.ctx, e.pool))
	assert.NotEmpty(t, e.idOf(ObjectLead, lead))
}
