package agentaction

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"stonesuite-backend/authz"
	"stonesuite-backend/proposedaction"
)

const (
	testUUID  = "11111111-2222-3333-4444-555555555555"
	testUUID2 = "66666666-7777-8888-9999-000000000000"
)

func TestRegister_BothKeys(t *testing.T) {
	reg := proposedaction.NewRegistry()
	require.NoError(t, Register(reg))
	for _, res := range []authz.Resource{authz.ResourceCRMActivity, authz.ResourcePurchaseOrder} {
		_, ok := reg.Lookup(string(res), proposedaction.KindCreate)
		assert.Truef(t, ok, "missing executor for %s", res)
	}
	assert.Error(t, Register(reg), "second registration must be a duplicate error")
}

func TestCRMTask_Validate(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	tests := []struct {
		name    string
		payload string
		ok      bool
	}{
		{"valid", `{"sourceRef":"r1","customerId":"` + testUUID + `","subject":"Call back","body":"line1\nline2"}`, true},
		{"bad uuid", `{"sourceRef":"r1","customerId":"x","subject":"s"}`, false},
		{"missing subject", `{"sourceRef":"r1","customerId":"` + testUUID + `"}`, false},
		{"missing sourceRef", `{"customerId":"` + testUUID + `","subject":"s"}`, false},
		{"subject too long", `{"sourceRef":"r","customerId":"` + testUUID + `","subject":"` + long(201) + `"}`, false},
		{"body too long", `{"sourceRef":"r","customerId":"` + testUUID + `","subject":"s","body":"` + long(2001) + `"}`, false},
		{"sourceRef too long", `{"sourceRef":"` + long(101) + `","customerId":"` + testUUID + `","subject":"s"}`, false},
		{"unknown field", `{"sourceRef":"r","customerId":"` + testUUID + `","subject":"s","x":1}`, false},
		{"trailing data", `{"sourceRef":"r","customerId":"` + testUUID + `","subject":"s"} {}`, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := crmActivityExecutor{}.Validate(context.Background(), json.RawMessage(tc.payload))
			if tc.ok {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorIs(t, err, proposedaction.ErrInvalidPayload)
		})
	}
}

func TestCRMTask_Preview(t *testing.T) {
	p, err := crmActivityExecutor{}.Preview(context.Background(),
		json.RawMessage(`{"sourceRef":"r","customerId":"`+testUUID+`","customerName":"Acme","subject":"Call back"}`))
	require.NoError(t, err)
	assert.Contains(t, p.Title, "Call back")
	assert.Contains(t, p.Summary, "Acme")
	assert.Equal(t, "Customer", p.Fields[1].Label)
}

func TestParentResource(t *testing.T) {
	tests := []struct {
		code string
		want authz.Resource
		ok   bool
	}{
		{"LEAD", authz.ResourceLead, true},
		{"PROS", authz.ResourceProspect, true},
		{"CUST", authz.ResourceCustomer, true},
		{"???", "", false},
	}
	for _, tc := range tests {
		got, ok := parentResource(tc.code)
		assert.Equal(t, tc.want, got)
		assert.Equal(t, tc.ok, ok)
	}
}

func poJSON(lines string) json.RawMessage {
	return json.RawMessage(`{"sourceRef":"r","vendorId":"` + testUUID + `","vendorName":"Stone Co","lines":` + lines + `}`)
}

func TestPO_Validate(t *testing.T) {
	line := `{"itemId":"` + testUUID2 + `","qty":2,"unitPrice":10}`
	many := "[" + strings.Repeat(line+",", 50) + line + "]"
	tests := []struct {
		name    string
		payload json.RawMessage
		ok      bool
	}{
		{"valid", poJSON("[" + line + "]"), true},
		{"zero price ok", poJSON(`[{"itemId":"` + testUUID2 + `","qty":1,"unitPrice":0}]`), true},
		{"no lines", poJSON("[]"), false},
		{"51 lines", poJSON(many), false},
		{"zero qty", poJSON(`[{"itemId":"` + testUUID2 + `","qty":0,"unitPrice":1}]`), false},
		{"negative price", poJSON(`[{"itemId":"` + testUUID2 + `","qty":1,"unitPrice":-1}]`), false},
		{"bad item id", poJSON(`[{"itemId":"nope","qty":1,"unitPrice":1}]`), false},
		{"bad vendor id", json.RawMessage(`{"sourceRef":"r","vendorId":"v","lines":[` + line + `]}`), false},
		{"huge qty", poJSON(`[{"itemId":"` + testUUID2 + `","qty":1e12,"unitPrice":1}]`), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := purchaseOrderExecutor{}.Validate(context.Background(), tc.payload)
			if tc.ok {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorIs(t, err, proposedaction.ErrInvalidPayload)
		})
	}
}

func TestPO_Preview(t *testing.T) {
	p, err := purchaseOrderExecutor{}.Preview(context.Background(),
		poJSON(`[{"itemId":"`+testUUID2+`","qty":2,"unitPrice":10.5},{"itemId":"`+testUUID2+`","qty":1,"unitPrice":4}]`))
	require.NoError(t, err)
	assert.Contains(t, p.Title, "Stone Co")
	assert.Equal(t, []proposedaction.PreviewField{
		{Label: "Vendor", Value: "Stone Co"},
		{Label: "Lines", Value: "2"},
		{Label: "Total", Value: "$25.00"},
	}, p.Fields)
}
