package hubspot

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strings"

	"stonesuite-backend/syncrule"
)

// StoneSuite CRM record types (lkp_record_type.record_type_code) that sync.
const (
	typeLead     = "LEAD"
	typeProspect = "PROS"
	typeCustomer = "CUST"
)

// HubSpot property names the push writes.
const (
	propLifecycle = "lifecyclestage"
	propEmail     = "email"
	propDomain    = "domain"
	propName      = "name"

	// The StoneSuite group and its fields, created on first sync (properties.go).
	propGroup  = "stonesuite"
	propID     = "stonesuite_id"
	propNumber = "stonesuite_number"
	propStage  = "stonesuite_stage"
	propStatus = "stonesuite_status"
)

// lifecycleOrder is HubSpot's default lifecycle stage order. HubSpot only lets the
// stage move forward, so the push never sends a value behind the current one.
var lifecycleOrder = []string{
	"subscriber", "lead", "marketingqualifiedlead", "salesqualifiedlead",
	"opportunity", "customer", "evangelist",
}

// lifecycleRank is a stage's place in lifecycleOrder, or -1 for a stage HubSpot
// users defined themselves (or "other"), which the push then leaves alone.
func lifecycleRank(stage string) int {
	for i, s := range lifecycleOrder {
		if s == stage {
			return i
		}
	}
	return -1
}

// lifecycleUpdate reports whether target should be written over current: when
// nothing is set yet, or when target is strictly further along a known order.
func lifecycleUpdate(current, target string) bool {
	if current == "" {
		return true
	}
	cur, tgt := lifecycleRank(current), lifecycleRank(target)
	return cur >= 0 && tgt > cur
}

// localRecord is one StoneSuite lead, prospect or customer as the push sees it.
type localRecord struct {
	UUID       string
	TypeCode   string // LEAD | PROS | CUST
	StatusName string
	Number     string // customer_doc_num, e.g. L-0001
	Name       string // customer_name: the company, or the person when there is no company
	FirstName  string
	LastName   string
	Email      string
	Phone      string
	Website    string
	Line1      string
	Line2      string
	City       string
	State      string
	Zip        string
	Country    string
}

// stageLabel is the StoneSuite stage as people say it.
func (r localRecord) stageLabel() string {
	switch r.TypeCode {
	case typeLead:
		return "Lead"
	case typeProspect:
		return "Prospect"
	case typeCustomer:
		return "Customer"
	}
	return ""
}

// lifecycle is the HubSpot lifecycle stage of this StoneSuite stage.
func (r localRecord) lifecycle() string {
	switch r.TypeCode {
	case typeLead:
		return "lead"
	case typeProspect:
		return "opportunity"
	case typeCustomer:
		return "customer"
	}
	return ""
}

func (r localRecord) personName() string {
	return strings.TrimSpace(strings.TrimSpace(r.FirstName) + " " + strings.TrimSpace(r.LastName))
}

// hasCompany reports whether the record names a company apart from its contact
// person. A record with no person, or whose name is the person's own name, is an
// individual: it becomes a contact only.
func (r localRecord) hasCompany() bool {
	name, person := strings.TrimSpace(r.Name), r.personName()
	return name != "" && person != "" && !strings.EqualFold(name, person)
}

// identifiable reports whether there is anything to tell the contact by.
func (r localRecord) identifiable() bool {
	return strings.TrimSpace(r.Email) != "" || r.personName() != "" || strings.TrimSpace(r.Name) != ""
}

// label names the record in log messages, e.g. "Lead L-0001 Jane Doe".
func (r localRecord) label() string {
	who := r.personName()
	if who == "" {
		who = strings.TrimSpace(r.Name)
	}
	return strings.Join(strings.Fields(r.stageLabel()+" "+r.Number+" "+who), " ")
}

// splitName turns a single full name into first and last: the last word is the
// last name, the rest the first name.
func splitName(full string) (first, last string) {
	words := strings.Fields(full)
	switch len(words) {
	case 0:
		return "", ""
	case 1:
		return words[0], ""
	}
	return strings.Join(words[:len(words)-1], " "), words[len(words)-1]
}

// domainOf reduces a website to the bare domain HubSpot keys companies on:
// "https://www.Acme.com/about" -> "acme.com". "" when there is none.
func domainOf(website string) string {
	w := strings.TrimSpace(website)
	if w == "" {
		return ""
	}
	if !strings.Contains(w, "://") {
		w = "http://" + w
	}
	u, err := url.Parse(w)
	if err != nil {
		return ""
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	if !strings.Contains(host, ".") {
		return ""
	}
	return host
}

// put sets a property only when there is a value, so an empty StoneSuite field
// never wipes what someone typed into HubSpot.
func put(props map[string]string, key, value string) {
	if v := strings.TrimSpace(value); v != "" {
		props[key] = v
	}
}

func (r localRecord) addressLine() string {
	return strings.TrimSpace(strings.TrimSpace(r.Line1) + " " + strings.TrimSpace(r.Line2))
}

// contactProps are the HubSpot contact properties of this record, without the
// lifecycle stage (that depends on what HubSpot holds; see lifecycleUpdate).
// custom adds the StoneSuite fields, once those exist in the account.
func (r localRecord) contactProps(custom bool) map[string]string {
	p := map[string]string{}
	first, last := strings.TrimSpace(r.FirstName), strings.TrimSpace(r.LastName)
	if first == "" && last == "" {
		first, last = splitName(r.Name)
	}
	put(p, "firstname", first)
	put(p, "lastname", last)
	put(p, propEmail, strings.ToLower(r.Email))
	put(p, "phone", r.Phone)
	put(p, "address", r.addressLine())
	put(p, "city", r.City)
	put(p, "state", r.State)
	put(p, "zip", r.Zip)
	put(p, "country", r.Country)
	put(p, "website", r.Website)
	if r.hasCompany() {
		put(p, "company", r.Name)
	}
	if custom {
		r.addCustom(p)
	}
	return p
}

// companyProps are the HubSpot company properties, or nil for an individual.
func (r localRecord) companyProps(custom bool) map[string]string {
	if !r.hasCompany() {
		return nil
	}
	p := map[string]string{}
	put(p, propName, r.Name)
	put(p, propDomain, domainOf(r.Website))
	put(p, "website", r.Website)
	put(p, "phone", r.Phone)
	put(p, "address", r.addressLine())
	put(p, "city", r.City)
	put(p, "state", r.State)
	put(p, "zip", r.Zip)
	put(p, "country", r.Country)
	if custom {
		r.addCustom(p)
	}
	return p
}

func (r localRecord) addCustom(p map[string]string) {
	put(p, propID, r.UUID)
	put(p, propNumber, r.Number)
	put(p, propStage, r.stageLabel())
	put(p, propStatus, r.StatusName)
}

// contentHash fingerprints everything the push would send, so a run can skip a
// record nothing has changed on since its last push.
func (r localRecord) contentHash(custom bool) string {
	b, _ := json.Marshal(struct {
		Contact   map[string]string `json:"c"`
		Company   map[string]string `json:"o"`
		Lifecycle string            `json:"l"`
	}{r.contactProps(custom), r.companyProps(custom), r.lifecycle()})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ruleEntity is the sync rule that governs a record of this type, and how a log
// line names its records: customers have their own rule, leads and prospects
// (one chain of records) share the lead rule.
func ruleEntity(typeCode string) (entity, noun string) {
	if typeCode == typeCustomer {
		return syncrule.EntityCustomer, "customers"
	}
	return syncrule.EntityLead, "leads and prospects"
}
