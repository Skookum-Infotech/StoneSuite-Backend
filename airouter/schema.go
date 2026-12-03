package airouter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// JSON schema type names.
const (
	jsTypeObject  = "object"
	jsTypeString  = "string"
	jsTypeNumber  = "number"
	jsTypeInteger = "integer"
	jsTypeBoolean = "boolean"
)

// Output field names the model must emit.
const (
	fieldTemplate   = "template"
	fieldConfidence = "confidence"
	fieldSlots      = "slots"
)

// ErrNoRecordTypes is returned by Schema when no allowed record type is in the catalog.
var ErrNoRecordTypes = errors.New("airouter: no allowed record types")

// schemaProp is one JSON-schema property.
type schemaProp struct {
	Type        string   `json:"type"`
	Enum        []string `json:"enum,omitempty"`
	Description string   `json:"description,omitempty"`
}

// slotsSchema is the JSON schema of the slots object; every property is optional.
type slotsSchema struct {
	Type                 string                `json:"type"`
	Properties           map[string]schemaProp `json:"properties"`
	AdditionalProperties bool                  `json:"additionalProperties"`
}

// MarshalJSON writes the slot properties in slotDefs order. Ollama compiles the
// schema into a grammar that only lets the model emit properties in schema
// order, so the default (alphabetical, from the map) order made every slot
// sorted before the model's first choice unreachable: after "record_type" only
// "status" and "vendor_name" were left.
func (s slotsSchema) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`{"type":`)
	typ, err := json.Marshal(s.Type)
	if err != nil {
		return nil, fmt.Errorf("marshal slots type: %w", err)
	}
	b.Write(typ)
	b.WriteString(`,"properties":{`)
	first := true
	for _, d := range slotDefs {
		p, ok := s.Properties[d.Name]
		if !ok {
			continue
		}
		pb, err := json.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("marshal slot %s: %w", d.Name, err)
		}
		if !first {
			b.WriteByte(',')
		}
		first = false
		fmt.Fprintf(&b, "%q:", d.Name)
		b.Write(pb)
	}
	fmt.Fprintf(&b, `},"additionalProperties":%t}`, s.AdditionalProperties)
	return b.Bytes(), nil
}

// outputProps are the top-level properties of the output schema.
type outputProps struct {
	Template   schemaProp  `json:"template"`
	Confidence schemaProp  `json:"confidence"`
	Slots      slotsSchema `json:"slots"`
}

// outputSchema is the JSON schema handed to Ollama as the response format.
type outputSchema struct {
	Type                 string      `json:"type"`
	Properties           outputProps `json:"properties"`
	Required             []string    `json:"required"`
	AdditionalProperties bool        `json:"additionalProperties"`
}

// jsonType maps a slot kind to its JSON-schema type.
func jsonType(k slotKind) string {
	switch k {
	case kindNumber:
		return jsTypeNumber
	case kindInteger:
		return jsTypeInteger
	case kindBool:
		return jsTypeBoolean
	default:
		return jsTypeString
	}
}

// allowedRecordTypes returns types ∩ catalog in catalog order.
func allowedRecordTypes(types []string) []string {
	out := make([]string, 0, len(types))
	for _, rt := range RecordTypes {
		if slices.Contains(types, rt) {
			out = append(out, rt)
		}
	}
	return out
}

// buildSchemaDoc builds the typed output schema; the record_type enum is limited to allowed.
func buildSchemaDoc(allowed []string) outputSchema {
	props := make(map[string]schemaProp, len(slotDefs))
	for _, s := range slotDefs {
		p := schemaProp{Type: jsonType(s.Kind), Enum: s.Enum}
		if s.Name == slotRecordType {
			p.Enum = allowed
		}
		if s.Kind == kindDate {
			p.Description = "date as YYYY-MM-DD"
		}
		props[s.Name] = p
	}
	return outputSchema{
		Type: jsTypeObject,
		Properties: outputProps{
			Template:   schemaProp{Type: jsTypeString, Enum: templateNames()},
			Confidence: schemaProp{Type: jsTypeNumber},
			Slots:      slotsSchema{Type: jsTypeObject, Properties: props, AdditionalProperties: false},
		},
		Required:             []string{fieldTemplate, fieldConfidence, fieldSlots},
		AdditionalProperties: false,
	}
}

// Schema returns the output JSON schema for Ollama's format field, with record_type limited to types ∩ catalog.
func Schema(types []string) ([]byte, error) {
	allowed := allowedRecordTypes(types)
	if len(allowed) == 0 {
		return nil, ErrNoRecordTypes
	}
	b, err := json.Marshal(buildSchemaDoc(allowed))
	if err != nil {
		return nil, fmt.Errorf("marshal output schema: %w", err)
	}
	return b, nil
}
