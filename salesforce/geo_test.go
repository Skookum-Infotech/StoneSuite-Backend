package salesforce

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWithoutRefusedPlace(t *testing.T) {
	refused := func(field string) error {
		return newAPIError(400, []byte(`[{"message":"no","errorCode":"FIELD_INTEGRITY_EXCEPTION","fields":["`+field+`"]}]`))
	}
	full := map[string]any{"Name": "Acme", "BillingState": "Kerala", "BillingCountry": "India"}
	tests := []struct {
		name  string
		body  map[string]any
		err   error
		place string
		want  map[string]any
	}{
		{"state", full, refused("BillingState"), fState, map[string]any{"Name": "Acme", "BillingState": nil, "BillingCountry": "India"}},
		{"country takes the state with it", full, refused("BillingCountryCode"), fCountry, map[string]any{"Name": "Acme", "BillingState": nil, "BillingCountry": nil}},
		{"already blank", map[string]any{"BillingState": nil}, refused("BillingState"), "", nil},
		{"another field", full, refused("Name"), "", nil},
		{"another error", full, newAPIError(400, []byte(`[{"errorCode":"REQUIRED_FIELD_MISSING","fields":["BillingState"]}]`)), "", nil},
		{"no error", full, nil, "", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, place, ok := withoutRefusedPlace(ObjectAccount, tc.body, tc.err)
			assert.Equal(t, tc.place != "", ok)
			assert.Equal(t, tc.place, place)
			assert.Equal(t, tc.want, got)
		})
	}
	assert.Equal(t, "Kerala", full["BillingState"], "the caller's map is untouched")
}

func TestAPIErrorReadsAsASentence(t *testing.T) {
	assert.Equal(t, "Salesforce said: Pick a state.", newAPIError(400, []byte(`[{"message":"Pick a state.","errorCode":"X","fields":["State"]}]`)).Error())
	assert.Equal(t, "salesforce api: status 502: <html>", newAPIError(502, []byte("<html>")).Error())
}
