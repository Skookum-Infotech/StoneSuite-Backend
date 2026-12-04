package invoice

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBillingChanged(t *testing.T) {
	item, currency, other := "ABC-123", 1, 2
	before := &Invoice{
		InvoiceDate: "2026-03-01", CurrencyID: &currency,
		Subtotal: 200, GrandTotal: 200,
		Items: []Line{{LineNumber: 1, InventoryItemID: &item, Quantity: 2, UnitPrice: 100, LineTotal: 200}},
	}
	type edit struct {
		date     string
		currency *int
		header   HeaderMoney
		shipping float64
		line     resolvedLine
	}
	same := func() edit {
		return edit{
			date: "2026-03-01", currency: &currency, header: HeaderMoney{Subtotal: 200, GrandTotal: 200},
			line: resolvedLine{
				in:    InvoiceLineInput{LineNumber: 1, InventoryItemUUID: "abc-123", Quantity: 2, UnitPrice: 100},
				money: LineMoney{Total: 200},
			},
		}
	}
	tests := []struct {
		name   string
		change func(*edit)
		want   bool
	}{
		{"unchanged", func(*edit) {}, false},
		{"description only", func(e *edit) { e.line.in.Description = "new wording" }, false},
		{"date", func(e *edit) { e.date = "2026-04-01" }, true},
		{"currency", func(e *edit) { e.currency = &other }, true},
		{"currency cleared", func(e *edit) { e.currency = nil }, true},
		{"total", func(e *edit) { e.header.GrandTotal = 900 }, true},
		{"shipping", func(e *edit) { e.shipping = 5 }, true},
		{"item", func(e *edit) { e.line.in.InventoryItemUUID = "zzz" }, true},
		{"line removed from catalog", func(e *edit) { e.line.in.InventoryItemUUID = "" }, true},
		{"quantity and price swapped", func(e *edit) { e.line.in.Quantity, e.line.in.UnitPrice = 4, 50 }, true},
		{"line number", func(e *edit) { e.line.in.LineNumber = 2 }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := same()
			tt.change(&e)
			got := billingChanged(before, e.date, e.currency, e.header, e.shipping, 0, []resolvedLine{e.line})
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestKeepStoredTaxPercent(t *testing.T) {
	rate, otherRate := 7, 8
	stored := []Line{{LineNumber: 1, TaxRateID: &rate, TaxPercent: 5}}
	tests := []struct {
		name string
		rate *int
		want float64
	}{
		{"same rate keeps issued percent", &rate, 5},
		{"different rate takes its own percent", &otherRate, 10},
		{"rate removed takes the new percent", nil, 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := []resolvedLine{{in: InvoiceLineInput{LineNumber: 1, Quantity: 1, UnitPrice: 100, TaxRateID: tt.rate}, taxPercent: 10}}
			money := []LineMoney{{Tax: 10}}
			keepStoredTaxPercent(stored, lines, money)
			assert.Equal(t, tt.want, lines[0].taxPercent)
			assert.Equal(t, tt.want, money[0].Tax)
		})
	}
}
