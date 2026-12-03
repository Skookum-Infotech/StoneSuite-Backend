package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"stonesuite-backend/airouter"
	"stonesuite-backend/globalsearch"
)

// crmRecordTypes are the CRM record types that are not in the AI registry.
var crmRecordTypes = []string{"lead", "prospect", "customer"}

func TestRecordTypesMatchAIProviders(t *testing.T) {
	want := map[string]bool{}
	for _, p := range globalsearch.AIProviders() {
		want[p.AI.RecordType] = true
	}
	require.NotEmpty(t, want, "globalsearch.AIProviders returned nothing")
	for _, c := range crmRecordTypes {
		want[c] = true
	}
	got := map[string]bool{}
	for _, r := range airouter.RecordTypes {
		assert.False(t, got[r], "duplicate record type %s", r)
		got[r] = true
	}
	assert.Equal(t, want, got, "record_type enum drifted from globalsearch.AIProviders ∪ CRM types")
}
