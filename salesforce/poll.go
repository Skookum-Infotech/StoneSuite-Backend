package salesforce

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	// maxPollPages bounds one look for changed records of one kind.
	maxPollPages = 50
	// pollOverlap re-reads a little before the last look, so a record saved while the
	// look ran, or by a clock slightly behind ours, is not missed.
	pollOverlap = 2 * time.Minute
	// sfTimeLayout is how Salesforce writes a date and time: no colon in the zone.
	sfTimeLayout = "2006-01-02T15:04:05.000-0700"
	// soqlTimeLayout is how a query takes one.
	soqlTimeLayout = "2006-01-02T15:04:05Z"
)

// sfRecord is one Salesforce Lead, Account or Contact.
type sfRecord struct {
	Type       string
	ID         string
	Fields     map[string]string // by Salesforce field name, trimmed
	CreatedAt  time.Time
	ModifiedAt time.Time // the last edit by a person or app
	StampedAt  time.Time // the last change of any kind; what the sync pages by

	// A Lead that was converted, and what it became.
	Converted bool
	AccountID string
	ContactID string
}

// systemFields are read with every record.
var systemFields = []string{"Id", "CreatedDate", "LastModifiedDate", "SystemModstamp"}

// convertedFields are read with every Lead.
var convertedFields = []string{"IsConverted", "ConvertedAccountId", "ConvertedContactId"}

// readFields lists what to ask for on one kind of record.
func readFields(objectType string) []string {
	fields := make([]string, 0, len(pullFields[objectType]))
	for f := range pullFields[objectType] {
		fields = append(fields, f)
	}
	slices.Sort(fields)
	fields = append(slices.Clone(systemFields), fields...)
	if objectType == ObjectLead {
		fields = append(fields, convertedFields...)
	}
	return fields
}

func parseRecord(objectType string, raw map[string]any) (sfRecord, error) {
	text := func(k string) string {
		s, _ := raw[k].(string)
		return strings.TrimSpace(s)
	}
	r := sfRecord{Type: objectType, ID: text("Id"), Fields: map[string]string{},
		AccountID: text("ConvertedAccountId"), ContactID: text("ConvertedContactId")}
	r.Converted, _ = raw["IsConverted"].(bool)
	for f := range pullFields[objectType] {
		r.Fields[f] = text(f)
	}
	for field, at := range map[string]*time.Time{
		"CreatedDate": &r.CreatedAt, "LastModifiedDate": &r.ModifiedAt, "SystemModstamp": &r.StampedAt,
	} {
		t, err := time.Parse(sfTimeLayout, text(field))
		if err != nil {
			return r, fmt.Errorf("salesforce: %s %s has no readable %s: %w", objectType, r.ID, field, err)
		}
		*at = t
	}
	return r, nil
}

// read loads one record; ok=false when Salesforce no longer has it.
func (a *api) read(ctx context.Context, objectType, id string) (sfRecord, bool, error) {
	raw, ok, err := a.get(ctx, objectType, id, readFields(objectType)...)
	if err != nil || !ok {
		return sfRecord{}, false, err
	}
	rec, err := parseRecord(objectType, raw)
	return rec, err == nil, err
}

// changedSince lists the records of one kind Salesforce changed at or after since,
// oldest first. more is true when the page cap cut the list short.
func (a *api) changedSince(ctx context.Context, objectType string, since time.Time) (out []sfRecord, more bool, err error) {
	soql := fmt.Sprintf("SELECT %s FROM %s WHERE SystemModstamp >= %s ORDER BY SystemModstamp, Id",
		strings.Join(readFields(objectType), ", "), sobjectName(objectType), since.UTC().Format(soqlTimeLayout))
	path := soqlPath + "?" + url.Values{"q": {soql}}.Encode()
	for page := 0; page < maxPollPages; page++ {
		var resp struct {
			Records []map[string]any `json:"records"`
			Next    string           `json:"nextRecordsUrl"`
		}
		if err := a.call(ctx, http.MethodGet, path, nil, &resp); err != nil {
			return nil, false, fmt.Errorf("look for changed %ss: %w", objectType, err)
		}
		for _, raw := range resp.Records {
			rec, err := parseRecord(objectType, raw)
			if err != nil {
				return nil, false, err
			}
			out = append(out, rec)
		}
		if resp.Next == "" {
			return out, false, nil
		}
		path = resp.Next
	}
	return out, true, nil
}
