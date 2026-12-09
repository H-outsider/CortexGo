package tool

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
)

// schema is the parsed form of the supported JSON Schema subset. Registries
// compile each tool's schema once at registration so invocations only walk
// this tree instead of re-decoding the raw schema at every level.
type schema struct {
	Type                 string
	Required             []string
	Properties           map[string]*schema
	AdditionalProperties *bool
	Items                *schema
	Enum                 []any
}

type rawSchema struct {
	Type                 string                     `json:"type"`
	Description          string                     `json:"description"`
	Required             []string                   `json:"required"`
	Properties           map[string]json.RawMessage `json:"properties"`
	AdditionalProperties *bool                      `json:"additionalProperties"`
	Items                json.RawMessage            `json:"items"`
	Enum                 []any                      `json:"enum"`
}

var allowedSchemaKeywords = map[string]bool{
	"type": true, "description": true, "required": true, "properties": true,
	"additionalProperties": true, "items": true, "enum": true,
}

func compileSchema(raw json.RawMessage) (*schema, error) {
	if len(raw) == 0 || !json.Valid(raw) {
		return nil, fmt.Errorf("schema is empty or invalid JSON")
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, fmt.Errorf("schema must be an object: %w", err)
	}
	for key := range object {
		if !allowedSchemaKeywords[key] {
			return nil, fmt.Errorf("unsupported schema keyword %q", key)
		}
	}
	var decoded rawSchema
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("decode schema: %w", err)
	}
	compiled := &schema{
		Type:                 decoded.Type,
		Required:             decoded.Required,
		AdditionalProperties: decoded.AdditionalProperties,
		Enum:                 decoded.Enum,
	}
	if len(decoded.Properties) > 0 {
		compiled.Properties = make(map[string]*schema, len(decoded.Properties))
		for name, property := range decoded.Properties {
			child, err := compileSchema(property)
			if err != nil {
				return nil, fmt.Errorf("property %q: %w", name, err)
			}
			compiled.Properties[name] = child
		}
	}
	if len(decoded.Items) > 0 {
		items, err := compileSchema(decoded.Items)
		if err != nil {
			return nil, fmt.Errorf("items: %w", err)
		}
		compiled.Items = items
	}
	return compiled, nil
}

func validateInput(s *schema, input json.RawMessage) error {
	var value any
	if err := unmarshalValue(input, &value); err != nil {
		return err
	}
	return s.validate(value, "input")
}

func unmarshalValue(raw json.RawMessage, value *any) error {
	normalized := normalizeInput(raw)
	if !json.Valid(normalized) {
		return fmt.Errorf("input is invalid JSON")
	}
	if err := json.Unmarshal(normalized, value); err != nil {
		return fmt.Errorf("decode input: %w", err)
	}
	return nil
}

func normalizeInput(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "" {
		return json.RawMessage("{}")
	}
	return raw
}

func (s *schema) validate(value any, path string) error {
	if !schemaTypeMatches(s.Type, value) {
		return fmt.Errorf("%s must be %s", path, s.Type)
	}
	if len(s.Enum) > 0 && !enumContains(s.Enum, value) {
		return fmt.Errorf("%s must be one of the allowed enum values", path)
	}

	switch s.Type {
	case "object":
		object := value.(map[string]any)
		for _, required := range s.Required {
			if _, exists := object[required]; !exists {
				return fmt.Errorf("%s.%s is required", path, required)
			}
		}
		if s.AdditionalProperties != nil && !*s.AdditionalProperties {
			for name := range object {
				if _, defined := s.Properties[name]; !defined {
					return fmt.Errorf("%s.%s is not allowed", path, name)
				}
			}
		}
		for name, property := range s.Properties {
			propertyValue, exists := object[name]
			if !exists {
				continue
			}
			if err := property.validate(propertyValue, path+"."+name); err != nil {
				return err
			}
		}
	case "array":
		if s.Items != nil {
			for index, item := range value.([]any) {
				if err := s.Items.validate(item, path+"["+strconv.Itoa(index)+"]"); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func schemaTypeMatches(schemaType string, value any) bool {
	switch schemaType {
	case "", "any":
		return true
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "null":
		return value == nil
	case "integer":
		number, ok := value.(float64)
		// Compare against Trunc rather than an int64 round trip, which
		// overflows (and rejects) whole numbers beyond the int64 range.
		return ok && !math.IsInf(number, 0) && number == math.Trunc(number)
	case "number":
		_, ok := value.(float64)
		return ok
	default:
		return false
	}
}

func enumContains(allowed []any, value any) bool {
	for _, candidate := range allowed {
		if reflect.DeepEqual(candidate, value) {
			return true
		}
	}
	return false
}
