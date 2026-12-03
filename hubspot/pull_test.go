package hubspot

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	syncedAt = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	before   = syncedAt.Add(-time.Minute)
	after    = syncedAt.Add(time.Minute)
)

func acme() localRecord {
	return localRecord{UUID: "u1", TypeCode: typeLead, Name: "Acme", FirstName: "Jane", LastName: "Doe",
		Email: "jane@acme.com", Phone: "555-0100", Website: "https://acme.com", Line1: "1 Main St", Line2: "Suite 2"}
}

func TestIncoming(t *testing.T) {
	tests := []struct {
		name   string
		edit   func(*pullInput)
		remote map[string]remoteField
		want   map[string]string
	}{
		{"a HubSpot edit after the last sync", nil,
			map[string]remoteField{propPhone: {"555-0199", after}}, map[string]string{propPhone: "555-0199"}},
		{"our own push is not news", nil, map[string]remoteField{propPhone: {"555-0199", before}}, map[string]string{}},
		{"the same value written differently", nil, map[string]remoteField{
			propPhone: {"(555) 0100", after}, propEmail: {"JANE@acme.com", after},
			propWebsite: {"http://acme.com/", after}, propAddress: {"1 Main St  Suite 2", after},
		}, map[string]string{}},
		{"a blank never wipes StoneSuite", nil, map[string]remoteField{propPhone: {"", after}}, map[string]string{}},
		{"StoneSuite edited later wins", func(in *pullInput) { in.Dirty, in.EditedAt = true, after.Add(time.Minute) },
			map[string]remoteField{propPhone: {"555-0199", after}}, map[string]string{}},
		{"HubSpot edited later wins", func(in *pullInput) { in.Dirty, in.EditedAt = true, syncedAt.Add(time.Second) },
			map[string]remoteField{propPhone: {"555-0199", after}}, map[string]string{propPhone: "555-0199"}},
		{"company rename", nil, map[string]remoteField{propCompany: {"Acme Ltd", after}}, map[string]string{propCompany: "Acme Ltd"}},
		{"company of a shared contact is left alone", func(in *pullInput) { in.Shared = true },
			map[string]remoteField{propCompany: {"Acme Ltd", after}, propCity: {"Austin", after}}, map[string]string{propCity: "Austin"}},
		{"an individual does not become a company", func(in *pullInput) { in.Rec.Name = "Jane Doe" },
			map[string]remoteField{propCompany: {"Acme Ltd", after}}, map[string]string{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := pullInput{Rec: acme(), Remote: tc.remote, Since: syncedAt}
			if tc.edit != nil {
				tc.edit(&in)
			}
			assert.Equal(t, tc.want, in.incoming())
		})
	}
}

func TestPlanText(t *testing.T) {
	individual, nameOnly := acme(), acme()
	individual.Name = "Jane Doe"
	nameOnly.Name, nameOnly.FirstName, nameOnly.LastName = "Jane Doe", "", ""

	tests := []struct {
		name string
		rec  localRecord
		in   map[string]string
		want textPlan
	}{
		{"contact person of a company", acme(), map[string]string{propLastName: "Roe"}, textPlan{
			Cols: []columnChange{{"customer_authorized_person_fname", "Jane"}, {"customer_authorized_person_lname", "Roe"}},
			Took: []string{propLastName}}},
		{"an individual's record is renamed too", individual, map[string]string{propLastName: "Roe"}, textPlan{
			Cols: []columnChange{{"customer_authorized_person_fname", "Jane"}, {"customer_authorized_person_lname", "Roe"}},
			Took: []string{propLastName}, NewName: "Jane Roe"}},
		{"a record with only a name", nameOnly, map[string]string{propFirstName: "Janet"}, textPlan{
			Took: []string{propFirstName}, NewName: "Janet Doe"}},
		{"company rename", acme(), map[string]string{propCompany: "Acme Ltd"}, textPlan{
			Took: []string{propCompany}, NewName: "Acme Ltd"}},
		{"address with a second line", acme(), map[string]string{propAddress: "9 Oak Ave\r\nUnit 4"}, textPlan{
			Cols: []columnChange{{"customer_addr_line1", "9 Oak Ave"}, {"customer_addr_line2", "Unit 4"}, {"customer_addr_suitenum", ""}},
			Took: []string{propAddress}}},
		{"too long is refused, not cut", acme(), map[string]string{propZip: "12345-67890"}, textPlan{
			Refused: []string{"zip is too long for StoneSuite"}}},
		{"not an email", acme(), map[string]string{propEmail: "jane"}, textPlan{Refused: []string{"email is not valid"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, planText(tc.rec, tc.in))
		})
	}
}

func TestGetHistoryReadsTheNewestVersion(t *testing.T) {
	a, _ := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/404") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		assert.Equal(t, "/crm/v3/objects/contacts/7", r.URL.Path)
		assert.Equal(t, []string{"phone", "city"}, r.URL.Query()["propertiesWithHistory"])
		_, _ = w.Write([]byte(`{"id":"7","properties":{"phone":"2"},"propertiesWithHistory":{"phone":[
			{"value":"1","timestamp":"2026-12-02T09:59:00Z"},
			{"value":"2","timestamp":"2026-12-02T10:01:00.000Z"}],"city":[]}}`))
	})
	obj, ok, err := a.getHistory(context.Background(), ObjectContact, "7", "phone", "city")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, map[string]remoteField{"phone": {"2", after}}, obj.fields())

	_, ok, err = a.getHistory(context.Background(), ObjectContact, "404", "phone")
	require.NoError(t, err)
	assert.False(t, ok, "a deleted contact is not an error")
}

func TestModifiedSinceFollowsPages(t *testing.T) {
	calls := 0
	a, _ := testAPI(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		var req map[string]any
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		if calls == 1 {
			assert.NotContains(t, req, "after")
			_, _ = w.Write([]byte(`{"results":[{"id":"1","properties":{"lastmodifieddate":"2026-12-02T10:01:00.000Z"}}],
				"paging":{"next":{"after":"200"}}}`))
			return
		}
		assert.Equal(t, "200", req["after"])
		_, _ = w.Write([]byte(`{"results":[{"id":"2","properties":{"lastmodifieddate":"2026-12-02T10:01:00Z"}}]}`))
	})
	got, more, err := a.modifiedSince(context.Background(), syncedAt)
	require.NoError(t, err)
	assert.False(t, more)
	assert.Equal(t, []modifiedContact{{"1", after}, {"2", after}}, got)
}

func TestRetryWhileBusyPassesOtherErrorsThrough(t *testing.T) {
	calls := 0
	err := retryWhileBusy(context.Background(), func() error { calls++; return ErrNotConnected })
	assert.ErrorIs(t, err, ErrNotConnected)
	assert.Equal(t, 1, calls)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = retryWhileBusy(ctx, func() error { return ErrSyncInProgress })
	assert.ErrorIs(t, err, context.Canceled, "a stopped server does not keep waiting")
}
