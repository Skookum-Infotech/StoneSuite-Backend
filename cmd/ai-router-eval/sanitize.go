package main

import (
	"encoding/json"
	"strings"
)

// placeholderStrings are string values small models emit for "no value"; matched case-insensitively after trimming.
var placeholderStrings = []string{"none", "null", "n/a", "unknown", "any", "all"}

// isPlaceholderString reports whether s is empty or a "no value" word.
func isPlaceholderString(s string) bool {
	t := strings.ToLower(strings.TrimSpace(s))
	if t == "" {
		return true
	}
	for _, p := range placeholderStrings {
		if t == p {
			return true
		}
	}
	return false
}

// sanitizeValue cleans one slot value; it returns false when the value is a placeholder and must be dropped.
func sanitizeValue(key string, raw json.RawMessage) (json.RawMessage, bool) {
	t := strings.TrimSpace(string(raw))
	if t == "" || t == "null" {
		return nil, false
	}
	switch t[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return raw, true
		}
		s = strings.TrimSpace(s)
		if isPlaceholderString(s) {
			return nil, false
		}
		if key == slotNumber {
			s = strings.ToUpper(s)
		}
		b, err := json.Marshal(s)
		if err != nil {
			return raw, true
		}
		return b, true
	case 't', 'f':
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			return raw, true
		}
		return raw, v
	default:
		var f float64
		if err := json.Unmarshal(raw, &f); err != nil {
			return raw, true
		}
		return raw, f != 0
	}
}

// sanitizeOutput is the post-processing the real router applies to model output before use:
// it drops slots the chosen template does not allow, drops placeholder values (false, 0,
// empty or "none"/"n/a"-style strings), trims strings and upper-cases number. The input is not modified.
func sanitizeOutput(o Output) Output {
	out := Output{Template: o.Template, Confidence: o.Confidence, Slots: Slots{}}
	tmpl, known := templateByName(o.Template)
	for key, raw := range o.Slots {
		if !known || !templateAllows(tmpl, key) {
			continue
		}
		if v, ok := sanitizeValue(key, raw); ok {
			out.Slots[key] = v
		}
	}
	return out
}
