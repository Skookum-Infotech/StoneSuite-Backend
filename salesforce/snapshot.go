package salesforce

import (
	"encoding/json"
	"fmt"
	"strings"
)

// snapshot is what both sides held for one link when they were last in step, by
// Salesforce field name. Salesforce gives a record one change time, not one per
// field, so comparing each side with this is how the sync knows which fields
// changed, and where. It also keeps an edit from bouncing: a field is sent only when
// StoneSuite's value moved, and taken only when Salesforce's did.
type snapshot struct {
	Local  map[string]string `json:"l,omitempty"`
	Remote map[string]string `json:"r,omitempty"`
}

func parseSnapshot(raw []byte) (snapshot, error) {
	s := snapshot{Local: map[string]string{}, Remote: map[string]string{}}
	if len(raw) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return s, fmt.Errorf("salesforce: decode link snapshot: %w", err)
	}
	if s.Local == nil {
		s.Local = map[string]string{}
	}
	if s.Remote == nil {
		s.Remote = map[string]string{}
	}
	return s, nil
}

// changedProps returns the fields StoneSuite changed since the snapshot: all of them
// for a new link.
func (s snapshot) changedProps(props map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range props {
		if old, ok := s.Local[k]; !ok || old != v {
			out[k] = v
		}
	}
	return out
}

// pushed is the snapshot after sent was written to Salesforce and StoneSuite holds
// props. A field StoneSuite left blank is never sent, so Salesforce still has its own.
func (s snapshot) pushed(props, sent map[string]any) snapshot {
	next := snapshot{Local: textProps(props), Remote: map[string]string{}}
	for k, v := range s.Remote {
		next.Remote[k] = v
	}
	for k, v := range textProps(sent) {
		next.Remote[k] = v
	}
	return next
}

// textProps is a props map with its values as text.
func textProps(props map[string]any) map[string]string {
	out := make(map[string]string, len(props))
	for k, v := range props {
		out[k] = fmt.Sprint(v)
	}
	return out
}

// propsFor is what StoneSuite would send for one kind of Salesforce object.
func (r localRecord) propsFor(objectType string) map[string]any {
	switch objectType {
	case ObjectLead:
		return r.leadProps(false)
	case ObjectAccount:
		return r.accountProps(false)
	default:
		return r.contactProps(false)
	}
}

// pullFields are the Salesforce fields a pull reads, by object, with the StoneSuite
// value each one is. The names on the right are the Lead's. Account.Type is not here:
// the stage is StoneSuite's to change.
var pullFields = map[string]map[string]string{
	ObjectLead: {
		fFirstName: fFirstName, fLastName: fLastName, fCompany: fCompany, fEmail: fEmail, fPhone: fPhone,
		fWebsite: fWebsite, fStreet: fStreet, fCity: fCity, fState: fState, fZip: fZip, fCountry: fCountry,
	},
	ObjectAccount: {
		"Name": fCompany, fPhone: fPhone, fWebsite: fWebsite, "BillingStreet": fStreet, "BillingCity": fCity,
		"BillingState": fState, "BillingPostalCode": fZip, "BillingCountry": fCountry,
	},
	ObjectContact: {
		fFirstName: fFirstName, fLastName: fLastName, fEmail: fEmail, fPhone: fPhone, "MailingStreet": fStreet,
		"MailingCity": fCity, "MailingState": fState, "MailingPostalCode": fZip, "MailingCountry": fCountry,
	},
}

// The values a pull can bring into StoneSuite, named after the Lead's fields.
const (
	fFirstName = "FirstName"
	fLastName  = "LastName"
	fCompany   = "Company"
	fEmail     = "Email"
	fPhone     = "Phone"
	fWebsite   = "Website"
	fStreet    = "Street"
	fCity      = "City"
	fState     = "State"
	fZip       = "PostalCode"
	fCountry   = "Country"
)

// sameValue compares a Salesforce value with another, ignoring formatting that does
// not change what it means.
func sameValue(field, a, b string) bool {
	switch field {
	case fEmail:
		return strings.EqualFold(a, b)
	case fPhone:
		return phoneKey(a) == phoneKey(b)
	case fWebsite:
		return bareURL(a) == bareURL(b)
	case fStreet:
		return strings.Join(strings.Fields(a), " ") == strings.Join(strings.Fields(b), " ")
	}
	return a == b
}

// phoneKey is a phone number without its punctuation.
func phoneKey(s string) string {
	return strings.Map(func(r rune) rune {
		if (r >= '0' && r <= '9') || r == '+' {
			return r
		}
		return -1
	}, s)
}

func bareURL(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
	return strings.TrimSuffix(s, "/")
}
