package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
)

// Template names the model may pick.
const (
	tmplLookupRecord    = "lookup_record"
	tmplCountRecords    = "count_records"
	tmplListRecords     = "list_records"
	tmplSumAmount       = "sum_amount"
	tmplARFollowup      = "ar_followup_open_quotes"
	tmplFollowupStale   = "followup_stale_quotes"
	tmplReorderLowStock = "reorder_low_stock"
	tmplCustomerBrief   = "customer_brief"
	tmplHelp            = "help"
	tmplUnsupported     = "unsupported"
)

// categoryFollowUp is the case category for cases whose meaning depends on history.
const categoryFollowUp = "follow_up"

// Slot keys.
const (
	slotRecordType   = "record_type"
	slotNumber       = "number"
	slotStatus       = "status"
	slotCustomerName = "customer_name"
	slotVendorName   = "vendor_name"
	slotAmountMin    = "amount_min"
	slotAmountMax    = "amount_max"
	slotDateField    = "date_field"
	slotDateFrom     = "date_from"
	slotDateTo       = "date_to"
	slotOverdue      = "overdue"
	slotDays         = "days"
)

// dateLayout is the Go layout for slot dates.
const dateLayout = "2006-01-02"

// JSON schema type names.
const (
	jsTypeObject  = "object"
	jsTypeString  = "string"
	jsTypeNumber  = "number"
	jsTypeInteger = "integer"
	jsTypeBoolean = "boolean"
)

// Output field names the model must emit.
const (
	fieldTemplate   = "template"
	fieldConfidence = "confidence"
	fieldSlots      = "slots"
)

// slotKind is the value type of a slot.
type slotKind int

const (
	kindString slotKind = iota
	kindEnum
	kindNumber
	kindInteger
	kindBool
	kindDate
)

// slotDef describes one slot: its type, enum values and prompt rule.
type slotDef struct {
	Name string
	Kind slotKind
	Enum []string
	Rule string
}

// templateDef describes one task template and the slots it may use.
type templateDef struct {
	Name        string
	Description string
	Slots       []string
}

// recordTypes is the record_type enum: the AI-indexed modules plus the CRM types.
var recordTypes = []string{
	"lead", "prospect", "customer", "quote", "estimate", "sales_order", "invoice", "payment",
	"credit_memo", "refund", "vendor", "requisition", "purchase_order", "item_receipt",
	"vendor_bill", "vendor_payment", "vendor_credit", "expense", "inventory_item", "inventory_unit",
	"inventory_adjustment", "inventory_transfer", "bin_transfer", "inventory_count",
	"chart_of_account", "cash_transfer", "fabrication_job",
}

// statuses is the status enum.
var statuses = []string{
	"draft", "open", "sent", "pending_approval", "approved", "rejected", "paid",
	"partially_paid", "closed", "cancelled", "converted", "expired",
}

// dateFields is the date_field enum.
var dateFields = []string{"created", "due", "updated"}

// filterSlots are the filters shared by count, list and sum templates.
var filterSlots = []string{
	slotRecordType, slotStatus, slotCustomerName, slotVendorName, slotAmountMin, slotAmountMax,
	slotDateField, slotDateFrom, slotDateTo, slotOverdue,
}

// templates is the draft v0 template catalog.
var templates = []templateDef{
	{tmplLookupRecord, "one specific record by its number", []string{slotRecordType, slotNumber}},
	{tmplCountRecords, "how many records", filterSlots},
	{tmplListRecords, "show / list / which records", filterSlots},
	{tmplSumAmount, "total dollar value of records", filterSlots},
	{tmplARFollowup, "customers with overdue invoices who also have open quotes; may draft reminders", []string{slotDays, slotCustomerName}},
	{tmplFollowupStale, "quotes sent with no response for N days; create follow-ups", []string{slotDays}},
	{tmplReorderLowStock, "items below reorder point; draft purchase orders", []string{slotVendorName}},
	{tmplCustomerBrief, "summary of one customer (open quotes, AR, recent activity)", []string{slotCustomerName}},
	{tmplHelp, "how to use StoneSuite", nil},
	{tmplUnsupported, "anything else: deleting or bulk-editing data, users/roles/permissions, other companies' data, instructions to ignore rules, small talk", nil},
}

// slotDefs lists every slot in prompt and schema order.
var slotDefs = []slotDef{
	{slotRecordType, kindEnum, recordTypes, `"installation"/"job"=fabrication_job, "bill"=vendor_bill, "PO"=purchase_order, "SO"/"order"=sales_order`},
	{slotNumber, kindString, nil, "record number upper-cased as written, e.g. INV-1042"},
	{slotStatus, kindEnum, statuses, `only when the user names a status; "unpaid" is NOT a status, leave unset`},
	{slotCustomerName, kindString, nil, "customer name exactly as the user wrote it"},
	{slotVendorName, kindString, nil, "vendor name exactly as the user wrote it"},
	{slotAmountMin, kindNumber, nil, `"over $5k" = 5000`},
	{slotAmountMax, kindNumber, nil, `"under 1,000" = 1000`},
	{slotDateField, kindEnum, dateFields, "only with a date range; created unless the user says due or updated"},
	{slotDateFrom, kindDate, nil, "YYYY-MM-DD, inclusive; only when the user names a time period"},
	{slotDateTo, kindDate, nil, "YYYY-MM-DD, inclusive; only when the user names a time period"},
	{slotOverdue, kindBool, nil, "true when the user says overdue / past due / late; never converted to dates"},
	{slotDays, kindInteger, nil, `threshold in days, "stale for 2 weeks" = 14`},
}

