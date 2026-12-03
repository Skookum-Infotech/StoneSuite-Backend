package hubspot

import (
	"strings"
	"time"
)

// HubSpot contact properties a pull can bring into StoneSuite, besides propEmail.
// Keep the webhook subscriptions (integrations/hubspot/webhooks.example.json) in step.
const (
	propFirstName = "firstname"
	propLastName  = "lastname"
	propPhone     = "phone"
	propWebsite   = "website"
	propAddress   = "address"
	propCity      = "city"
	propState     = "state"
	propZip       = "zip"
	propCountry   = "country"
	propCompany   = "company"
)

// pullProps lists them all.
var pullProps = []string{
	propFirstName, propLastName, propEmail, propPhone, propCompany, propWebsite,
	propAddress, propCity, propState, propZip, propCountry,
}

// Column limits of the customer table. A longer HubSpot value is refused rather than
// cut: a cut value would be pushed back and shorten HubSpot's too.
const (
	maxPersonName = 50
	maxName       = 100
	maxEmail      = 100
	maxPhone      = 20
	maxWebsite    = 150
	maxLine       = 100
	maxCity       = 100
	maxZip        = 10
)

// remoteField is one HubSpot property and when it last changed there.
type remoteField struct {
	Value     string
	ChangedAt time.Time
}

// pullInput is everything that decides which HubSpot values a record takes.
type pullInput struct {
	Rec    localRecord
	Remote map[string]remoteField
	// Since is when this contact was last in step with StoneSuite. Anything HubSpot
	// changed before it, our own pushes included, is not news.
	Since time.Time
	// Dirty means StoneSuite changed the record since then too, at EditedAt: the
	// later edit of each field wins.
	Dirty    bool
	EditedAt time.Time
	// Shared means several records use this contact (two leads with one email). They
	// are the same person but maybe not the same company.
	Shared bool
}

// incoming picks the HubSpot values the record should take. A blank HubSpot value is
// never taken, just as the push never sends a blank.
func (in pullInput) incoming() map[string]string {
	local := in.Rec.contactProps(false)
	out := map[string]string{}
	for _, p := range pullProps {
		f := in.Remote[p]
		v := strings.TrimSpace(f.Value)
		if v == "" || sameValue(p, v, local[p]) || !f.ChangedAt.After(in.Since) {
			continue
		}
		if in.Dirty && !f.ChangedAt.After(in.EditedAt) {
			continue
		}
		if p == propCompany && (in.Shared || !in.Rec.hasCompany()) {
			continue
		}
		out[p] = v
	}
	return out
}

// sameValue compares a HubSpot value with StoneSuite's, ignoring formatting that
// does not change what it means.
func sameValue(prop, remote, local string) bool {
	switch prop {
	case propEmail:
		return strings.EqualFold(remote, local)
	case propPhone:
		return phoneKey(remote) == phoneKey(local)
	case propWebsite:
		return bareURL(remote) == bareURL(local)
	case propAddress:
		return strings.Join(strings.Fields(remote), " ") == strings.Join(strings.Fields(local), " ")
	}
	return remote == local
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

// columnChange is one customer column to write.
type columnChange struct {
	Column string
	Value  any
}

// textPlan is what the incoming values do to a record, except state and country,
// which need the lookup tables.
type textPlan struct {
	Cols    []columnChange
	Took    []string // properties that fit
	Refused []string // why the others did not
	NewName string   // the record's new customer_name, or "" to keep it
}

// fits returns an incoming value that is present and within limit characters.
func (p *textPlan) fits(in map[string]string, prop string, limit int) (string, bool) {
	v, ok := in[prop]
	if ok && len([]rune(v)) > limit {
		p.Refused = append(p.Refused, prop+" is too long for StoneSuite")
		return "", false
	}
	return v, ok
}

// take writes one property straight to one column.
func (p *textPlan) take(in map[string]string, prop, column string, limit int) {
	if v, ok := p.fits(in, prop, limit); ok {
		p.Cols = append(p.Cols, columnChange{column, v})
		p.Took = append(p.Took, prop)
	}
}

// takePerson writes the contact's name. An individual's record is named after the
// person, so the record's own name follows; a record with no person at all has only
// that name.
func (p *textPlan) takePerson(r localRecord, in map[string]string) {
	first, gotFirst := p.fits(in, propFirstName, maxPersonName)
	last, gotLast := p.fits(in, propLastName, maxPersonName)
	if !gotFirst && !gotLast {
		return
	}
	nameOnly := r.personName() == ""
	curFirst, curLast := r.FirstName, r.LastName
	if nameOnly {
		curFirst, curLast = splitName(r.Name)
	}
	if gotFirst {
		p.Took = append(p.Took, propFirstName)
	} else {
		first = curFirst
	}
	if gotLast {
		p.Took = append(p.Took, propLastName)
	} else {
		last = curLast
	}
	if !nameOnly {
		p.Cols = append(p.Cols, columnChange{"customer_authorized_person_fname", first},
			columnChange{"customer_authorized_person_lname", last})
	}
	if !r.hasCompany() {
		full := strings.TrimSpace(strings.TrimSpace(first) + " " + strings.TrimSpace(last))
		if len([]rune(full)) <= maxName {
			p.NewName = full
		}
	}
}

// takeAddress writes the street. The push sends every StoneSuite address line as one
// HubSpot value, so it comes back as line 1, with anything after a line break as line 2.
func (p *textPlan) takeAddress(in map[string]string) {
	v, ok := in[propAddress]
	if !ok {
		return
	}
	line1, line2, _ := strings.Cut(v, "\n")
	line1, line2 = strings.TrimSpace(line1), strings.Join(strings.Fields(line2), " ")
	if len([]rune(line1)) > maxLine || len([]rune(line2)) > maxLine {
		p.Refused = append(p.Refused, "address is too long for StoneSuite")
		return
	}
	p.Cols = append(p.Cols, columnChange{"customer_addr_line1", line1},
		columnChange{"customer_addr_line2", line2}, columnChange{"customer_addr_suitenum", ""})
	p.Took = append(p.Took, propAddress)
}

// planText turns the incoming values into column writes.
func planText(r localRecord, in map[string]string) textPlan {
	var p textPlan
	p.takePerson(r, in)
	if v, ok := in[propEmail]; ok && !strings.Contains(v, "@") {
		p.Refused = append(p.Refused, "email is not valid")
	} else {
		p.take(in, propEmail, "customer_contact_email", maxEmail)
	}
	p.take(in, propPhone, "customer_primary_phonenum", maxPhone)
	if v, ok := p.fits(in, propCompany, maxName); ok {
		p.NewName = v
		p.Took = append(p.Took, propCompany)
	}
	p.take(in, propWebsite, "customer_cmpny_website", maxWebsite)
	p.takeAddress(in)
	p.take(in, propCity, "customer_addr_city", maxCity)
	p.take(in, propZip, "customer_addr_zip", maxZip)
	return p
}
