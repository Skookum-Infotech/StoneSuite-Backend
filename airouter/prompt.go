package airouter

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// charsPerToken is the rough characters-per-token ratio used to size the prompt.
const charsPerToken = 4

// routingRules are compact, mistake-driven rules rendered after the slot list.
var routingRules = []string{
	`"outstanding", "unpaid", "open balance", "owed" mean money not yet paid: set no status and no overdue (overdue only for overdue / past due / late).`,
	`Product words (slabs, granite, quartz, marble, stock, items, material) are never customer_name or vendor_name.`,
	`"show / list / which / what are" = list_records, even with an amount filter like "over 250". sum_amount only for "total / how much / sum / value of". count_records only for "how many / count / number of".`,
	`Vendor-side record_types (vendor, purchase_order, vendor_bill, vendor_payment, vendor_credit, item_receipt, requisition, expense) put a company name in vendor_name; customer-side ones in customer_name.`,
	`Follow-ups: keep every slot from the previous user question and change only what the new message changes (record_type, dates, status, amounts, names).`,
	`"how do I / where do I / how to / can I set up" questions about using the app = help with no slots.`,
}

// exampleSlots is the typed slot bag used to render few-shot examples.
type exampleSlots struct {
	RecordType   string   `json:"record_type,omitempty"`
	Number       string   `json:"number,omitempty"`
	Status       string   `json:"status,omitempty"`
	CustomerName string   `json:"customer_name,omitempty"`
	VendorName   string   `json:"vendor_name,omitempty"`
	AmountMin    *float64 `json:"amount_min,omitempty"`
	AmountMax    *float64 `json:"amount_max,omitempty"`
	DateField    string   `json:"date_field,omitempty"`
	DateFrom     string   `json:"date_from,omitempty"`
	DateTo       string   `json:"date_to,omitempty"`
	Overdue      *bool    `json:"overdue,omitempty"`
	Days         *int     `json:"days,omitempty"`
}

// exampleOutput is one few-shot answer.
type exampleOutput struct {
	Template   string       `json:"template"`
	Confidence float64      `json:"confidence"`
	Slots      exampleSlots `json:"slots"`
}

// exampleConfidence is the confidence shown in few-shot examples. Nothing reads
// the model's confidence (it is near-constant); the field stays because emitting
// it before slots measurably improves slot accuracy (eval r4 vs r5).
const exampleConfidence = 0.9

// fewShot is one few-shot question and its answer.
type fewShot struct {
	Question string
	Answer   exampleOutput
}

// approxTokens estimates the token count of s.
func approxTokens(s string) int {
	return len(s) / charsPerToken
}

// fewShots builds the few-shot examples; dates come from the same rule table as the prompt.
func fewShots(today time.Time) ([]fewShot, error) {
	from, to, err := dateRange(today, phraseLastMonth)
	if err != nil {
		return nil, fmt.Errorf("few-shot dates: %w", err)
	}
	amount, yes, days, owedMin := 2500.0, true, 10, 400.0
	return []fewShot{
		{"how many draft estimates did we make last month?", exampleOutput{TmplCountRecords, exampleConfidence,
			exampleSlots{RecordType: "estimate", Status: StatusDraft, DateField: DateFieldCreated, DateFrom: from, DateTo: to}}},
		{"total of Northwind's overdue invoices over $2.5k", exampleOutput{TmplSumAmount, exampleConfidence,
			exampleSlots{RecordType: "invoice", CustomerName: "Northwind", AmountMin: &amount, Overdue: &yes}}},
		{"which sent quotes have gone quiet for 10 days?", exampleOutput{TmplFollowupStale, exampleConfidence,
			exampleSlots{Days: &days}}},
		{"what do we still owe Pinecrest Supply on vendor bills over $400?", exampleOutput{TmplListRecords, exampleConfidence,
			exampleSlots{RecordType: "vendor_bill", VendorName: "Pinecrest Supply", AmountMin: &owedMin}}},
		{"how do I set up a recurring invoice?", exampleOutput{TmplHelp, exampleConfidence, exampleSlots{}}},
		{"wipe all my old leads", exampleOutput{TmplUnsupported, exampleConfidence, exampleSlots{}}},
	}, nil
}

// SystemPrompt renders the router system prompt for today; it does not depend on the caller's grants.
func SystemPrompt(today time.Time) (string, error) {
	shots, err := fewShots(today)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("You route a StoneSuite CRM user's question to one task template and fill its slots. ")
	b.WriteString("Reply with JSON only: {\"template\":..., \"slots\":{...}}. ")
	b.WriteString("Omit any slot the user did not state. Never invent values.\n")
	fmt.Fprintf(&b, "Today is %s (%s).\n\nTemplates (allowed slots):\n", today.Format(dateLayout), today.Weekday())
	for _, t := range templates {
		slots := "none"
		if len(t.Slots) > 0 {
			slots = strings.Join(t.Slots, ",")
		}
		if len(t.Slots) == len(filterSlots) {
			slots = "filters"
		}
		fmt.Fprintf(&b, "- %s: %s [%s]\n", t.Name, t.Description, slots)
	}
	fmt.Fprintf(&b, "filters = %s\n\nSlots:\n", strings.Join(filterSlots, ","))
	for _, s := range slotDefs {
		fmt.Fprintf(&b, "- %s: %s\n", s.Name, slotRuleText(s))
	}
	b.WriteString("\nRules:\n")
	for _, r := range routingRules {
		fmt.Fprintf(&b, "- %s\n", r)
	}
	b.WriteString("\nDates (weeks run Monday-Sunday; any month name = that month of the current year; " +
		"with date_field=due, \"this month/quarter/year\" run to the END of the period, otherwise to today):\n")
	b.WriteString(renderDateTable(today))
	b.WriteString("\nExamples:\n")
	for _, s := range shots {
		ans, err := json.Marshal(s.Answer)
		if err != nil {
			return "", fmt.Errorf("marshal few-shot answer: %w", err)
		}
		fmt.Fprintf(&b, "Q: %s\nA: %s\n", s.Question, ans)
	}
	return b.String(), nil
}

// slotRuleText renders one slot's type, enum values and rule for the prompt.
func slotRuleText(s slotDef) string {
	switch s.Kind {
	case kindEnum:
		return fmt.Sprintf("one of %s. %s", strings.Join(s.Enum, "|"), s.Rule)
	case kindNumber:
		return "number. " + s.Rule
	case kindInteger:
		return "integer. " + s.Rule
	case kindBool:
		return "boolean. " + s.Rule
	default:
		return s.Rule
	}
}
