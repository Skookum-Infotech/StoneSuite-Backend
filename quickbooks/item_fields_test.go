package quickbooks

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSanitizeItemName(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"plain", "Calacatta Gold", "Calacatta Gold"},
		{"colon separates sub-items", "Slab: 3cm", "Slab- 3cm"},
		{"surrounding blanks", "  Slab  ", "Slab"},
		{"cut at QuickBooks' limit", strings.Repeat("x", maxQBOItemName+20), strings.Repeat("x", maxQBOItemName)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { assert.Equal(t, tc.want, SanitizeItemName(tc.in)) })
	}
}

func TestItemHashIgnoresInsignificantDifferences(t *testing.T) {
	base := ItemFields{Name: "Slab", SKU: "S-1", SellCents: 12345, Active: true, IncomeQBOID: "79"}
	same := base
	same.Name, same.SKU = "  Slab ", " S-1"
	assert.Equal(t, base.Hash(), same.Hash(), "blanks around a value are not an edit")
	for name, mutate := range map[string]func(*ItemFields){
		"price":   func(f *ItemFields) { f.SellCents++ },
		"cost":    func(f *ItemFields) { f.BuyCents = 1 },
		"active":  func(f *ItemFields) { f.Active = false },
		"account": func(f *ItemFields) { f.IncomeQBOID = "80" },
		"expense": func(f *ItemFields) { f.ExpenseQBOID = "81" },
	} {
		changed := base
		mutate(&changed)
		assert.NotEqual(t, base.Hash(), changed.Hash(), name)
	}
}

func TestToCents(t *testing.T) {
	for in, want := range map[float64]int64{0: 0, 12.34: 1234, 0.1 + 0.2: 30, 1e6: 100000000} {
		assert.Equal(t, want, toCents(in), "%v", in)
	}
	assert.InDelta(t, 12.34, fromCents(1234), 1e-9)
}

func TestFieldsFromQBOItem(t *testing.T) {
	const raw = `{
		"Id": "9", "SyncToken": "2", "Name": "Calacatta Gold (deleted)", "Type": "NonInventory", "Sku": "CG-1",
		"Description": "Italian marble", "Active": false, "UnitPrice": 125.5, "PurchaseCost": 80,
		"IncomeAccountRef": {"value": "79"}, "ExpenseAccountRef": {"value": "80"},
		"MetaData": {"LastUpdatedTime": "2026-11-01T10:20:30-08:00"}
	}`
	var q qboItem
	require.NoError(t, json.Unmarshal([]byte(raw), &q))
	want := ItemFields{Name: "Calacatta Gold", SKU: "CG-1", Description: "Italian marble",
		SellCents: 12550, BuyCents: 8000, IncomeQBOID: "79", ExpenseQBOID: "80"}
	assert.Equal(t, want, fieldsFromQBOItem(q), "the (deleted) marker QuickBooks adds is not part of the name")
	assert.False(t, q.MetaData.LastUpdatedTime.IsZero())
}

func TestQBOItemSyncable(t *testing.T) {
	for typ, want := range map[string]bool{"NonInventory": true, "Service": true, "Inventory": true, "Category": false, "Group": false, "": false} {
		assert.Equal(t, want, qboItem{Type: typ}.syncable(), typ)
	}
}

func TestWithBlanksFrom(t *testing.T) {
	local := ItemFields{SKU: "S-1", Description: "d", IncomeQBOID: "79", ExpenseQBOID: "80", SellCents: 5}
	got := ItemFields{Name: "x", SellCents: 9}.withBlanksFrom(local)
	assert.Equal(t, ItemFields{Name: "x", SKU: "S-1", Description: "d", IncomeQBOID: "79", ExpenseQBOID: "80", SellCents: 9}, got,
		"what QuickBooks lacks is filled in; what it has is kept")
}

func TestItemBody(t *testing.T) {
	f := ItemFields{Name: "Slab: A", SKU: "S-1", SellCents: 1050, BuyCents: 700, Active: true, IncomeQBOID: "79"}

	create := itemBody(f, "", "", "")
	assert.Equal(t, "Slab- A", create["Name"])
	assert.Equal(t, itemTypeCreated, create["Type"], "a created item is NonInventory so QuickBooks holds no quantity")
	assert.InDelta(t, 10.5, create["UnitPrice"], 1e-9)
	assert.Equal(t, qboRef{Value: "79"}, create["IncomeAccountRef"])
	for _, absent := range []string{"Id", "ExpenseAccountRef", "Description"} {
		assert.NotContains(t, create, absent, "empty values are left out, not sent blank")
	}

	update := itemBody(f, "9", "3", itemTypeInventory)
	assert.Equal(t, "9", update["Id"])
	assert.Equal(t, "3", update["SyncToken"])
	assert.Equal(t, true, update["sparse"])
	assert.Equal(t, itemTypeInventory, update["Type"], "an update keeps the item's own type")
}
