package main

import (
	"encoding/json"
	"strings"
)

// placeholderStrings are string values small models emit for "no value"; matched case-insensitively after trimming.
var placeholderStrings = []string{"none", "null", "n/a", "unknown", "any", "all"}

// isPlaceholderString reports whether s is empty or a "no value" word.
func isPlaceholderString(s string) bool {
	t := strings.ToLower(strings.TrimSpace(s))
	if t == "" {
		return true
	}
	for _, p := range placeholderStrings {
		if t == p {
			return true
		}
	}
	return false
}

// sanitizeValue cleans one slot value; it returns false when the value is a placeholder and must be dropped.
func sanitizeValue(key string, raw json.RawMessage) (json.RawMessage, bool) {
	t := strings.TrimSpace(string(raw))
	if t == "" || t == "null" {
		return nil, false
	}
	switch t[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return raw, true
		}
		s = strings.TrimSpace(s)
		if isPlaceholderString(s) {
			return nil, false
		}
		if key == slotNumber {
			s = strings.ToUpper(s)
		}
		b, err := json.Marshal(s)
		if err != nil {
			return raw, true
		}
		return b, true
	case 't', 'f':
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			return raw, true
		}
		return raw, v
	default:
		var f float64
		if err := json.Unmarshal(raw, &f); err != nil {
			return raw, true
		}
		return raw, f != 0
	}
}

// sanitizeOutput is the post-processing the real router applies to model output before use:
// it drops slots the chosen template does not allow, drops placeholder values (false, 0,
// empty or "none"/"n/a"-style strings), trims strings and upper-cases number. The input is not modified.
func sanitizeOutput(o Output) Output {
	out := Output{Template: o.Template, Confidence: o.Confidence, Slots: Slots{}}
	tmpl, known := templateByName(o.Template)
	for key, raw := range o.Slots {
		if !known || !templateAllows(tmpl, key) {
			continue
		}
		if v, ok := sanitizeValue(key, raw); ok {
			out.Slots[key] = v
		}
	}
	dropProductNames(out.Slots)
	if known {
		fixNameSide(tmpl, out.Slots)
	}
	return out
}

// vendorSideTypes are record types whose counterparty is a vendor; every other
// record type with a counterparty is customer-side.
var vendorSideTypes = map[string]bool{
	"vendor": true, "purchase_order": true, "vendor_bill": true, "vendor_payment": true,
	"vendor_credit": true, "item_receipt": true, "requisition": true, "expense": true,
}

// productWords are material and stock words; a name made only of these is a
// product, not a company ("quartz slabs"), while "Granite Depot" is kept.
var productWords = map[string]bool{
	"slab": true, "slabs": true, "quartz": true, "granite": true, "marble": true, "quartzite": true,
	"tile": true, "tiles": true, "stone": true, "stock": true, "item": true, "items": true,
	"material": true, "materials": true, "inventory": true,
}

// dropProductNames removes customer_name / vendor_name values made only of product words.
func dropProductNames(slots Slots) {
	for _, key := range []string{slotCustomerName, slotVendorName} {
		if name, ok := slotString(slots, key); ok && isProductPhrase(name) {
			delete(slots, key)
		}
	}
}

// isProductPhrase reports whether every word of s is a product word.
func isProductPhrase(s string) bool {
	words := strings.Fields(strings.ToLower(s))
	if len(words) == 0 {
		return false
	}
	for _, w := range words {
		if !productWords[w] {
			return false
		}
	}
	return true
}

// fixNameSide moves a company name into the slot that matches the record type's
// side (vendor bills take vendor_name, invoices take customer_name), when the
// model filled the other one and the template allows both.
func fixNameSide(tmpl templateDef, slots Slots) {
	recordType, ok := slotString(slots, slotRecordType)
	if !ok || !templateAllows(tmpl, slotCustomerName) || !templateAllows(tmpl, slotVendorName) {
		return
	}
	from, to := slotVendorName, slotCustomerName
	if vendorSideTypes[recordType] {
		from, to = slotCustomerName, slotVendorName
	}
	if v, has := slots[from]; has {
		if _, taken := slots[to]; !taken {
			slots[to] = v
			delete(slots, from)
		}
	}
}

// slotString returns a string slot's value, if present and a string.
func slotString(slots Slots, key string) (string, bool) {
	raw, ok := slots[key]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}
