package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

// Chat roles allowed in a case history.
const (
	roleUser      = "user"
	roleAssistant = "assistant"
)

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

// validateCase checks one case against the catalog.
func validateCase(c Case) error {
	if strings.TrimSpace(c.Question) == "" {
		return fmt.Errorf("empty question")
	}
	if _, ok := templateByName(c.Category); !ok && c.Category != categoryFollowUp {
		return fmt.Errorf("unknown category %q", c.Category)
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
	tmpl, ok := templateByName(c.Expect.Template)
	if !ok {
		return fmt.Errorf("unknown template %q", c.Expect.Template)
	}
	if c.Category != categoryFollowUp && c.Category != c.Expect.Template {
		return fmt.Errorf("category %q does not match template %q", c.Category, c.Expect.Template)
	}
	return validateExpectSlots(tmpl, c.Expect.Slots)
}

// validateExpectSlots checks slot keys, allowed-ness, value types and date rules.
func validateExpectSlots(tmpl templateDef, slots Slots) error {
	for key, raw := range slots {
		def, ok := slotByName(key)
		if !ok {
			return fmt.Errorf("unknown slot %q", key)
		}
		if !templateAllows(tmpl, key) {
			return fmt.Errorf("slot %q not allowed for template %q", key, tmpl.Name)
		}
		if err := validateSlotValue(def, raw); err != nil {
			return fmt.Errorf("slot %q: %w", key, err)
		}
	}
	if _, ok := slots[slotDateField]; ok {
		_, hasFrom := slots[slotDateFrom]
		_, hasTo := slots[slotDateTo]
		if !hasFrom && !hasTo {
			return fmt.Errorf("date_field set without a date range")
		}
	}
	return validateDateOrder(slots)
}

// validateDateOrder requires date_from <= date_to when both are present.
func validateDateOrder(slots Slots) error {
	var from, to string
	if raw, ok := slots[slotDateFrom]; ok {
		_ = json.Unmarshal(raw, &from) // type already checked by validateSlotValue
	}
	if raw, ok := slots[slotDateTo]; ok {
		_ = json.Unmarshal(raw, &to)
	}
	if from != "" && to != "" && from > to {
		return fmt.Errorf("date_from %s is after date_to %s", from, to)
	}
	return nil
}

// validateSlotValue checks that raw has the right JSON type and value for def.
func validateSlotValue(def slotDef, raw json.RawMessage) error {
	switch def.Kind {
	case kindNumber:
		var f float64
		if err := json.Unmarshal(raw, &f); err != nil {
			return fmt.Errorf("want number: %w", err)
		}
	case kindInteger:
		var n int
		if err := json.Unmarshal(raw, &n); err != nil {
			return fmt.Errorf("want integer: %w", err)
		}
	case kindBool:
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("want boolean: %w", err)
		}
	default:
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("want string: %w", err)
		}
		return validateStringValue(def, s)
	}
	return nil
}

// validateStringValue checks a string-typed slot value (enum membership, date format).
func validateStringValue(def slotDef, s string) error {
	switch def.Kind {
	case kindEnum:
		if !slices.Contains(def.Enum, s) {
			return fmt.Errorf("value %q not in enum", s)
		}
	case kindDate:
		if _, err := time.Parse(dateLayout, s); err != nil {
			return fmt.Errorf("bad date %q, want YYYY-MM-DD: %w", s, err)
		}
	default:
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("empty value")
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
