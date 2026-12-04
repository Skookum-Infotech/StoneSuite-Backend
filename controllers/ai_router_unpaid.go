package controllers

import (
	"regexp"
	"strings"

	"stonesuite-backend/airouter"
)

// unpaidRe matches wording that means "money not yet paid". The router model
// has no slot for it, so it is read from the user's own words instead.
var unpaidRe = regexp.MustCompile(`(?i)\b(?:unpaid|outstanding|ow(?:e|es|ed|ing)|balances?|awaiting payment|not (?:\w+ )?paid|\w+n['’]?t (?:\w+ ){0,2}paid)\b`)

// asksUnpaid reports whether the question is limited to unpaid records. A
// follow-up that names neither the record type nor a status ("and for Acme?")
// keeps the limit of the question it continues.
func asksUnpaid(question string, prior []string, s airouter.Slots) bool {
	if saysUnpaid(question, s) {
		return true
	}
	if s.Status != "" || questionNamesModule(question, s.RecordType) {
		return false
	}
	for i := len(prior) - 1; i >= 0; i-- {
		if saysUnpaid(prior[i], s) {
			return true
		}
		if questionNamesModule(prior[i], s.RecordType) {
			return false
		}
	}
	return false
}

// saysUnpaid matches text with the party names removed, so a customer called
// "Outstanding Countertops" is not read as a filter.
func saysUnpaid(text string, s airouter.Slots) bool {
	for _, name := range []string{s.CustomerName, s.VendorName} {
		if name != "" {
			text = strings.ReplaceAll(text, name, "")
		}
	}
	return unpaidRe.MatchString(text)
}
