package salesforce

import (
	"strings"
	"time"
)

// Column limits of the customer table. A longer Salesforce value is refused rather
// than cut, so the StoneSuite record never shows half an address.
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

// mergeInput is everything that decides which Salesforce values a record takes.
type mergeInput struct {
	Rec      localRecord
	Remote   sfRecord
	Snap     snapshot
	EditedAt time.Time // when a person last edited the StoneSuite record
	// SharedAccount means several StoneSuite records use this Account. They are the
	// same company but not the same person, so only company details are theirs to take.
	SharedAccount bool
}

// incoming picks the values the record should take, by StoneSuite value name, and
// the Salesforce fields they came from. A field both sides changed goes to the later
// edit. A blank Salesforce value is never taken, just as the push never sends a blank.
func (in mergeInput) incoming() (values map[string]string, fields []string) {
	local := textProps(in.Rec.propsFor(in.Remote.Type))
	values = map[string]string{}
	for field, name := range pullFields[in.Remote.Type] {
		v := in.Remote.Fields[field]
		if v == "" || sameValue(name, v, in.Snap.Remote[field]) || sameValue(name, v, local[field]) {
			continue
		}
		if local[field] != in.Snap.Local[field] && !in.Remote.ModifiedAt.After(in.EditedAt) {
			continue
		}
		if in.SharedAccount && name != fCompany && name != fWebsite {
			continue
		}
		values[name] = v
		fields = append(fields, field)
	}
	return values, fields
}

// merged is the snapshot after the pull. Every Salesforce value has now been seen.
// StoneSuite's side moves on only for handled fields (taken or refused) and those
// that agree; any other change StoneSuite made is still waiting to be sent.
func (in mergeInput) merged(after localRecord, handled []string) snapshot {
	local := textProps(after.propsFor(in.Remote.Type))
	next := snapshot{Local: map[string]string{}, Remote: map[string]string{}}
	for k, v := range in.Snap.Local {
		next.Local[k] = v
	}
	settle := func(field string) {
		if v, ok := local[field]; ok {
			next.Local[field] = v
		} else {
			delete(next.Local, field)
		}
	}
	for field, name := range pullFields[in.Remote.Type] {
		next.Remote[field] = in.Remote.Fields[field]
		if sameValue(name, in.Remote.Fields[field], local[field]) {
			settle(field)
		}
	}
	for _, field := range handled {
		settle(field)
	}
	return next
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
	Took    []string // values that fit
	Refused []string // why the others did not
	NewName string   // the record's new customer_name, or "" to keep it
}

// fits returns an incoming value that is present and within limit characters.
func (p *textPlan) fits(in map[string]string, name string, limit int) (string, bool) {
	v, ok := in[name]
	if ok && len([]rune(v)) > limit {
		p.Refused = append(p.Refused, fieldLabel(name)+" is too long for StoneSuite")
		return "", false
	}
	return v, ok
}

// take writes one value straight to one column.
func (p *textPlan) take(in map[string]string, name, column string, limit int) {
	if v, ok := p.fits(in, name, limit); ok {
		p.Cols = append(p.Cols, columnChange{column, v})
		p.Took = append(p.Took, name)
	}
}

// takePerson writes the contact person. A record named after its person follows the
// person's new name. One with no person gains one and keeps its own name, which
// Salesforce holds apart as the company.
func (p *textPlan) takePerson(r localRecord, in map[string]string) {
	first, gotFirst := p.fits(in, fFirstName, maxPersonName)
	last, gotLast := p.fits(in, fLastName, maxPersonName)
	if !gotFirst && !gotLast {
		return
	}
	curFirst, curLast := r.FirstName, r.LastName
	if r.personName() == "" {
		curFirst, curLast = splitName(r.Name)
	}
	if gotFirst {
		p.Took = append(p.Took, fFirstName)
	} else {
		first = curFirst
	}
	if gotLast {
		p.Took = append(p.Took, fLastName)
	} else {
		last = curLast
	}
	p.Cols = append(p.Cols, columnChange{"customer_authorized_person_fname", first},
		columnChange{"customer_authorized_person_lname", last})
	if r.personName() != "" && !r.hasCompany() {
		full := strings.TrimSpace(strings.TrimSpace(first) + " " + strings.TrimSpace(last))
		if len([]rune(full)) <= maxName {
			p.NewName = full
		}
	}
}

// splitStreet turns Salesforce's one street value into StoneSuite's two lines.
func splitStreet(v string) (line1, line2 string) {
	line1, line2, _ = strings.Cut(v, "\n")
	return strings.TrimSpace(line1), strings.Join(strings.Fields(line2), " ")
}

func (p *textPlan) takeStreet(in map[string]string) {
	v, ok := in[fStreet]
	if !ok {
		return
	}
	line1, line2 := splitStreet(v)
	if len([]rune(line1)) > maxLine || len([]rune(line2)) > maxLine {
		p.Refused = append(p.Refused, "street is too long for StoneSuite")
		return
	}
	p.Cols = append(p.Cols, columnChange{"customer_addr_line1", line1},
		columnChange{"customer_addr_line2", line2}, columnChange{"customer_addr_suitenum", ""})
	p.Took = append(p.Took, fStreet)
}

// planText turns the incoming values into column writes.
func planText(r localRecord, in map[string]string) textPlan {
	var p textPlan
	p.takePerson(r, in)
	if v, ok := p.fits(in, fCompany, maxName); ok {
		p.NewName = v
		p.Took = append(p.Took, fCompany)
	}
	p.take(in, fEmail, "customer_contact_email", maxEmail)
	p.take(in, fPhone, "customer_primary_phonenum", maxPhone)
	p.take(in, fWebsite, "customer_cmpny_website", maxWebsite)
	p.takeStreet(in)
	p.take(in, fCity, "customer_addr_city", maxCity)
	p.take(in, fZip, "customer_addr_zip", maxZip)
	return p
}

var fieldLabels = map[string]string{
	fFirstName: "first name", fLastName: "last name", fCompany: "company", fEmail: "email", fPhone: "phone",
	fWebsite: "website", fStreet: "street", fCity: "city", fState: "state", fZip: "zip code", fCountry: "country",
}

// fieldLabel is a value's name as people say it, for the activity list.
func fieldLabel(name string) string { return fieldLabels[name] }

func fieldLabelList(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = fieldLabel(n)
	}
	return strings.Join(out, ", ")
}
