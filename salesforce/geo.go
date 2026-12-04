package salesforce

import (
	"errors"
	"maps"
	"slices"
	"strings"
)

// An org can limit addresses to Salesforce's own country and state lists (developer
// orgs do). Those lists go by full names, which an org without them takes as well.

// The one country StoneSuite and Salesforce name differently.
const (
	localUnitedStates = "United States of America"
	sfUnitedStates    = "United States"
)

// sfCountry is Salesforce's name for a StoneSuite country.
func sfCountry(name string) string {
	if strings.EqualFold(strings.TrimSpace(name), localUnitedStates) {
		return sfUnitedStates
	}
	return name
}

// localCountry is StoneSuite's name for a Salesforce country.
func localCountry(name string) string {
	if strings.EqualFold(strings.TrimSpace(name), sfUnitedStates) {
		return localUnitedStates
	}
	return name
}

// codeFieldIntegrity is how Salesforce refuses a country or state that is not listed.
const codeFieldIntegrity = "FIELD_INTEGRITY_EXCEPTION"

// geoPrefix starts the address field names of each object.
var geoPrefix = map[string]string{ObjectLead: "", ObjectAccount: "Billing", ObjectContact: "Mailing"}

// withoutRefusedPlace returns body with the state or country the org does not list
// made blank, and which one that was. ok is false when err is about something else.
func withoutRefusedPlace(objectType string, body map[string]any, err error) (next map[string]any, place string, ok bool) {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != codeFieldIntegrity {
		return nil, "", false
	}
	state, country := geoPrefix[objectType]+fState, geoPrefix[objectType]+fCountry
	cleared := func(field string) bool {
		v, sent := body[field]
		return sent && v == nil
	}
	next = maps.Clone(body)
	switch {
	case slices.ContainsFunc(apiErr.Fields, func(f string) bool { return strings.HasPrefix(f, country) }) && !cleared(country):
		// A state means nothing without its country.
		next[country], next[state] = nil, nil
		return next, fCountry, true
	case slices.ContainsFunc(apiErr.Fields, func(f string) bool { return strings.HasPrefix(f, state) }) && !cleared(state):
		next[state] = nil
		return next, fState, true
	}
	return nil, "", false
}

// writePlaced runs write, again without the state or country when the org does not list
// it: the rest of the record still goes through. leftOut names what was left out.
func writePlaced(objectType string, body map[string]any, write func(map[string]any) error) (leftOut []string, err error) {
	for {
		err = write(body)
		next, place, ok := withoutRefusedPlace(objectType, body, err)
		if !ok {
			return leftOut, err
		}
		body, leftOut = next, append(leftOut, place)
	}
}
