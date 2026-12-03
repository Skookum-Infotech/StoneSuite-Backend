package hubspot

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLifecycleUpdate(t *testing.T) {
	tests := []struct {
		name            string
		current, target string
		want            bool
	}{
		{"nothing set yet", "", "lead", true},
		{"forward", "lead", "opportunity", true},
		{"same stage", "opportunity", "opportunity", false},
		{"never backward", "customer", "lead", false},
		{"custom stage left alone", "1234567", "customer", false},
		{"other left alone", "other", "customer", false},
		{"subscriber to lead", "subscriber", "lead", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, lifecycleUpdate(tt.current, tt.target))
		})
	}
}

func TestStageMapping(t *testing.T) {
	tests := []struct {
		code, label, lifecycle string
	}{
		{typeLead, "Lead", "lead"},
		{typeProspect, "Prospect", "opportunity"},
		{typeCustomer, "Customer", "customer"},
		{"VEND", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			r := localRecord{TypeCode: tt.code}
			assert.Equal(t, tt.label, r.stageLabel())
			assert.Equal(t, tt.lifecycle, r.lifecycle())
		})
	}
}

func TestHasCompany(t *testing.T) {
	tests := []struct {
		name string
		rec  localRecord
		want bool
	}{
		{"company and person", localRecord{Name: "Acme Stone", FirstName: "Jane", LastName: "Doe"}, true},
		{"individual: name is the person", localRecord{Name: "jane doe", FirstName: "Jane", LastName: "Doe"}, false},
		{"no person", localRecord{Name: "Acme Stone"}, false},
		{"no name", localRecord{FirstName: "Jane"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.rec.hasCompany())
		})
	}
}

func TestSplitName(t *testing.T) {
	tests := []struct{ in, first, last string }{
		{"", "", ""},
		{"Cher", "Cher", ""},
		{"Jane Doe", "Jane", "Doe"},
		{"  Mary Ann  Smith ", "Mary Ann", "Smith"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			f, l := splitName(tt.in)
			assert.Equal(t, tt.first, f)
			assert.Equal(t, tt.last, l)
		})
	}
}

func TestDomainOf(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", ""},
		{"https://www.Acme.com/about", "acme.com"},
		{"acme.co.uk", "acme.co.uk"},
		{"http://shop.acme.com", "shop.acme.com"},
		{"localhost", ""},
		{"not a site", ""},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			assert.Equal(t, tt.want, domainOf(tt.in))
		})
	}
}

func TestContactProps(t *testing.T) {
	r := localRecord{
		UUID: "u1", TypeCode: typeProspect, StatusName: "Qualified", Number: "P-0007",
		Name: "Acme Stone", FirstName: "Jane", LastName: "Doe", Email: "Jane@Acme.com",
		Phone: "555 0100", Line1: "1 Main St", Line2: "Suite 4", City: "Austin", State: "TX", Zip: "73301", Country: "United States",
	}
	got := r.contactProps(true)
	assert.Equal(t, map[string]string{
		"firstname": "Jane", "lastname": "Doe", "email": "jane@acme.com", "phone": "555 0100",
		"address": "1 Main St Suite 4", "city": "Austin", "state": "TX", "zip": "73301", "country": "United States",
		"company": "Acme Stone", propID: "u1", propNumber: "P-0007", propStage: "Prospect", propStatus: "Qualified",
	}, got)

	plain := r.contactProps(false)
	assert.NotContains(t, plain, propID, "StoneSuite fields only when they exist in HubSpot")
	assert.NotContains(t, plain, propLifecycle, "lifecycle is decided against HubSpot's current value")
}

func TestContactPropsIndividual(t *testing.T) {
	r := localRecord{TypeCode: typeLead, Name: "Mary Ann Smith"}
	got := r.contactProps(false)
	assert.Equal(t, map[string]string{"firstname": "Mary Ann", "lastname": "Smith"}, got)
	assert.Nil(t, r.companyProps(false))
}

func TestContactPropsSkipsEmpty(t *testing.T) {
	// An empty StoneSuite field must never wipe a value someone typed in HubSpot.
	r := localRecord{TypeCode: typeLead, Email: "a@b.co", Phone: "  "}
	got := r.contactProps(false)
	assert.Equal(t, map[string]string{"email": "a@b.co"}, got)
}

func TestCompanyProps(t *testing.T) {
	r := localRecord{TypeCode: typeCustomer, Name: "Acme Stone", FirstName: "Jane", Website: "https://www.acme.com", City: "Austin"}
	got := r.companyProps(false)
	assert.Equal(t, map[string]string{
		"name": "Acme Stone", "domain": "acme.com", "website": "https://www.acme.com", "city": "Austin",
	}, got)
}

func TestIdentifiable(t *testing.T) {
	assert.False(t, localRecord{}.identifiable())
	assert.True(t, localRecord{Email: "a@b.co"}.identifiable())
	assert.True(t, localRecord{Name: "Acme"}.identifiable())
	assert.True(t, localRecord{LastName: "Doe"}.identifiable())
}

func TestLabel(t *testing.T) {
	assert.Equal(t, "Lead L-0001 Jane Doe", localRecord{TypeCode: typeLead, Number: "L-0001", FirstName: "Jane", LastName: "Doe"}.label())
	assert.Equal(t, "Customer Acme", localRecord{TypeCode: typeCustomer, Name: "Acme"}.label())
}

func TestContentHash(t *testing.T) {
	a := localRecord{UUID: "u", TypeCode: typeLead, Email: "a@b.co", Name: "Acme", FirstName: "Jane"}
	b := a
	assert.Equal(t, a.contentHash(true), b.contentHash(true), "same content, same hash")
	b.TypeCode = typeProspect
	assert.NotEqual(t, a.contentHash(true), b.contentHash(true), "a conversion is a change")
	assert.NotEqual(t, a.contentHash(true), a.contentHash(false), "gaining the StoneSuite fields is a change")
}

func TestExistingID(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"conflict names it", &APIError{Status: http.StatusConflict, Body: `{"message":"Contact already exists. Existing ID: 98765"}`}, "98765"},
		{"conflict without id", &APIError{Status: http.StatusConflict, Body: "dup"}, ""},
		{"other status", &APIError{Status: http.StatusBadRequest, Body: "Existing ID: 1"}, ""},
		{"not an api error", errors.New("boom"), ""},
		{"nil", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, existingID(tt.err))
		})
	}
}

func TestMissingScopes(t *testing.T) {
	assert.Nil(t, missingScopes(nil), "unknown grant is not reported as missing")
	assert.Nil(t, missingScopes(hubScopes))
	old := []string{"oauth", "crm.objects.contacts.read", "crm.objects.contacts.write", "crm.objects.companies.read",
		"crm.objects.companies.write", "crm.schemas.contacts.read", "crm.schemas.companies.read"}
	assert.Equal(t, []string{"crm.schemas.contacts.write", "crm.schemas.companies.write"}, missingScopes(old))
}
