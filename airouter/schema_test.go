package airouter

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSchema(t *testing.T) {
	b, err := Schema(RecordTypes)
	require.NoError(t, err)
	require.True(t, json.Valid(b), "schema must be valid JSON")

	var doc outputSchema
	require.NoError(t, json.Unmarshal(b, &doc))

	assert.Equal(t, templateNames(), doc.Properties.Template.Enum)
	assert.Equal(t, []string{fieldTemplate, fieldConfidence, fieldSlots}, doc.Required)
	assert.Contains(t, string(b), "confidence")
	assert.False(t, doc.AdditionalProperties)
	assert.False(t, doc.Properties.Slots.AdditionalProperties)

	props := doc.Properties.Slots.Properties
	assert.Len(t, props, len(slotDefs))
	for _, s := range slotDefs {
		p, ok := props[s.Name]
		require.True(t, ok, "slot %s missing from schema", s.Name)
		assert.Equal(t, jsonType(s.Kind), p.Type, s.Name)
		assert.Equal(t, s.Enum, p.Enum, s.Name)
	}
}

func TestSchemaRecordTypeEnum(t *testing.T) {
	tests := []struct {
		name    string
		types   []string
		want    []string
		wantErr bool
	}{
		{"intersection in catalog order", []string{"invoice", "bogus", "quote"}, []string{"quote", "invoice"}, false},
		{"all", RecordTypes, RecordTypes, false},
		{"empty", nil, nil, true},
		{"none in catalog", []string{"bogus"}, nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, err := Schema(tc.types)
			if tc.wantErr {
				assert.ErrorIs(t, err, ErrNoRecordTypes)
				return
			}
			require.NoError(t, err)
			var doc outputSchema
			require.NoError(t, json.Unmarshal(b, &doc))
			assert.Equal(t, tc.want, doc.Properties.Slots.Properties[slotRecordType].Enum)
		})
	}
}

func TestSchemaTypesAndOptionalSlots(t *testing.T) {
	b, err := Schema(RecordTypes)
	require.NoError(t, err)
	var raw struct {
		Properties struct {
			Slots map[string]json.RawMessage `json:"slots"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(b, &raw))
	_, hasRequired := raw.Properties.Slots["required"]
	assert.False(t, hasRequired, "slot properties must all be optional")
	assert.NotContains(t, string(b), `"pattern"`)
	assert.NotContains(t, string(b), `"format"`)

	want := map[string]string{
		slotDays: jsTypeInteger, slotAmountMin: jsTypeNumber, slotAmountMax: jsTypeNumber,
		slotOverdue: jsTypeBoolean, slotDateFrom: jsTypeString, slotDateTo: jsTypeString,
	}
	var doc outputSchema
	require.NoError(t, json.Unmarshal(b, &doc))
	for slot, typ := range want {
		assert.Equal(t, typ, doc.Properties.Slots.Properties[slot].Type, slot)
	}
}

func TestTemplateSlotsAreKnown(t *testing.T) {
	for _, tmpl := range templates {
		for _, s := range tmpl.Slots {
			_, ok := slotByName(s)
			assert.True(t, ok, "template %s references unknown slot %s", tmpl.Name, s)
		}
	}
}

func TestRecordTypesUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range RecordTypes {
		assert.False(t, seen[r], "duplicate record type %s", r)
		seen[r] = true
	}
}

// TestSchemaSlotOrder guards the grammar-ordering bug: Ollama only lets the model
// emit properties in schema order, so slots must follow slotDefs, not map order.
func TestSchemaSlotOrder(t *testing.T) {
	b, err := Schema(RecordTypes)
	require.NoError(t, err)
	s := string(b)
	last := -1
	for _, d := range slotDefs {
		i := strings.Index(s, `"`+d.Name+`":{`)
		require.GreaterOrEqual(t, i, 0, d.Name)
		assert.Greater(t, i, last, "slot %s out of slotDefs order", d.Name)
		last = i
	}
}
