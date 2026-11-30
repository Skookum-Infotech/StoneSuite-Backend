package quickbooks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"
	"time"
)

// EntityItem is the qbo_entity_map / sync log entity type for inventory items.
const EntityItem = "item"

// QuickBooks item limits, and the type a StoneSuite item is created as. A
// NonInventory item carries no quantity, so StoneSuite stays the system of
// record for stock (slabs are tracked one by one here, which QuickBooks cannot hold).
const (
	maxQBOItemName     = 100
	maxQBOItemSKU      = 100
	maxQBOItemDesc     = 4000
	itemTypeCreated    = "NonInventory"
	itemTypeService    = "Service"
	itemTypeInventory  = "Inventory"
	centsPerUnit       = 100
	qboItemSKUFallback = "QBO-"
)

// ItemFields is the slice of an item that is kept in step. Prices are whole
// cents so two decimal renderings of one price compare equal; the two account
// fields are QuickBooks account ids ("" = none, or no matching QuickBooks account).
type ItemFields struct {
	Name         string `json:"name"`
	SKU          string `json:"sku"`
	Description  string `json:"description"`
	SellCents    int64  `json:"sell"`
	BuyCents     int64  `json:"buy"`
	Active       bool   `json:"active"`
	IncomeQBOID  string `json:"income"`
	ExpenseQBOID string `json:"expense"`
}

// SanitizeItemName makes a StoneSuite item name valid as a QBO item Name: QBO
// forbids ":" (it separates a sub-item from its parent) and caps it at 100.
func SanitizeItemName(name string) string {
	name = strings.TrimSpace(strings.ReplaceAll(name, ":", "-"))
	if r := []rune(name); len(r) > maxQBOItemName {
		name = strings.TrimSpace(string(r[:maxQBOItemName]))
	}
	return name
}

func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func (f ItemFields) normalized() ItemFields {
	f.Name = SanitizeItemName(f.Name)
	f.SKU = clipRunes(strings.TrimSpace(f.SKU), maxQBOItemSKU)
	f.Description = clipRunes(strings.TrimSpace(f.Description), maxQBOItemDesc)
	return f
}

// Hash is a stable fingerprint of the synced fields.
func (f ItemFields) Hash() string {
	b, _ := json.Marshal(f.normalized()) // plain struct of strings/numbers/bools: cannot fail
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// withBlanksFrom fills the values QuickBooks does not hold (a SKU or description it
// dropped, an account it cannot map) from the other side, so a value QuickBooks
// simply lacks never reads as someone clearing it.
func (f ItemFields) withBlanksFrom(o ItemFields) ItemFields {
	if f.SKU == "" {
		f.SKU = o.SKU
	}
	if f.Description == "" {
		f.Description = o.Description
	}
	if f.IncomeQBOID == "" {
		f.IncomeQBOID = o.IncomeQBOID
	}
	if f.ExpenseQBOID == "" {
		f.ExpenseQBOID = o.ExpenseQBOID
	}
	return f
}

func toCents(v float64) int64 { return int64(math.Round(v * centsPerUnit)) }

func fromCents(c int64) float64 { return float64(c) / centsPerUnit }

// qboRef is a QBO reference ({"value": id}).
type qboRef struct {
	Value string `json:"value"`
}

// qboItem is the part of a QBO Item object this sync reads.
type qboItem struct {
	ID                string   `json:"Id"`
	SyncToken         string   `json:"SyncToken"`
	Name              string   `json:"Name"`
	Type              string   `json:"Type"`
	Sku               string   `json:"Sku"`
	Description       string   `json:"Description"`
	Active            bool     `json:"Active"`
	UnitPrice         *float64 `json:"UnitPrice"`
	PurchaseCost      *float64 `json:"PurchaseCost"`
	IncomeAccountRef  *qboRef  `json:"IncomeAccountRef"`
	ExpenseAccountRef *qboRef  `json:"ExpenseAccountRef"`
	MetaData          struct {
		LastUpdatedTime time.Time `json:"LastUpdatedTime"`
	} `json:"MetaData"`
}

// syncable reports whether the item is one of the kinds this sync handles (not a
// category or a bundle, and not the placeholder credit memos are booked against).
func (q qboItem) syncable() bool {
	if strings.EqualFold(strings.TrimSpace(q.Name), creditItemName) {
		return false
	}
	switch q.Type {
	case itemTypeCreated, itemTypeService, itemTypeInventory:
		return true
	}
	return false
}

// trimDeletedSuffix drops the " (deleted)" marker QuickBooks appends to the name of
// an inactive record; it is QuickBooks' marker, not part of the name.
func trimDeletedSuffix(name string, active bool) string {
	if !active && len(name) > len(deletedSuffix) && strings.EqualFold(name[len(name)-len(deletedSuffix):], deletedSuffix) {
		return name[:len(name)-len(deletedSuffix)]
	}
	return name
}

// fieldsFromQBOItem reduces a QBO item to the compared fields.
func fieldsFromQBOItem(q qboItem) ItemFields {
	f := ItemFields{
		Name:        trimDeletedSuffix(q.Name, q.Active),
		SKU:         q.Sku,
		Description: q.Description,
		Active:      q.Active,
	}
	if q.UnitPrice != nil {
		f.SellCents = toCents(*q.UnitPrice)
	}
	if q.PurchaseCost != nil {
		f.BuyCents = toCents(*q.PurchaseCost)
	}
	if q.IncomeAccountRef != nil {
		f.IncomeQBOID = q.IncomeAccountRef.Value
	}
	if q.ExpenseAccountRef != nil {
		f.ExpenseQBOID = q.ExpenseAccountRef.Value
	}
	return f.normalized()
}

// itemBody builds the QBO request body. Empty values are left out rather than sent
// blank. A non-empty id makes it a sparse update of an item of type qboType; a
// create is always a NonInventory item.
func itemBody(f ItemFields, id, syncToken, qboType string) map[string]any {
	f = f.normalized()
	body := map[string]any{
		"Name": f.Name, "Active": f.Active,
		"UnitPrice": fromCents(f.SellCents), "PurchaseCost": fromCents(f.BuyCents),
	}
	if f.SKU != "" {
		body["Sku"] = f.SKU
	}
	if f.Description != "" {
		body["Description"] = f.Description
	}
	if f.IncomeQBOID != "" {
		body["IncomeAccountRef"] = qboRef{Value: f.IncomeQBOID}
	}
	if f.ExpenseQBOID != "" {
		body["ExpenseAccountRef"] = qboRef{Value: f.ExpenseQBOID}
	}
	if id == "" {
		body["Type"] = itemTypeCreated
		return body
	}
	body["Id"], body["SyncToken"], body["sparse"] = id, syncToken, true
	if qboType != "" {
		body["Type"] = qboType
	}
	return body
}
