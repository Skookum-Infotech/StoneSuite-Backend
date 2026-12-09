package syncrule

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEffective(t *testing.T) {
	both := map[string]bool{SourceQuickBooks: true, SourceHubSpot: true}
	qboOnly := map[string]bool{SourceQuickBooks: true}
	hsOnly := map[string]bool{SourceHubSpot: true}
	sfOnly := map[string]bool{SourceSalesforce: true}
	crms := map[string]bool{SourceHubSpot: true, SourceSalesforce: true}
	neither := map[string]bool{}

	tests := []struct {
		name      string
		choice    string
		connected map[string]bool
		want      string
	}{
		{"auto with both keeps QuickBooks, as before the rule", SourceAuto, both, SourceQuickBooks},
		{"auto with QuickBooks only", SourceAuto, qboOnly, SourceQuickBooks},
		{"auto with HubSpot only", SourceAuto, hsOnly, SourceHubSpot},
		{"auto with nothing connected", SourceAuto, neither, SourceNone},
		{"HubSpot chosen and connected", SourceHubSpot, both, SourceHubSpot},
		{"QuickBooks chosen and connected", SourceQuickBooks, both, SourceQuickBooks},
		{"chosen system disconnected falls back to automatic", SourceHubSpot, qboOnly, SourceQuickBooks},
		{"chosen QuickBooks disconnected falls back to HubSpot", SourceQuickBooks, hsOnly, SourceHubSpot},
		{"auto with Salesforce only", SourceAuto, sfOnly, SourceSalesforce},
		{"auto prefers HubSpot over Salesforce, as before Salesforce", SourceAuto, crms, SourceHubSpot},
		{"Salesforce chosen and connected", SourceSalesforce, crms, SourceSalesforce},
		{"none stays none even when connected", SourceNone, both, SourceNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, effective(tt.choice, tt.connected))
		})
	}
}

func TestResolveLead(t *testing.T) {
	crms := map[string]bool{SourceHubSpot: true, SourceSalesforce: true}
	hsOnly := map[string]bool{SourceHubSpot: true, SourceQuickBooks: true}
	sfOnly := map[string]bool{SourceSalesforce: true}
	qboOnly := map[string]bool{SourceQuickBooks: true}

	tests := []struct {
		name      string
		choice    string
		connected map[string]bool
		want      string
	}{
		{"auto with both CRMs lets the latest edit win, as before the rule", SourceAuto, crms, SourceLatest},
		{"auto with HubSpot only", SourceAuto, hsOnly, SourceHubSpot},
		{"auto with Salesforce only", SourceAuto, sfOnly, SourceSalesforce},
		{"QuickBooks never changes leads", SourceAuto, qboOnly, SourceNone},
		{"HubSpot pinned", SourceHubSpot, crms, SourceHubSpot},
		{"Salesforce pinned", SourceSalesforce, crms, SourceSalesforce},
		{"pinned CRM disconnected falls back to the other", SourceSalesforce, hsOnly, SourceHubSpot},
		{"none stays none", SourceNone, crms, SourceNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, resolve(EntityLead, tt.choice, tt.connected))
		})
	}
}

func TestAllows(t *testing.T) {
	crms := map[string]bool{SourceHubSpot: true, SourceSalesforce: true}
	assert.True(t, allows(SourceLatest, SourceHubSpot, crms))
	assert.True(t, allows(SourceLatest, SourceSalesforce, crms))
	assert.False(t, allows(SourceLatest, SourceQuickBooks, crms), "latest only covers connected sources")
	assert.True(t, allows(SourceHubSpot, SourceHubSpot, crms))
	assert.False(t, allows(SourceHubSpot, SourceSalesforce, crms))
	assert.False(t, allows(SourceNone, SourceHubSpot, crms))
}

func TestValidation(t *testing.T) {
	assert.True(t, validEntity(EntityCustomer))
	assert.True(t, validEntity(EntityLead))
	assert.False(t, validEntity("vendor"))
	for _, s := range []string{SourceAuto, SourceQuickBooks, SourceHubSpot, SourceSalesforce, SourceNone} {
		assert.True(t, validSource(EntityCustomer, s), s)
	}
	for _, s := range []string{SourceAuto, SourceHubSpot, SourceSalesforce, SourceNone} {
		assert.True(t, validSource(EntityLead, s), s)
	}
	assert.False(t, validSource(EntityLead, SourceQuickBooks), "QuickBooks has no leads")
	assert.False(t, validSource(EntityCustomer, SourceLatest), "latest is never stored")
	assert.False(t, validSource(EntityCustomer, "zoho"))
	assert.False(t, validSource(EntityCustomer, ""))
}
