package quickbooks

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAccountMatcher(t *testing.T) {
	locals := []localAccount{
		{ID: 1, UUID: "u-sales", Code: "4000", Name: "Sales"},
		{ID: 2, UUID: "u-cogs", Code: "5000", Name: "Cost of Goods Sold"},
		{ID: 3, UUID: "u-misc", Code: "6100", Name: "Misc Expense"},
		{ID: 4, UUID: "u-none", Code: "7777", Name: "Nowhere"},
		{ID: 5, UUID: "u-nocode", Code: "", Name: "Freight Income"},
	}
	qbos := []qboAccount{
		{ID: "79", Name: "Sales of Product Income", AcctNum: "4000", Active: true},
		{ID: "80", Name: "cost of goods sold", Active: true},
		{ID: "81", Name: "Misc Expense", AcctNum: "9999", Active: false},
		{ID: "82", Name: "Misc Expense", Active: true},
		{ID: "83", Name: "Freight Income", Active: true},
	}
	m := newAccountMatcher(locals, qbos)

	assert.Equal(t, "79", m.toQBO["u-sales"], "an account number match wins even when the names differ")
	assert.Equal(t, "80", m.toQBO["u-cogs"], "no number: the name matches, ignoring case")
	assert.Equal(t, "82", m.toQBO["u-misc"], "an active account is preferred over an inactive one")
	assert.Equal(t, "83", m.toQBO["u-nocode"], "an account with no code matches by name")
	assert.NotContains(t, m.toQBO, "u-none", "an account QuickBooks lacks has no match")
	assert.Equal(t, "u-sales", m.toLocal["79"].UUID)
	assert.Equal(t, "cost of goods sold", m.qboName["80"])
}

func TestAccountMatcherUsesEachQuickBooksAccountOnce(t *testing.T) {
	locals := []localAccount{{ID: 1, UUID: "a", Name: "Sales"}, {ID: 2, UUID: "b", Name: "Sales"}}
	m := newAccountMatcher(locals, []qboAccount{{ID: "1", Name: "Sales", Active: true}})
	assert.Len(t, m.toQBO, 1, "two StoneSuite accounts must not claim one QuickBooks account")
}

func TestUnmatchedReasonNamesTheAccountQuickBooksLacks(t *testing.T) {
	m := newAccountMatcher(
		[]localAccount{
			{ID: 1, UUID: "inc", Code: "4105", Name: "Maintenance Revenue"},
			{ID: 2, UUID: "exp", Code: "6502", Name: "Amortization Expense"},
			{ID: 3, UUID: "ok", Code: "4109", Name: "Sales of Product Income"},
			{ID: 4, UUID: "plain", Name: "Freight"},
		},
		[]qboAccount{{ID: "79", Name: "Sales of Product Income", AcctNum: "4109", Active: true}},
	)
	tests := []struct {
		name string
		item localItem
		want []string
	}{
		{"both missing", localItem{IncomeUUID: "inc", ExpenseUUID: "exp"}, []string{`income account "Maintenance Revenue" (4105)`, `expense account "Amortization Expense" (6502)`}},
		{"only the expense", localItem{IncomeUUID: "ok", ExpenseUUID: "exp"}, []string{`expense account "Amortization Expense" (6502)`}},
		{"an account with no code is named without one", localItem{IncomeUUID: "plain"}, []string{`income account "Freight"`}},
		{"an account not in the active chart", localItem{IncomeUUID: "gone"}, []string{"income account that is no longer active"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := m.unmatchedReason(tt.item)
			for _, w := range tt.want {
				assert.Contains(t, got, w)
			}
			assert.Contains(t, got, "no match in QuickBooks")
		})
	}
	assert.Equal(t, unmatchedAccount, m.unmatchedReason(localItem{IncomeUUID: "ok"}), "nothing lacking falls back to the general reason")
}

func TestLocalItemFields(t *testing.T) {
	m := newAccountMatcher(
		[]localAccount{{ID: 1, UUID: "inc", Name: "Sales"}, {ID: 2, UUID: "exp", Name: "COGS"}, {ID: 3, UUID: "lost", Name: "Lost"}},
		[]qboAccount{{ID: "79", Name: "Sales", Active: true}, {ID: "80", Name: "COGS", Active: true}},
	)
	l := localItem{Name: "Slab: A", SKU: "S-1", SellCents: 100, BuyCents: 50, Active: true, IncomeUUID: "inc", ExpenseUUID: "exp"}
	f, err := l.fields(m)
	assert.NoError(t, err)
	assert.Equal(t, ItemFields{Name: "Slab- A", SKU: "S-1", SellCents: 100, BuyCents: 50, Active: true, IncomeQBOID: "79", ExpenseQBOID: "80"}, f)

	l.ExpenseUUID = "lost"
	f, err = l.fields(m)
	assert.ErrorIs(t, err, errAccountUnmatched, "an account QuickBooks lacks is reported, not silently dropped")
	assert.Equal(t, "79", f.IncomeQBOID)
	assert.Empty(t, f.ExpenseQBOID)

	f, err = localItem{Name: "n"}.fields(m)
	assert.NoError(t, err, "an item with no accounts is fine")
	assert.Empty(t, f.IncomeQBOID)
}
