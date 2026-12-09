package salesforce

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"stonesuite-backend/syncrule"
)

// StoneSuite CRM record types (lkp_record_type.record_type_code) that sync.
const (
	typeLead     = "LEAD"
	typeProspect = "PROS"
	typeCustomer = "CUST"
)

// Account.Type values the push writes, so a Prospect looks different from a
// Customer in Salesforce list views and reports.
const (
	accountTypeProspect = "Prospect"
	accountTypeCustomer = "Customer"
)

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

// accountType is the Account.Type value for this StoneSuite stage; "" for a lead,
// which has no Account yet.
func (r localRecord) accountType() string {
	switch r.TypeCode {
	case typeProspect:
		return accountTypeProspect
	case typeCustomer:
		return accountTypeCustomer
	}
	return ""
}

func (r localRecord) personName() string {
	return strings.TrimSpace(strings.TrimSpace(r.FirstName) + " " + strings.TrimSpace(r.LastName))
}

// hasCompany reports whether the record names a company apart from its contact
// person. A record with no person, or whose name is the person's own name, is an
// individual: Salesforce still requires a Company/Account name, so the person's
// own name is used for it (see companyName).
func (r localRecord) hasCompany() bool {
	name, person := strings.TrimSpace(r.Name), r.personName()
	return name != "" && person != "" && !strings.EqualFold(name, person)
}

// companyName is what goes in Lead.Company or Account.Name: the record's company
// name, or the contact's own name when it names no company apart from them.
func (r localRecord) companyName() string {
	if r.hasCompany() {
		return strings.TrimSpace(r.Name)
	}
	if who := r.personName(); who != "" {
		return who
	}
	return strings.TrimSpace(r.Name)
}

// identifiable reports whether there is anything to tell the record by.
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
// last name, the rest the first name. Salesforce requires a LastName.
func splitName(full string) (first, last string) {
	words := strings.Fields(full)
	switch len(words) {
	case 0:
		return "", ""
	case 1:
		return "", words[0]
	}
	return strings.Join(words[:len(words)-1], " "), words[len(words)-1]
}

// put sets a property only when there is a value, so an empty StoneSuite field
// never wipes what someone typed into Salesforce.
func put(props map[string]any, key, value string) {
	if v := strings.TrimSpace(value); v != "" {
		props[key] = v
	}
}

func (r localRecord) names() (first, last string) {
	first, last = strings.TrimSpace(r.FirstName), strings.TrimSpace(r.LastName)
	if first == "" && last == "" {
		first, last = splitName(r.Name)
	}
	if last == "" {
		// Salesforce requires LastName on both Lead and Contact.
		last = "Unknown"
	}
	return first, last
}

// leadProps are the Salesforce Lead fields of this record, including the
// StoneSuite custom fields once those exist in the org.
func (r localRecord) leadProps(custom bool) map[string]any {
	p := map[string]any{}
	first, last := r.names()
	put(p, "FirstName", first)
	put(p, "LastName", last)
	put(p, "Company", r.companyName())
	put(p, "Email", strings.ToLower(r.Email))
	put(p, "Phone", r.Phone)
	put(p, "Website", r.Website)
	put(p, "Street", r.addressLine())
	put(p, "City", r.City)
	put(p, "State", r.State)
	put(p, "PostalCode", r.Zip)
	put(p, "Country", sfCountry(r.Country))
	if custom {
		r.addCustom(p)
	}
	return p
}

// accountProps are the Salesforce Account fields of this record (a Prospect or
// Customer only; a Lead has no Account yet).
func (r localRecord) accountProps(custom bool) map[string]any {
	p := map[string]any{}
	put(p, "Name", r.companyName())
	put(p, "Type", r.accountType())
	put(p, "Phone", r.Phone)
	put(p, "Website", r.Website)
	put(p, "BillingStreet", r.addressLine())
	put(p, "BillingCity", r.City)
	put(p, "BillingState", r.State)
	put(p, "BillingPostalCode", r.Zip)
	put(p, "BillingCountry", sfCountry(r.Country))
	if custom {
		r.addCustom(p)
	}
	return p
}

// contactProps are the Salesforce Contact fields of this record (a Prospect or
// Customer only).
func (r localRecord) contactProps(custom bool) map[string]any {
	p := map[string]any{}
	first, last := r.names()
	put(p, "FirstName", first)
	put(p, "LastName", last)
	put(p, "Email", strings.ToLower(r.Email))
	put(p, "Phone", r.Phone)
	put(p, "MailingStreet", r.addressLine())
	put(p, "MailingCity", r.City)
	put(p, "MailingState", r.State)
	put(p, "MailingPostalCode", r.Zip)
	put(p, "MailingCountry", sfCountry(r.Country))
	if custom {
		r.addCustom(p)
	}
	return p
}

// StoneSuite custom field API names. UNLIKE HubSpot's CRM schema API (a plain
// REST call), Salesforce custom fields need the Metadata or Tooling API — a
// heavier, not-yet-built step — so sync.go always calls these builders with
// custom=false for now; the plumbing is left in place for when that lands.
const (
	fieldID     = "StoneSuite_Id__c"
	fieldNumber = "StoneSuite_Number__c"
	fieldStage  = "StoneSuite_Stage__c"
	fieldStatus = "StoneSuite_Status__c"
)

func (r localRecord) addCustom(p map[string]any) {
	put(p, fieldID, r.UUID)
	put(p, fieldNumber, r.Number)
	put(p, fieldStage, r.stageLabel())
	put(p, fieldStatus, r.StatusName)
}

func (r localRecord) addressLine() string {
	return strings.TrimSpace(strings.TrimSpace(r.Line1) + " " + strings.TrimSpace(r.Line2))
}

// contentHash fingerprints everything the push would send, so a run can skip a
// record nothing has changed on since its last push.
func (r localRecord) contentHash(custom bool) string {
	b, _ := json.Marshal(struct {
		Lead    map[string]any `json:"l"`
		Account map[string]any `json:"a"`
		Contact map[string]any `json:"c"`
	}{r.leadProps(custom), r.accountProps(custom), r.contactProps(custom)})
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
