//go:build dbtest

package salesforce

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// place sets a record's address; an empty country is left unset.
func (e *env) place(uuid, country, state string) {
	e.t.Helper()
	e.exec(`UPDATE customer SET
		customer_addr_country = (SELECT country_id FROM lkp_country WHERE country_name = $2),
		customer_addr_state = (SELECT state_id FROM lkp_state WHERE state_name = $3)
		WHERE customer_uuid = $1::uuid`, uuid, country, state)
}

func TestPlacesGoByTheNamesSalesforceLists(t *testing.T) {
	tests := []struct {
		name, country, state   string
		wantCountry, wantState any
		leftOut                []string
	}{
		{"the United States", localUnitedStates, "California", "United States", "California", nil},
		{"a state without its country", "", "Texas", "United States", "Texas", nil},
		{"a state the org does not list", "Mexico", "Chihuahua", "Mexico", nil, []string{fState}},
		{"a country the org does not list", "India", "Kerala", nil, nil, []string{fCountry}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			lead := e.record(typeLead, "SFPull Place", "place@sfpull.test", "")
			e.place(lead, tc.country, tc.state)
			res, err := e.svc.SyncRecord(e.ctx, e.pool, lead)
			require.NoError(t, err)
			assert.Equal(t, tc.leftOut, res.LeftOut)
			id := e.idOf(ObjectLead, lead)
			assert.Equal(t, tc.wantCountry, e.org.value("Lead", id, "Country"))
			assert.Equal(t, tc.wantState, e.org.value("Lead", id, "State"))

			before := e.load(lead)
			assert.Equal(t, SyncResult{Unchanged: 1}, e.sync(), "nothing is sent or taken again")
			assert.Equal(t, before, e.load(lead))
		})
	}
}

func TestMovedCustomerKeepsSyncingWhenItsNewStateIsNotListed(t *testing.T) {
	e := newEnv(t)
	customer := e.record(typeCustomer, "SFPull Moved", "moved@sfpull.test", "")
	e.place(customer, localUnitedStates, "California")
	e.sync()
	e.place(customer, "Mexico", "Chihuahua")
	assert.Equal(t, 1, e.sync().Updated)
	account, contact := e.idOf(ObjectAccount, customer), e.idOf(ObjectContact, customer)
	assert.Equal(t, "Mexico", e.org.value("Account", account, "BillingCountry"))
	assert.Nil(t, e.org.value("Account", account, "BillingState"), "not left in California, Mexico")
	assert.Equal(t, "Mexico", e.org.value("Contact", contact, "MailingCountry"))
	var msg string
	require.NoError(t, e.pool.QueryRow(e.ctx, `SELECT message FROM sf_sync_log ORDER BY id DESC LIMIT 1`).Scan(&msg))
	assert.Contains(t, msg, "without its state")
}
