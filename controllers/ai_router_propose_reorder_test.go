package controllers

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/authz"
	"stonesuite-backend/globalsearch"
	"stonesuite-backend/proposedaction"
	"stonesuite-backend/purchaseorder"
	"stonesuite-backend/replenishment"
)

func reorderFake() *proposeFake {
	f := newProposeFake()
	f.repl = replenishment.Result{Items: []replenishment.Item{
		{InventoryItemID: testItem1, SKU: "SLAB-1", Needed: 12},
		{InventoryItemID: testItem2, SKU: "SLAB-2", Needed: 4},
		{InventoryItemID: "44444444-4444-4444-4444-444444444443", SKU: "SLAB-3", Needed: 0},
	}}
	return f
}

func TestReorderProposals(t *testing.T) {
	f := reorderFake()
	f.vendors = map[string]purchaseorder.LastVendor{testItem1: {VendorUUID: testVendorA, VendorName: "Granite Co", UnitPrice: 250}}
	out, sink := f.run(`{"template":"reorder_low_stock","slots":{}}`)

	assert.Equal(t, routeRouterProposed, out.route)
	assert.Equal(t, 1, f.llmCalls)
	assert.Equal(t, []string{"pa-1"}, sink.IDs())
	require.Len(t, f.proposals, 1)
	p := f.proposals[0]
	assert.Equal(t, string(authz.ResourcePurchaseOrder), p.Resource)
	assert.Equal(t, proposedaction.Caller{IdentityID: propIdentity, UserID: propUser}, p.Caller)
	assert.Equal(t, proposedaction.SourceAgent, p.Source)
	var got poProposal
	require.NoError(t, json.Unmarshal(p.Payload, &got))
	assert.Equal(t, "reorder:"+testVendorA, got.SourceRef)
	assert.Equal(t, testVendorA, got.VendorID)
	assert.Equal(t, []poLineProposal{{ItemID: testItem1, Qty: 12, UnitPrice: 250}}, got.Lines)
	assert.Contains(t, out.res.Answer, "No vendor on record (not proposed): SLAB-2.")
	assert.Contains(t, out.res.Answer, "1 draft purchase order")
}

func TestReorderNamedVendorAndGuards(t *testing.T) {
	f := reorderFake()
	f.entities = map[string][]globalsearch.Result{"vendor": {{ID: testVendorA, DisplayName: "Granite Co"}}}
	f.vendors = map[string]purchaseorder.LastVendor{testItem1: {VendorUUID: "other", VendorName: "Other", UnitPrice: 99}}
	f.run(`{"template":"reorder_low_stock","slots":{"vendor_name":"Granite Co"}}`)
	require.Len(t, f.proposals, 1)
	var got poProposal
	require.NoError(t, json.Unmarshal(f.proposals[0].Payload, &got))
	assert.Equal(t, testVendorA, got.VendorID)
	assert.Equal(t, []poLineProposal{{ItemID: testItem1, Qty: 12, UnitPrice: 99}, {ItemID: testItem2, Qty: 4, UnitPrice: 0}}, got.Lines)

	f = reorderFake()
	f.reorderOK = false
	out, _ := f.run(`{"template":"reorder_low_stock","slots":{}}`)
	assert.Equal(t, routeRouterRefused, out.route)
	assert.Equal(t, reasonNoAccess, out.reason)
	assert.Equal(t, "You need Replenishment access to reorder stock.", out.res.Answer)
	assert.Empty(t, f.proposals)

	f = reorderFake()
	f.createOK = false
	out, _ = f.run(`{"template":"reorder_low_stock","slots":{}}`)
	assert.Equal(t, "You don't have permission to create purchase orders.", out.res.Answer)
	assert.Empty(t, f.proposals)

	f = newProposeFake()
	out, _ = f.run(`{"template":"reorder_low_stock","slots":{}}`)
	assert.Equal(t, "Nothing is below its reorder point.", out.res.Answer)
	assert.Empty(t, f.proposals)
}

func TestReorderSplitsLargeVendorGroups(t *testing.T) {
	f := newProposeFake()
	f.vendors = map[string]purchaseorder.LastVendor{}
	for i := 0; i < 120; i++ {
		id := fmt.Sprintf("44444444-4444-4444-4444-%012d", i)
		f.repl.Items = append(f.repl.Items, replenishment.Item{InventoryItemID: id, SKU: id, Needed: 1})
		f.vendors[id] = purchaseorder.LastVendor{VendorUUID: testVendorA, VendorName: "Granite Co"}
	}
	f.run(`{"template":"reorder_low_stock","slots":{}}`)
	require.Len(t, f.proposals, 3)
	var last poProposal
	require.NoError(t, json.Unmarshal(f.proposals[2].Payload, &last))
	assert.Len(t, last.Lines, 20)
	assert.Equal(t, "reorder:"+testVendorA+":3", last.SourceRef)
}
