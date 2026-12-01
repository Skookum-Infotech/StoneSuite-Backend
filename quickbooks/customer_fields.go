package quickbooks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

// EntityCustomer is the qbo_entity_map / sync log entity type for customers.
const EntityCustomer = "customer"

// maxDisplayName is QBO's DisplayName limit.
const maxDisplayName = 500

// Address is a postal address in the form both systems are compared in. State
// is the state code ("CA") and Country the ISO 3-letter code ("USA"); Line2
// folds StoneSuite's separate line 2 and suite number together.
type Address struct {
	Line1   string `json:"line1"`
	Line2   string `json:"line2"`
	City    string `json:"city"`
	State   string `json:"state"`
	Zip     string `json:"zip"`
	Country string `json:"country"`
}

func (a Address) isZero() bool { return a == Address{} }

func (a Address) trimmed() Address {
	return Address{
		Line1: strings.TrimSpace(a.Line1), Line2: strings.TrimSpace(a.Line2),
		City: strings.TrimSpace(a.City), State: strings.ToUpper(strings.TrimSpace(a.State)),
		Zip: strings.TrimSpace(a.Zip), Country: strings.ToUpper(strings.TrimSpace(a.Country)),
	}
}

// CustomerFields is the slice of a customer that is kept in step. Both sides
// are reduced to this shape, so "did it change" is one hash comparison.
// ParentQBOID is the QuickBooks id of the parent customer ("" for none).
type CustomerFields struct {
	Name        string  `json:"name"`
	Email       string  `json:"email"`
	Phone       string  `json:"phone"`
	Website     string  `json:"website"`
	Bill        Address `json:"bill"`
	Ship        Address `json:"ship"`
	TaxExempt   bool    `json:"taxExempt"`
	Active      bool    `json:"active"`
	ParentQBOID string  `json:"parent"`
}

// SanitizeName makes a StoneSuite customer name valid as a QBO DisplayName:
// QBO forbids ":" (it separates parent from child) and surrounding blanks.
func SanitizeName(name string) string {
	name = strings.TrimSpace(strings.ReplaceAll(name, ":", "-"))
	if r := []rune(name); len(r) > maxDisplayName {
		name = string(r[:maxDisplayName])
	}
	return name
}

func (f CustomerFields) normalized() CustomerFields {
	f.Name = SanitizeName(f.Name)
	f.Email = strings.TrimSpace(f.Email)
	f.Phone = strings.TrimSpace(f.Phone)
	f.Website = strings.TrimSpace(f.Website)
	f.Bill, f.Ship = f.Bill.trimmed(), f.Ship.trimmed()
	return f
}

// nanpCountryCode is the leading "1" of a North American number written with its
// country code, which QuickBooks drops when it reformats a phone number.
const nanpCountryCode = "1"

// nanpLength is the digit count of a North American number with its country code.
const nanpLength = 11

// phoneKey reduces a phone number to its digits (without a leading North
// American country code), so "+1 5125550777" and "(512) 555-0777" compare equal.
// QuickBooks reformats numbers on save, and that must not read as an edit.
func phoneKey(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	d := b.String()
	if len(d) == nanpLength && strings.HasPrefix(d, nanpCountryCode) {
		d = d[len(nanpCountryCode):]
	}
	return d
}

