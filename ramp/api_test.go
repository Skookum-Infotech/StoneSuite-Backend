package ramp

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The body Ramp's POST /vendors takes: the contact is one object, not a list.
func TestVendorCreateBody(t *testing.T) {
	raw, err := json.Marshal(vendorCreate{Name: "Acme", ExternalID: "u-1", Contact: vendorContact{Email: "ap@acme.test"}})
	require.NoError(t, err)
	assert.JSONEq(t, `{"name":"Acme","external_vendor_id":"u-1","business_vendor_contacts":{"email":"ap@acme.test"}}`, string(raw))
}
