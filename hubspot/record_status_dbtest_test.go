//go:build dbtest

package hubspot

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecordStatusesFollowTheConversion(t *testing.T) {
	e := newPullEnv(t)
	lead := e.record(typeLead, "HSPull Lead", "lead@hspull.test")
	other := e.record(typeLead, "HSPull Other", "other@hspull.test")
	read := func() (RecordStatus, RecordStatus, RecordStatus) {
		t.Helper()
		const unknown = "00000000-0000-4000-8000-000000000001"
		got, err := RecordStatuses(e.ctx, e.pool, []string{other, unknown, lead})
		require.NoError(t, err)
		require.Len(t, got, 3)
		assert.Equal(t, []string{other, unknown, lead}, []string{got[0].ID, got[1].ID, got[2].ID}, "answers in the order asked")
		assert.Equal(t, RecordNotSynced, got[1].State)
		return got[0], got[1], got[2]
	}

	_, _, l := read()
	assert.Equal(t, RecordNotSynced, l.State)

	e.sync()
	contact := e.contactOf(lead)
	o, _, l := read()
	assert.Equal(t, RecordSynced, l.State)
	assert.Equal(t, contact, l.ContactID)
	assert.NotNil(t, l.LastSyncedAt)
	assert.Equal(t, RecordSynced, o.State)
	assert.NotEqual(t, contact, o.ContactID)

	// Converted but not pushed yet: the person is still the same HubSpot contact.
	customer := e.record(typeCustomer, "HSPull Customer", "lead@hspull.test")
	e.exec(`UPDATE customer SET customer_parent_id = (SELECT customer_id FROM customer WHERE customer_uuid = $1::uuid)
		WHERE customer_uuid = $2::uuid`, lead, customer)
	got, err := RecordStatuses(e.ctx, e.pool, []string{customer})
	require.NoError(t, err)
	assert.Equal(t, RecordSynced, got[0].State)
	assert.Equal(t, contact, got[0].ContactID)

	// The customer's failed push shows on the lead it came from, and on nobody else.
	require.NoError(t, LogSync(e.ctx, e.pool, LogEntry{ObjectType: ObjectContact, Direction: DirectionPush,
		LocalID: customer, Status: StatusError, Message: "boom"}))
	o, _, l = read()
	assert.Equal(t, RecordFailed, l.State)
	assert.Equal(t, "boom", l.Message)
	assert.Equal(t, RecordSynced, o.State)

	_, err = e.svc.SyncRecord(e.ctx, e.pool, customer)
	require.NoError(t, err)
	_, _, l = read()
	assert.Equal(t, RecordSynced, l.State, "a later push puts it right")
}
