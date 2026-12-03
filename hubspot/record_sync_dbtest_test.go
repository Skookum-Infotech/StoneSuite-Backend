//go:build dbtest

package hubspot

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/syncrule"
)

func TestSyncRecordKeepsANewerHubSpotEdit(t *testing.T) {
	e := newPullEnv(t)
	lead := e.record(typeLead, "HSPull Send", "send@hspull.test")
	_, err := e.svc.SyncRecord(e.ctx, e.pool, lead)
	require.NoError(t, err, "a first send has no contact to read")
	id := e.contactOf(lead)

	e.hub.edit(id, propPhone, "555-0199") // HubSpot edits the phone
	time.Sleep(20 * time.Millisecond)
	e.exec(`UPDATE customer SET customer_addr_city = 'Dallas', customer_edited_at = clock_timestamp() WHERE customer_uuid = $1::uuid`, lead)

	res, err := e.svc.SyncRecord(e.ctx, e.pool, lead)
	require.NoError(t, err)
	assert.Equal(t, "Dallas", e.hub.value(id, propCity), "StoneSuite's own edit is sent")
	// The whole record was edited after the phone, so StoneSuite's phone is the later one.
	assert.Equal(t, "555-0100", e.hub.value(id, propPhone))
	assert.Zero(t, res.Received)

	e.hub.edit(id, propPhone, "555-0200") // nothing edited in StoneSuite since
	res, err = e.svc.SyncRecord(e.ctx, e.pool, lead)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Received)
	assert.Equal(t, "555-0200", e.hub.value(id, propPhone), "the newer HubSpot phone is not overwritten")
	assert.Equal(t, "555-0200", e.load(lead).Phone)
}

func TestSyncRecordSendsOverHubSpotWhenTheRuleSaysSo(t *testing.T) {
	e := newPullEnv(t)
	cust := e.record(typeCustomer, "HSPull Rule", "rule@hspull.test")
	e.sync()
	id := e.contactOf(cust)
	require.NoError(t, syncrule.Set(e.ctx, e.pool, syncrule.EntityCustomer, syncrule.SourceNone, ""))
	e.hub.edit(id, propPhone, "555-0199")
	_, err := e.svc.SyncRecord(e.ctx, e.pool, cust)
	require.NoError(t, err)
	assert.Equal(t, "555-0100", e.load(cust).Phone)
	assert.Equal(t, "555-0100", e.hub.value(id, propPhone), "StoneSuite alone decides, and it was told to send")
}

func TestSyncRecordMakesADeletedContactAgain(t *testing.T) {
	e := newPullEnv(t)
	lead := e.record(typeLead, "HSPull Gone", "gone@hspull.test")
	e.sync()
	old := e.contactOf(lead)
	e.hub.mu.Lock()
	delete(e.hub.objects, "contacts/"+old)
	e.hub.mu.Unlock()
	res, err := e.svc.SyncRecord(e.ctx, e.pool, lead)
	require.NoError(t, err)
	assert.Equal(t, ActionCreated, res.Action)
	assert.NotEqual(t, old, e.contactOf(lead))
}
