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

func TestValidation(t *testing.T) {
	assert.True(t, validEntity(EntityCustomer))
	assert.False(t, validEntity("lead"))
	for _, s := range []string{SourceAuto, SourceQuickBooks, SourceHubSpot, SourceSalesforce, SourceNone} {
		assert.True(t, validSource(s), s)
	}
	assert.False(t, validSource("zoho"))
	assert.False(t, validSource(""))
}
