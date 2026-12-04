package invoice

import (
	"errors"
	"sort"
)

// ErrInvalidTransition is returned when a status change is not permitted.
var ErrInvalidTransition = errors.New("invalid invoice status transition")

// ErrVoidWithSettlement is returned when voiding an invoice that still has live
// payment or credit memo applications against it (maps to HTTP 409).
var ErrVoidWithSettlement = errors.New("cannot void an invoice with applied payments or credit memos; unapply them first")

// allowedTransitions maps a status code to the set of codes reachable from it
// (spec §7). Terminal states (PAID, VOID) map to an empty set. PART and PAID are
// deliberately no target: only a payment or credit memo application sets them
// (RecomputeBalance), so a status can never claim money that was not received.
var allowedTransitions = map[string]map[string]bool{
	"DRFT": {"PAPV": true, "VOID": true},
	"PAPV": {"APPV": true, "DRFT": true, "VOID": true},
	"APPV": {"SENT": true, "VOID": true},
	"SENT": {"ODUE": true, "VOID": true},
	"PART": {"ODUE": true, "VOID": true},
	"ODUE": {"VOID": true},
	"PAID": {},
	"VOID": {},
}

// CanTransition reports whether moving fromCode->toCode is allowed.
func CanTransition(fromCode, toCode string) bool {
	return allowedTransitions[fromCode][toCode]
}

// NextStatuses lists the codes reachable from fromCode in the static map,
// sorted -- the shape approvalchain.NextStatusCodes consumes.
func NextStatuses(fromCode string) []string {
	out := make([]string, 0, len(allowedTransitions[fromCode]))
	for code := range allowedTransitions[fromCode] {
		out = append(out, code)
	}
	sort.Strings(out)
	return out
}

// ValidateTransition returns ErrInvalidTransition when the move is not allowed.
func ValidateTransition(fromCode, toCode string) error {
	if !CanTransition(fromCode, toCode) {
		return ErrInvalidTransition
	}
	return nil
}
