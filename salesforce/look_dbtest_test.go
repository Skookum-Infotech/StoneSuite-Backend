//go:build dbtest

package salesforce

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (e *env) look() bool {
	e.t.Helper()
	changed, err := e.svc.PullIfDue(e.ctx, e.pool)
	require.NoError(e.t, err)
	return changed
}

func TestOpeningRecordsBringsInSalesforceEditsAtMostOncePerInterval(t *testing.T) {
	e := newEnv(t)
	lead := e.record(typeLead, "SFPull Look", "look@sfpull.test", "")
	e.sync()
	id := e.idOf(ObjectLead, lead)
	writes := e.org.writes

	e.org.edit("Lead", id, map[string]any{"Phone": "555-0111"})
	assert.True(t, e.look())
	assert.Equal(t, "555-0111", e.load(lead).Phone)

	e.org.edit("Lead", id, map[string]any{"Phone": "555-0122"})
	assert.False(t, e.look(), "too soon after the last look")
	assert.Equal(t, "555-0111", e.load(lead).Phone)

	e.exec(`UPDATE sf_connection SET looked_at = NULL`)
	assert.True(t, e.look())
	assert.Equal(t, "555-0122", e.load(lead).Phone)

	e.exec(`UPDATE sf_connection SET looked_at = NULL`)
	assert.False(t, e.look(), "nothing new")
	assert.Equal(t, writes, e.org.writes, "looking sends nothing")
}

func TestOpeningRecordsDoesNothingWhenItShouldNot(t *testing.T) {
	e := newEnv(t)
	due := func() bool {
		ok, err := e.svc.claimLook(e.ctx, e.pool)
		require.NoError(t, err)
		return ok
	}

	release, err := lockSync(e.ctx, e.pool)
	require.NoError(t, err)
	assert.False(t, e.look(), "another sync is running, which is not an error")
	release()

	e.exec(`UPDATE sf_connection SET looked_at = NULL, auto_sync = FALSE`)
	assert.False(t, due(), "automatic sync is off")

	e.exec(`UPDATE sf_connection SET auto_sync = TRUE`)
	assert.True(t, due())
	assert.False(t, due(), "someone else just started one")
	e.svc.now = func() time.Time { return time.Now().Add(lookInterval + time.Second) }
	assert.True(t, due())

	e.exec(`DELETE FROM sf_connection`)
	assert.False(t, due(), "not connected")
}