// Hash is a stable fingerprint of the synced fields.
func (f CustomerFields) Hash() string {
	n := f.normalized()
	n.Phone = phoneKey(n.Phone)
	b, _ := json.Marshal(n) // plain struct of strings/bools: cannot fail
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// qboAddr is a QBO PhysicalAddress.
type qboAddr struct {
	Line1                  string `json:"Line1"`
	Line2                  string `json:"Line2"`
	City                   string `json:"City"`
	CountrySubDivisionCode string `json:"CountrySubDivisionCode"`
	PostalCode             string `json:"PostalCode"`
	Country                string `json:"Country"`
}

// qboCustomer is the part of a QBO Customer object this sync reads.
type qboCustomer struct {
	ID                 string `json:"Id"`
	SyncToken          string `json:"SyncToken"`
	DisplayName        string `json:"DisplayName"`
	FullyQualifiedName string `json:"FullyQualifiedName"`
	Active             bool   `json:"Active"`
	Taxable            *bool  `json:"Taxable"`
	PrimaryEmailAddr   *struct {
		Address string `json:"Address"`
	} `json:"PrimaryEmailAddr"`
	PrimaryPhone *struct {
		FreeFormNumber string `json:"FreeFormNumber"`
	} `json:"PrimaryPhone"`
	WebAddr *struct {
		URI string `json:"URI"`
	} `json:"WebAddr"`
	BillAddr  *qboAddr `json:"BillAddr"`
	ShipAddr  *qboAddr `json:"ShipAddr"`
	ParentRef *struct {
		Value string `json:"value"`
	} `json:"ParentRef"`
	MetaData struct {
		LastUpdatedTime time.Time `json:"LastUpdatedTime"`
	} `json:"MetaData"`
}

// deletedSuffix is what QBO adds to the DisplayName of an inactive ("deleted")
// customer; it is QuickBooks' marker, not part of the name.
const deletedSuffix = " (deleted)"

// qboNameOf is the customer's real name: an inactive customer's DisplayName
// has deletedSuffix appended by QuickBooks, which must not reach StoneSuite.
func qboNameOf(q qboCustomer) string {
	name := q.DisplayName
	if !q.Active && len(name) > len(deletedSuffix) && strings.EqualFold(name[len(name)-len(deletedSuffix):], deletedSuffix) {
		return name[:len(name)-len(deletedSuffix)]
	}
	return name
}

// depth is how deeply nested a sub-customer is ("A:B:C" is 2); parents sort first.
func (q qboCustomer) depth() int { return strings.Count(q.FullyQualifiedName, ":") }

func (a *qboAddr) toAddress(g *geo) Address {
	if a == nil {
		return Address{}
	}
	return Address{
		Line1: a.Line1, Line2: a.Line2, City: a.City, State: a.CountrySubDivisionCode,
		Zip: a.PostalCode, Country: g.countryCode(a.Country),
	}.trimmed()
}

// fieldsFromQBO reduces a QBO customer to the compared fields.
func fieldsFromQBO(q qboCustomer, g *geo) CustomerFields {
	f := CustomerFields{
		Name:      qboNameOf(q),
		Active:    q.Active,
		TaxExempt: q.Taxable != nil && !*q.Taxable,
		Bill:      q.BillAddr.toAddress(g),
		Ship:      q.ShipAddr.toAddress(g),
	}
	if q.PrimaryEmailAddr != nil {
		f.Email = q.PrimaryEmailAddr.Address
	}
	if q.PrimaryPhone != nil {
		f.Phone = q.PrimaryPhone.FreeFormNumber
	}
	if q.WebAddr != nil {
		f.Website = q.WebAddr.URI
	}
	if q.ParentRef != nil {
		f.ParentQBOID = q.ParentRef.Value
	}
	return f.normalized()
}

func addrBody(a Address) map[string]string {
	m := map[string]string{}
	for k, v := range map[string]string{
		"Line1": a.Line1, "Line2": a.Line2, "City": a.City,
		"CountrySubDivisionCode": a.State, "PostalCode": a.Zip, "Country": a.Country,
	} {
		if v != "" {
			m[k] = v
		}
	}
	return m
}

// customerBody builds the QBO request body. Empty values are left out rather
// than sent blank (QBO rejects some blanks), so clearing a field in StoneSuite
// does not clear it in QuickBooks. A non-empty id makes it a sparse update, so
// QBO fields this sync does not know about are left alone.
func customerBody(f CustomerFields, id, syncToken string) map[string]any {
	f = f.normalized()
	body := map[string]any{
		"DisplayName": f.Name, "CompanyName": f.Name,
		"Active": f.Active, "Taxable": !f.TaxExempt,
	}
	if f.Email != "" {
		body["PrimaryEmailAddr"] = map[string]string{"Address": f.Email}
	}
	if f.Phone != "" {
		body["PrimaryPhone"] = map[string]string{"FreeFormNumber": f.Phone}
	}
	if f.Website != "" {
		body["WebAddr"] = map[string]string{"URI": f.Website}
	}
	if !f.Bill.isZero() {
		body["BillAddr"] = addrBody(f.Bill)
	}
	if !f.Ship.isZero() {
		body["ShipAddr"] = addrBody(f.Ship)
	}
	if f.ParentQBOID != "" {
		// QBO rejects a ParentRef on a customer that is not flagged as a
		// sub-customer ("Job"): error 6150, "ParentRef Required Error".
		body["ParentRef"] = map[string]string{"value": f.ParentQBOID}
		body["Job"] = true
	}
	if id != "" {
		body["Id"], body["SyncToken"], body["sparse"] = id, syncToken, true
	}
	return body
}

// qboQuote escapes a value for a QBO query string literal.
func qboQuote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}
