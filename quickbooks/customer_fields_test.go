package quickbooks

import (
	"encoding/json"
	"strings"
	"testing"
)

func testGeo() *geo {
	return &geo{
		country:   map[string]string{"united states": "USA", "us": "USA", "usa": "USA"},
		countryID: map[string]int{"USA": 1},
		stateID:   map[string]int{"USA|CA": 5},
		stateAny:  map[string]int{"CA": 5},
	}
}

func TestSanitizeName(t *testing.T) {
	long := strings.Repeat("x", maxDisplayName+20)
	tests := []struct{ name, in, want string }{
		{"plain", "Acme Stone", "Acme Stone"},
		{"colon is the sub-customer separator", "Acme: West", "Acme- West"},
		{"surrounding blanks", "  Acme  ", "Acme"},
		{"too long is cut", long, strings.Repeat("x", maxDisplayName)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := SanitizeName(tc.in); got != tc.want {
				t.Errorf("SanitizeName(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestHashIgnoresInsignificantDifferences(t *testing.T) {
	base := CustomerFields{Name: "Acme", Email: "a@x.com", Active: true, Bill: Address{Line1: "1 Main", State: "CA", Country: "USA"}}
	same := base
	same.Name = "  Acme "
	same.Bill.State = "ca"
	if base.Hash() != same.Hash() {
		t.Error("whitespace and state case must not change the fingerprint")
	}
	changed := base
	changed.Email = "b@x.com"
	if base.Hash() == changed.Hash() {
		t.Error("a different email must change the fingerprint")
	}
}

func TestFieldsFromQBO(t *testing.T) {
	const raw = `{
		"Id": "58", "SyncToken": "3", "DisplayName": "Amy's Bird Sanctuary", "FullyQualifiedName": "Amy's Bird Sanctuary",
		"Active": true, "Taxable": false,
		"PrimaryEmailAddr": {"Address": "amy@birds.test"}, "PrimaryPhone": {"FreeFormNumber": "555-0100"},
		"WebAddr": {"URI": "birds.test"},
		"BillAddr": {"Line1": "4581 Finch St.", "City": "Bayshore", "CountrySubDivisionCode": "ca", "PostalCode": "94326", "Country": "United States"},
		"ParentRef": {"value": "12"},
		"MetaData": {"LastUpdatedTime": "2026-11-01T10:20:30-08:00"}
	}`
	var q qboCustomer
	if err := json.Unmarshal([]byte(raw), &q); err != nil {
		t.Fatal(err)
	}
	got := fieldsFromQBO(q, testGeo())
	want := CustomerFields{
		Name: "Amy's Bird Sanctuary", Email: "amy@birds.test", Phone: "555-0100", Website: "birds.test",
		Bill:      Address{Line1: "4581 Finch St.", City: "Bayshore", State: "CA", Zip: "94326", Country: "USA"},
		TaxExempt: true, Active: true, ParentQBOID: "12",
	}
	if got != want {
		t.Errorf("fieldsFromQBO = %+v, want %+v", got, want)
	}
	if q.MetaData.LastUpdatedTime.IsZero() {
		t.Error("LastUpdatedTime was not parsed")
	}
}

func TestCustomerBody(t *testing.T) {
	f := CustomerFields{Name: "Acme: West", Email: "a@x.com", Active: true, TaxExempt: true,
		Bill: Address{Line1: "1 Main", State: "CA", Country: "USA"}, ParentQBOID: "9"}

	create := customerBody(f, "", "")
	if create["DisplayName"] != "Acme- West" || create["Taxable"] != false || create["Active"] != true {
		t.Errorf("create body = %v", create)
	}
	if _, ok := create["Id"]; ok {
		t.Error("a create must not carry an Id")
	}
	for _, absent := range []string{"PrimaryPhone", "WebAddr", "ShipAddr"} {
		if _, ok := create[absent]; ok {
			t.Errorf("empty %s must be left out, not sent blank", absent)
		}
	}
	if ref, _ := create["ParentRef"].(map[string]string); ref["value"] != "9" {
		t.Errorf("ParentRef = %v", create["ParentRef"])
	}
	if create["Job"] != true {
		t.Errorf("a sub-customer must be flagged Job, or QBO answers 6150; body = %v", create)
	}
	top := f
	top.ParentQBOID = ""
	if _, ok := customerBody(top, "", "")["Job"]; ok {
		t.Error("a top-level customer must not be flagged Job")
	}

	update := customerBody(f, "58", "3")
	if update["Id"] != "58" || update["SyncToken"] != "3" || update["sparse"] != true {
		t.Errorf("update body = %v", update)
	}
}

func TestQboQuote(t *testing.T) {
	if got, want := qboQuote(`O'Brien \ Co`), `'O\'Brien \\ Co'`; got != want {
		t.Errorf("qboQuote = %s, want %s", got, want)
	}
}

func TestGeoLookups(t *testing.T) {
	g := testGeo()
	if got := g.countryCode(" United States "); got != "USA" {
		t.Errorf("countryCode = %q, want USA", got)
	}
	if got := g.countryCode("Atlantis"); got != "ATLANTIS" {
		t.Errorf("unknown country kept upper-cased, got %q", got)
	}
	if g.stateIDOf("USA", "ca") != 5 || g.stateIDOf("", "CA") != 5 {
		t.Error("state lookup by country and by code alone should find CA")
	}
	if g.stateIDOf("CAN", "CA") != nil {
		t.Error("a state that does not belong to the country must not match")
	}
	if g.countryIDOf("XXX") != nil {
		t.Error("unknown country has no id")
	}
}

func TestAddressFoldsSuiteIntoLine2(t *testing.T) {
	got := address([7]string{"1 Main", "Floor 2", "Suite 4", "Austin", "tx", "78701", "usa"})
	want := Address{Line1: "1 Main", Line2: "Floor 2 Suite 4", City: "Austin", State: "TX", Zip: "78701", Country: "USA"}
	if got != want {
		t.Errorf("address = %+v, want %+v", got, want)
	}
}

func TestSyncable(t *testing.T) {
	for status, want := range map[string]bool{"": false, statusDraft: false, statusActive: true, statusInactive: true, "CCHD": true} {
		if got := (localCustomer{StatusCode: status}).syncable(); got != want {
			t.Errorf("status %q syncable = %v, want %v", status, got, want)
		}
	}
}

func TestQboNameOfStripsDeletedSuffix(t *testing.T) {
	tests := []struct {
		name string
		in   qboCustomer
		want string
	}{
		{"inactive customer loses the marker", qboCustomer{DisplayName: "Acme (deleted)"}, "Acme"},
		{"marker in any case", qboCustomer{DisplayName: "Acme (DELETED)"}, "Acme"},
		{"active customer keeps its name", qboCustomer{DisplayName: "Acme (deleted)", Active: true}, "Acme (deleted)"},
		{"name without the marker", qboCustomer{DisplayName: "Acme"}, "Acme"},
		{"the marker alone is not stripped to nothing", qboCustomer{DisplayName: " (deleted)"}, " (deleted)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := qboNameOf(tc.in); got != tc.want {
				t.Errorf("qboNameOf(%q) = %q, want %q", tc.in.DisplayName, got, tc.want)
			}
			if got := fieldsFromQBO(tc.in, testGeo()).Name; got != strings.TrimSpace(tc.want) {
				t.Errorf("fieldsFromQBO name = %q, want %q", got, strings.TrimSpace(tc.want))
			}
		})
	}
}

func TestPhoneKey(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"e164 with a space", "+1 5125550777", "5125550777"},
		{"quickbooks formatting", "(512) 555-0777", "5125550777"},
		{"dashes", "512-555-0777", "5125550777"},
		{"country code and punctuation", "+1 (512) 555-0777", "5125550777"},
		{"non-north-american number keeps its code", "+91 8745968523", "918745968523"},
		{"empty", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := phoneKey(tc.in); got != tc.want {
				t.Errorf("phoneKey(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestHashIgnoresPhoneFormatting(t *testing.T) {
	a := CustomerFields{Name: "Acme", Phone: "+1 5125550777"}
	b := CustomerFields{Name: "Acme", Phone: "(512) 555-0777"}
	if a.Hash() != b.Hash() {
		t.Error("QuickBooks reformatting a phone number must not read as an edit")
	}
	b.Phone = "(512) 555-0999"
	if a.Hash() == b.Hash() {
		t.Error("a different number must change the fingerprint")
	}
}
