package salesforce

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestHasCompany(t *testing.T) {
	tests := []struct {
		name string
		r    localRecord
		want bool
	}{
		{"company distinct from person", localRecord{Name: "Acme Corp", FirstName: "Jane", LastName: "Doe"}, true},
		{"no company, just a person", localRecord{Name: "Jane Doe", FirstName: "Jane", LastName: "Doe"}, false},
		{"no person at all", localRecord{Name: "Acme Corp"}, false},
		{"nothing set", localRecord{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.r.hasCompany())
		})
	}
}

func TestCompanyName(t *testing.T) {
	assert.Equal(t, "Acme Corp", localRecord{Name: "Acme Corp", FirstName: "Jane", LastName: "Doe"}.companyName())
	assert.Equal(t, "Jane Doe", localRecord{Name: "Jane Doe", FirstName: "Jane", LastName: "Doe"}.companyName())
	assert.Equal(t, "Jane Doe", localRecord{FirstName: "Jane", LastName: "Doe"}.companyName())
}

func TestNamesFallsBackToUnknownLastName(t *testing.T) {
	first, last := localRecord{}.names()
	assert.Empty(t, first)
	assert.Equal(t, "Unknown", last, "Salesforce requires LastName on Lead/Contact")
}

func TestNamesSplitsASingleCompanyWord(t *testing.T) {
	// splitName has no notion of "company" vs "person" — a one-word Name with no
	// FirstName/LastName becomes the last name, same as a one-word person's name.
	first, last := localRecord{Name: "Acme"}.names()
	assert.Empty(t, first)
	assert.Equal(t, "Acme", last)
}

func TestNamesPrefersExplicitFields(t *testing.T) {
	first, last := localRecord{FirstName: "Jane", LastName: "Doe", Name: "Acme Corp"}.names()
	assert.Equal(t, "Jane", first)
	assert.Equal(t, "Doe", last)
}

func TestAccountType(t *testing.T) {
	assert.Equal(t, "", localRecord{TypeCode: typeLead}.accountType())
	assert.Equal(t, accountTypeProspect, localRecord{TypeCode: typeProspect}.accountType())
	assert.Equal(t, accountTypeCustomer, localRecord{TypeCode: typeCustomer}.accountType())
}

func TestLeadPropsRequiredFields(t *testing.T) {
	r := localRecord{TypeCode: typeLead, Name: "Acme Corp", FirstName: "Jane", LastName: "Doe", Email: "Jane@Acme.com"}
	p := r.leadProps(false)
	assert.Equal(t, "Jane", p["FirstName"])
	assert.Equal(t, "Doe", p["LastName"])
	assert.Equal(t, "Acme Corp", p["Company"])
	assert.Equal(t, "jane@acme.com", p["Email"], "email is lowercased")
	_, hasCustom := p[fieldID]
	assert.False(t, hasCustom, "custom fields are not sent yet (no Metadata API wiring)")
}

func TestAccountPropsCarriesType(t *testing.T) {
	p := localRecord{TypeCode: typeCustomer, Name: "Acme Corp"}.accountProps(false)
	assert.Equal(t, accountTypeCustomer, p["Type"])
	assert.Equal(t, "Acme Corp", p["Name"])
}

func TestPutSkipsBlank(t *testing.T) {
	p := map[string]any{}
	put(p, "FirstName", "  ")
	put(p, "LastName", "Doe")
	_, hasFirst := p["FirstName"]
	assert.False(t, hasFirst)
	assert.Equal(t, "Doe", p["LastName"])
}

func TestContentHashStable(t *testing.T) {
	r := localRecord{TypeCode: typeLead, Name: "Acme Corp", Email: "jane@acme.com"}
	h1 := r.contentHash(false)
	h2 := r.contentHash(false)
	assert.Equal(t, h1, h2)

	r.Phone = "555-1234"
	assert.NotEqual(t, h1, r.contentHash(false), "a changed field must change the hash")
}

func TestSplitName(t *testing.T) {
	first, last := splitName("")
	assert.Empty(t, first)
	assert.Empty(t, last)

	first, last = splitName("Acme")
	assert.Empty(t, first)
	assert.Equal(t, "Acme", last)

	first, last = splitName("Jane Q Doe")
	assert.Equal(t, "Jane Q", first)
	assert.Equal(t, "Doe", last)
}
