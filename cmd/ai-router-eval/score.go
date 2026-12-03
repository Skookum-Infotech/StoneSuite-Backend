package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"stonesuite-backend/airouter"
)

// Per-slot outcomes.
const (
	outcomeOK      = "ok"
	outcomeWrong   = "wrong"
	outcomeMissing = "missing"
	outcomeExtra   = "extra"
)

// Prefixes that keep normalised values of different JSON types from colliding.
const (
	prefixString = "s:"
	prefixNumber = "n:"
	prefixBool   = "b:"
	prefixRaw    = "x:"
)

// Output is the router output as the model emitted it.
type Output struct {
	Template string `json:"template"`
	Slots    Slots  `json:"slots"`
}

// CaseScore is the scoring of one case.
type CaseScore struct {
	JSONValid  bool              `json:"json_valid"`
	TemplateOK bool              `json:"template_ok"`
	SlotsOK    bool              `json:"slots_ok"`
	SlotResult map[string]string `json:"slot_result,omitempty"`
}

// rawOutput mirrors the schema shape so required fields can be detected.
type rawOutput struct {
	Template *string         `json:"template"`
	Slots    json.RawMessage `json:"slots"`
}

// parseOutput parses raw model text against the schema shape: template string and slots object required.
func parseOutput(raw string) (Output, bool) {
	var r rawOutput
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return Output{}, false
	}
	if r.Template == nil || len(r.Slots) == 0 || r.Slots[0] != '{' {
		return Output{}, false
	}
	var slots Slots
	if err := json.Unmarshal(r.Slots, &slots); err != nil {
		return Output{}, false
	}
	return Output{Template: *r.Template, Slots: slots}, true
}

// normaliseValue returns a comparable form of a slot value and false when the value is empty (null or blank string).
func normaliseValue(raw json.RawMessage) (string, bool) {
	t := strings.TrimSpace(string(raw))
	if t == "" || t == "null" {
		return "", false
	}
	switch t[0] {
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return prefixRaw + t, true
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return "", false
		}
		return prefixString + strings.ToLower(s), true
	case 't', 'f':
		var v bool
		if err := json.Unmarshal(raw, &v); err != nil {
			return prefixRaw + t, true
		}
		return prefixBool + strconv.FormatBool(v), true
	default:
		var f float64
		if err := json.Unmarshal(raw, &f); err != nil {
			return prefixRaw + t, true
		}
		return prefixNumber + strconv.FormatFloat(f, 'g', -1, 64), true
	}
}

// normaliseSlots normalises every slot value and drops empty slots.
func normaliseSlots(s Slots) map[string]string {
	out := make(map[string]string, len(s))
	for k, v := range s {
		if n, ok := normaliseValue(v); ok {
			out[k] = n
		}
	}
	return out
}

// routeToOutput converts a validated airouter route back to the eval's raw-slot form.
func routeToOutput(r airouter.Route) Output {
	return Output{Template: r.Template, Slots: slotsToRaw(r.Slots)}
}

// slotsToRaw converts airouter's typed slots to a raw slot bag; unset optionals and a false overdue are omitted.
func slotsToRaw(s airouter.Slots) Slots {
	out := Slots{}
	putString := func(key, v string) {
		if v == "" {
			return
		}
		if b, err := json.Marshal(v); err == nil {
			out[key] = b
		}
	}
	putNumber := func(key string, v *float64) {
		if v == nil {
			return
		}
		if b, err := json.Marshal(*v); err == nil {
			out[key] = b
		}
	}
	putDate := func(key string, v *time.Time) {
		if v != nil {
			putString(key, v.Format(dateLayout))
		}
	}
	putString(slotRecordType, s.RecordType)
	putString(slotNumber, s.Number)
	putString(slotStatus, s.Status)
	putString(slotCustomerName, s.CustomerName)
	putString(slotVendorName, s.VendorName)
	putNumber(slotAmountMin, s.AmountMin)
	putNumber(slotAmountMax, s.AmountMax)
	putString(slotDateField, s.DateField)
	putDate(slotDateFrom, s.DateFrom)
	putDate(slotDateTo, s.DateTo)
	if s.Overdue {
		out[slotOverdue] = json.RawMessage("true")
	}
	if s.Days != nil {
		if b, err := json.Marshal(*s.Days); err == nil {
			out[slotDays] = b
		}
	}
	return out
}

// scoreCase scores raw model text against the expectation. json_valid is the schema shape (template string,
// slots object). Slots are scored on airouter.Parse, i.e. exactly what production would act on. When the shape
// is valid but Parse rejects the route (bad enum, bad date, ...), template_ok still uses the raw template
// field and every expected slot counts as missing, because production would fall through without a route.
func scoreCase(raw string, exp Expect) CaseScore {
	out, valid := parseOutput(raw)
	want := normaliseSlots(exp.Slots)
	got := map[string]string{}
	routeOK := false
	if valid {
		if route, err := airouter.Parse(raw, airouter.RecordTypes); err == nil {
			routeOK = true
			got = normaliseSlots(slotsToRaw(route.Slots))
		}
	}
	res := make(map[string]string, len(want))
	slotsOK := routeOK
	for k, w := range want {
		g, present := got[k]
		switch {
		case !present:
			res[k] = outcomeMissing
			slotsOK = false
		case g != w:
			res[k] = outcomeWrong
			slotsOK = false
		default:
			res[k] = outcomeOK
		}
	}
	for k := range got {
		if _, expected := want[k]; !expected {
			res[k] = outcomeExtra
			slotsOK = false
		}
	}
	return CaseScore{
		JSONValid:  valid,
		TemplateOK: valid && out.Template == exp.Template,
		SlotsOK:    slotsOK,
		SlotResult: res,
	}
}
