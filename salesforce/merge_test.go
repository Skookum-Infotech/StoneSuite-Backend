package salesforce

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIncoming(t *testing.T) {
	edited := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	before, after := edited.Add(-time.Minute), edited.Add(time.Minute)
	rec := localRecord{TypeCode: typeLead, Name: "Acme", FirstName: "Jane", LastName: "Doe", Phone: "555-0100"}
	tests := []struct {
		name            string
		snapL, snapR, v string // the phone at the last sync on each side, and in Salesforce now
		at              time.Time
		want            string
	}{
		{"only Salesforce changed it", "555-0100", "555-0100", "555-0199", before, "555-0199"},
		{"only StoneSuite changed it", "555-0001", "555-0001", "555-0001", after, ""},
		{"both changed it, Salesforce later", "555-0001", "555-0001", "555-0199", after, "555-0199"},
		{"both changed it, StoneSuite later", "555-0001", "555-0001", "555-0199", before, ""},
		{"a blank is never taken", "555-0100", "555-0100", "", after, ""},
		{"only the formatting differs", "555-0100", "555-0100", "(555) 0100", after, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := mergeInput{Rec: rec, EditedAt: edited,
				Remote: sfRecord{Type: ObjectLead, ModifiedAt: tt.at, Fields: map[string]string{fPhone: tt.v}},
				Snap:   snapshot{Local: map[string]string{fPhone: tt.snapL}, Remote: map[string]string{fPhone: tt.snapR}}}
			got, _ := in.incoming()
			assert.Equal(t, tt.want, got[fPhone])
		})
	}
}

func TestSharedAccountGivesOnlyCompanyDetails(t *testing.T) {
	in := mergeInput{Rec: localRecord{TypeCode: typeCustomer, Name: "Acme", FirstName: "Jane", LastName: "Doe"}, SharedAccount: true,
		Remote: sfRecord{Type: ObjectAccount, ModifiedAt: time.Now(), Fields: map[string]string{"Name": "Acme Ltd", fPhone: "555-0199"}}}
	got, _ := in.incoming()
	assert.Equal(t, map[string]string{fCompany: "Acme Ltd"}, got)
}

func TestPlanTextNames(t *testing.T) {
	tests := []struct {
		name string
		rec  localRecord
		in   map[string]string
		want string // the new customer_name
	}{
		{"an individual's record follows the person", localRecord{Name: "Jane Doe", FirstName: "Jane", LastName: "Doe"}, map[string]string{fLastName: "Smith"}, "Jane Smith"},
		{"a company keeps its name", localRecord{Name: "Acme", FirstName: "Jane", LastName: "Doe"}, map[string]string{fLastName: "Smith"}, ""},
		{"a record with no person keeps its name", localRecord{Name: "Acme Corp"}, map[string]string{fFirstName: "Bob", fLastName: "Lee"}, ""},
		{"a new company name wins over the person's", localRecord{Name: "Jane Doe", FirstName: "Jane", LastName: "Doe"}, map[string]string{fLastName: "Smith", fCompany: "Acme"}, "Acme"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { assert.Equal(t, tt.want, planText(tt.rec, tt.in).NewName) })
	}
}

func TestChangedProps(t *testing.T) {
	s := snapshot{Local: map[string]string{"City": "Reno", "Phone": "1"}}
	assert.Equal(t, map[string]any{"Phone": "2"}, s.changedProps(map[string]any{"City": "Reno", "Phone": "2"}))
	assert.Len(t, snapshot{}.changedProps(map[string]any{"City": "Reno"}), 1, "a new link sends everything")
}

func TestParseRecordReadsSalesforceTimes(t *testing.T) {
	at := "2026-12-03T10:20:30.000+0000"
	r, err := parseRecord(ObjectLead, map[string]any{"Id": "00Q1", "Phone": nil, "City": " Reno ", "IsConverted": true,
		"CreatedDate": at, "LastModifiedDate": at, "SystemModstamp": at})
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 12, 3, 10, 20, 30, 0, time.UTC), r.StampedAt.UTC())
	assert.Equal(t, "Reno", r.Fields["City"])
	assert.True(t, r.Converted)
	_, err = parseRecord(ObjectLead, map[string]any{"Id": "00Q1"})
	assert.Error(t, err)
}
