package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"stonesuite-backend/airouter"
)

// Chat roles allowed in a case history.
const (
	roleUser      = "user"
	roleAssistant = "assistant"
)

// categoryFollowUp marks cases whose meaning depends on the history.
const categoryFollowUp = "follow_up"

// Slot keys used by the eval's own checks and the airouter adapter; they mirror the schema keys.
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

// dateLayout is the layout of date slots.
const dateLayout = "2006-01-02"

// Message is one prior chat turn.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Slots is a slot bag keyed by slot name; values stay raw JSON until normalised.
type Slots map[string]json.RawMessage

// Expect is the expected router output for a case.
type Expect struct {
	Template string `json:"template"`
	Slots    Slots  `json:"slots"`
}

// Case is one eval question with its expected routing.
type Case struct {
	ID       string    `json:"id"`
	Category string    `json:"category"`
	Question string    `json:"question"`
	History  []Message `json:"history,omitempty"`
	Expect   Expect    `json:"expect"`
}

// loadCases reads, decodes and validates the case file.
func loadCases(path string) ([]Case, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read cases file %s: %w", path, err)
	}
	cases, err := parseCases(b)
	if err != nil {
		return nil, fmt.Errorf("cases file %s: %w", path, err)
	}
	return cases, nil
}

// parseCases decodes and validates case JSON.
func parseCases(b []byte) ([]Case, error) {
	var cases []Case
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cases); err != nil {
		return nil, fmt.Errorf("decode cases: %w", err)
	}
	if err := validateCases(cases); err != nil {
		return nil, err
	}
	return cases, nil
}

// validateCases checks every case and rejects duplicate ids.
func validateCases(cases []Case) error {
	seen := make(map[string]bool, len(cases))
	for i, c := range cases {
		if c.ID == "" {
			return fmt.Errorf("case #%d: empty id", i)
		}
		if seen[c.ID] {
			return fmt.Errorf("case %q: duplicate id", c.ID)
		}
		seen[c.ID] = true
		if err := validateCase(c); err != nil {
			return fmt.Errorf("case %q: %w", c.ID, err)
		}
	}
	return nil
}

// validateCase checks one case against the airouter catalog.
func validateCase(c Case) error {
	if strings.TrimSpace(c.Question) == "" {
		return fmt.Errorf("empty question")
	}
	if c.Category != categoryFollowUp {
		if err := knownTemplate(c.Category); err != nil {
			return fmt.Errorf("unknown category %q", c.Category)
		}
	}
	if c.Category == categoryFollowUp && len(c.History) == 0 {
		return fmt.Errorf("follow_up case has no history")
	}
	for i, m := range c.History {
		if m.Role != roleUser && m.Role != roleAssistant {
			return fmt.Errorf("history[%d]: bad role %q", i, m.Role)
		}
		if strings.TrimSpace(m.Content) == "" {
			return fmt.Errorf("history[%d]: empty content", i)
		}
	}
	if err := knownTemplate(c.Expect.Template); err != nil {
		return fmt.Errorf("unknown template %q", c.Expect.Template)
	}
	if c.Category != categoryFollowUp && c.Category != c.Expect.Template {
		return fmt.Errorf("category %q does not match template %q", c.Category, c.Expect.Template)
	}
	return validateExpectSlots(c.Expect)
}

// probeRoute is the router output shape fed to airouter.Parse when validating cases.
type probeRoute struct {
	Template string `json:"template"`
	Slots    Slots  `json:"slots"`
}

// knownTemplate reports an error when airouter does not know the template name.
func knownTemplate(name string) error {
	raw, err := json.Marshal(probeRoute{Template: name, Slots: Slots{}})
	if err != nil {
		return fmt.Errorf("marshal template probe: %w", err)
	}
	if _, err := airouter.Parse(string(raw), airouter.RecordTypes); err != nil {
		return fmt.Errorf("probe template %q: %w", name, err)
	}
	return nil
}

// validateExpectSlots validates expected slots with the production parser. The slots must survive
// airouter's sanitizer unchanged: a slot the template does not allow, an unknown key, a placeholder
// value or a customer/vendor name on the wrong side would otherwise be silently rewritten.
func validateExpectSlots(exp Expect) error {
	raw, err := json.Marshal(probeRoute{Template: exp.Template, Slots: exp.Slots})
	if err != nil {
		return fmt.Errorf("marshal expected route: %w", err)
	}
	route, err := airouter.Parse(string(raw), airouter.RecordTypes)
	if err != nil {
		return fmt.Errorf("expected slots invalid: %w", err)
	}
	got := normaliseSlots(slotsToRaw(route.Slots))
	want := normaliseSlots(exp.Slots)
	for key := range want {
		if _, ok := got[key]; !ok {
			return fmt.Errorf("slot %q not allowed for template %q or rejected by the sanitizer", key, exp.Template)
		}
	}
	if _, ok := want[slotDateField]; ok {
		_, hasFrom := want[slotDateFrom]
		_, hasTo := want[slotDateTo]
		if !hasFrom && !hasTo {
			return fmt.Errorf("date_field set without a date range")
		}
	}
	return nil
}

// filterCases keeps only cases whose id is in ids, in file order.
func filterCases(cases []Case, ids []string) []Case {
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[strings.TrimSpace(id)] = true
	}
	var out []Case
	for _, c := range cases {
		if want[c.ID] {
			out = append(out, c)
		}
	}
	return out
}
