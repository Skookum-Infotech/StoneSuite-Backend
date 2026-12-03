package airouter

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
)

// ErrInvalid wraps every Parse failure so callers can errors.Is it and fall through.
var ErrInvalid = errors.New("airouter: invalid route")

// Slots are the validated slot values; unset optionals are nil or zero.
type Slots struct {
	RecordType   string
	Number       string
	Status       string
	CustomerName string
	VendorName   string
	AmountMin    *float64
	AmountMax    *float64
	DateField    string
	DateFrom     *time.Time
	DateTo       *time.Time
	Overdue      bool
	Days         *int
}

// Route is a validated router decision.
type Route struct {
	Template string
	Slots    Slots
}

// rawRoute is the model output before validation.
type rawRoute struct {
	Template string   `json:"template"`
	Slots    rawSlots `json:"slots"`
}

// Parse decodes, sanitizes and validates the model's raw JSON; types are the record types the caller may use.
func Parse(raw string, types []string) (Route, error) {
	var rr rawRoute
	if err := json.Unmarshal([]byte(raw), &rr); err != nil {
		return Route{}, fmt.Errorf("%w: decode output: %v", ErrInvalid, err)
	}
	if _, ok := templateByName(rr.Template); !ok {
		return Route{}, fmt.Errorf("%w: unknown template %q", ErrInvalid, rr.Template)
	}
	slots, err := buildSlots(sanitizeSlots(rr.Template, rr.Slots), types)
	if err != nil {
		return Route{}, err
	}
	return Route{Template: rr.Template, Slots: slots}, nil
}

// buildSlots validates sanitized raw slots into the typed struct.
func buildSlots(raw rawSlots, types []string) (Slots, error) {
	var s Slots
	for key, v := range raw {
		if err := setSlot(&s, key, v, types); err != nil {
			return Slots{}, err
		}
	}
	if s.DateFrom != nil && s.DateTo != nil && s.DateFrom.After(*s.DateTo) {
		return Slots{}, fmt.Errorf("%w: date_from is after date_to", ErrInvalid)
	}
	if s.AmountMin != nil && s.AmountMax != nil && *s.AmountMin > *s.AmountMax {
		return Slots{}, fmt.Errorf("%w: amount_min is above amount_max", ErrInvalid)
	}
	return s, nil
}

// setSlot validates one slot value and stores it in s.
func setSlot(s *Slots, key string, raw json.RawMessage, types []string) error {
	switch key {
	case slotRecordType:
		return setEnum(&s.RecordType, key, raw, allowedRecordTypes(types))
	case slotStatus:
		return setEnum(&s.Status, key, raw, statuses)
	case slotDateField:
		return setEnum(&s.DateField, key, raw, dateFields)
	case slotNumber:
		return setString(&s.Number, key, raw)
	case slotCustomerName:
		return setString(&s.CustomerName, key, raw)
	case slotVendorName:
		return setString(&s.VendorName, key, raw)
	case slotAmountMin:
		return setAmount(&s.AmountMin, key, raw)
	case slotAmountMax:
		return setAmount(&s.AmountMax, key, raw)
	case slotDateFrom:
		return setDate(&s.DateFrom, key, raw)
	case slotDateTo:
		return setDate(&s.DateTo, key, raw)
	case slotOverdue:
		if err := json.Unmarshal(raw, &s.Overdue); err != nil {
			return fmt.Errorf("%w: %s is not a boolean", ErrInvalid, key)
		}
		return nil
	case slotDays:
		return setDays(&s.Days, key, raw)
	default:
		return fmt.Errorf("%w: unknown slot %q", ErrInvalid, key)
	}
}

// setString stores a string slot.
func setString(dst *string, key string, raw json.RawMessage) error {
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("%w: %s is not a string", ErrInvalid, key)
	}
	return nil
}

// setEnum stores a string slot that must be one of allowed.
func setEnum(dst *string, key string, raw json.RawMessage, allowed []string) error {
	if err := setString(dst, key, raw); err != nil {
		return err
	}
	if !slices.Contains(allowed, *dst) {
		return fmt.Errorf("%w: %s %q not allowed", ErrInvalid, key, *dst)
	}
	return nil
}

// setAmount stores a non-negative number slot.
func setAmount(dst **float64, key string, raw json.RawMessage) error {
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		return fmt.Errorf("%w: %s is not a number", ErrInvalid, key)
	}
	if f < 0 || math.IsInf(f, 0) || math.IsNaN(f) {
		return fmt.Errorf("%w: %s must be >= 0", ErrInvalid, key)
	}
	*dst = &f
	return nil
}

// setDate stores a YYYY-MM-DD slot as a UTC date.
func setDate(dst **time.Time, key string, raw json.RawMessage) error {
	var str string
	if err := json.Unmarshal(raw, &str); err != nil {
		return fmt.Errorf("%w: %s is not a string", ErrInvalid, key)
	}
	t, err := time.Parse(dateLayout, str)
	if err != nil {
		return fmt.Errorf("%w: %s %q is not YYYY-MM-DD", ErrInvalid, key, str)
	}
	*dst = &t
	return nil
}

// setDays stores an integer slot within minDays..maxDays.
func setDays(dst **int, key string, raw json.RawMessage) error {
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil || f != math.Trunc(f) {
		return fmt.Errorf("%w: %s is not an integer", ErrInvalid, key)
	}
	if f < minDays || f > maxDays {
		return fmt.Errorf("%w: %s must be %d..%d", ErrInvalid, key, minDays, maxDays)
	}
	d := int(f)
	*dst = &d
	return nil
}