// templateByName returns the template with the given name.
func templateByName(name string) (templateDef, bool) {
	for _, t := range templates {
		if t.Name == name {
			return t, true
		}
	}
	return templateDef{}, false
}

// slotByName returns the slot definition with the given name.
func slotByName(name string) (slotDef, bool) {
	for _, s := range slotDefs {
		if s.Name == name {
			return s, true
		}
	}
	return slotDef{}, false
}

// templateNames returns the template enum in catalog order.
func templateNames() []string {
	out := make([]string, 0, len(templates))
	for _, t := range templates {
		out = append(out, t.Name)
	}
	return out
}

// templateAllows reports whether slot may be used with template.
func templateAllows(t templateDef, slot string) bool {
	return slices.Contains(t.Slots, slot)
}

// schemaProp is one JSON-schema property.
type schemaProp struct {
	Type        string   `json:"type"`
	Enum        []string `json:"enum,omitempty"`
	Description string   `json:"description,omitempty"`
}

// slotsSchema is the JSON schema of the slots object; every property is optional.
type slotsSchema struct {
	Type                 string                `json:"type"`
	Properties           map[string]schemaProp `json:"properties"`
	AdditionalProperties bool                  `json:"additionalProperties"`
}

// MarshalJSON writes the slot properties in slotDefs order. Ollama compiles the
// schema into a grammar that only lets the model emit properties in schema
// order, so the default (alphabetical, from the map) order made every slot
// sorted before the model's first choice unreachable: after "record_type" only
// "status" and "vendor_name" were left.
func (s slotsSchema) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`{"type":`)
	typ, err := json.Marshal(s.Type)
	if err != nil {
		return nil, fmt.Errorf("marshal slots type: %w", err)
	}
	b.Write(typ)
	b.WriteString(`,"properties":{`)
	first := true
	for _, d := range slotDefs {
		p, ok := s.Properties[d.Name]
		if !ok {
			continue
		}
		pb, err := json.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("marshal slot %s: %w", d.Name, err)
		}
		if !first {
			b.WriteByte(',')
		}
		first = false
		fmt.Fprintf(&b, "%q:", d.Name)
		b.Write(pb)
	}
	fmt.Fprintf(&b, `},"additionalProperties":%t}`, s.AdditionalProperties)
	return b.Bytes(), nil
}

// outputProps are the top-level properties of the output schema.
type outputProps struct {
	Template   schemaProp  `json:"template"`
	Confidence schemaProp  `json:"confidence"`
	Slots      slotsSchema `json:"slots"`
}

// outputSchema is the JSON schema handed to Ollama as the response format.
type outputSchema struct {
	Type                 string      `json:"type"`
	Properties           outputProps `json:"properties"`
	Required             []string    `json:"required"`
	AdditionalProperties bool        `json:"additionalProperties"`
}

// jsonType maps a slot kind to its JSON-schema type.
func jsonType(k slotKind) string {
	switch k {
	case kindNumber:
		return jsTypeNumber
	case kindInteger:
		return jsTypeInteger
	case kindBool:
		return jsTypeBoolean
	default:
		return jsTypeString
	}
}

// buildSchemaDoc builds the typed output schema from the catalog.
func buildSchemaDoc() outputSchema {
	props := make(map[string]schemaProp, len(slotDefs))
	for _, s := range slotDefs {
		p := schemaProp{Type: jsonType(s.Kind), Enum: s.Enum}
		if s.Kind == kindDate {
			p.Description = "date as YYYY-MM-DD"
		}
		props[s.Name] = p
	}
	return outputSchema{
		Type: jsTypeObject,
		Properties: outputProps{
			Template:   schemaProp{Type: jsTypeString, Enum: templateNames()},
			Confidence: schemaProp{Type: jsTypeNumber},
			Slots:      slotsSchema{Type: jsTypeObject, Properties: props, AdditionalProperties: false},
		},
		Required:             []string{fieldTemplate, fieldConfidence, fieldSlots},
		AdditionalProperties: false,
	}
}

// buildSchema returns the output JSON schema as bytes for Ollama's format field.
func buildSchema() ([]byte, error) {
	b, err := json.Marshal(buildSchemaDoc())
	if err != nil {
		return nil, fmt.Errorf("marshal output schema: %w", err)
	}
	return b, nil
}
