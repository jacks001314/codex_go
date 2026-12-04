package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

type McpElicitationStringType string

const McpElicitationTypeString McpElicitationStringType = "string"

type McpElicitationNumberType string

const (
	McpElicitationTypeNumber  McpElicitationNumberType = "number"
	McpElicitationTypeInteger McpElicitationNumberType = "integer"
)

type McpElicitationBooleanType string

const McpElicitationTypeBoolean McpElicitationBooleanType = "boolean"

type McpElicitationObjectType string

const McpElicitationTypeObject McpElicitationObjectType = "object"

type McpElicitationArrayType string

const McpElicitationTypeArray McpElicitationArrayType = "array"

type McpElicitationStringFormat string

const (
	McpElicitationFormatEmail    McpElicitationStringFormat = "email"
	McpElicitationFormatURI      McpElicitationStringFormat = "uri"
	McpElicitationFormatDate     McpElicitationStringFormat = "date"
	McpElicitationFormatDateTime McpElicitationStringFormat = "date-time"
)

type McpElicitationConstOption struct {
	Const string `json:"const"`
	Title string `json:"title"`
}

type McpElicitationTitledEnumItems struct {
	AnyOf []McpElicitationConstOption `json:"anyOf"`
}

func (i *McpElicitationTitledEnumItems) MarshalJSON() ([]byte, error) {
	anyOf := append([]McpElicitationConstOption(nil), i.AnyOf...)
	if anyOf == nil {
		anyOf = []McpElicitationConstOption{}
	}
	return json.Marshal(struct {
		AnyOf []McpElicitationConstOption `json:"anyOf"`
	}{AnyOf: anyOf})
}

type McpElicitationUntitledEnumItems struct {
	Type McpElicitationStringType `json:"type"`
	Enum []string                 `json:"enum"`
}

func (i *McpElicitationUntitledEnumItems) MarshalJSON() ([]byte, error) {
	enum := append([]string(nil), i.Enum...)
	if enum == nil {
		enum = []string{}
	}
	itemType := i.Type
	if itemType == "" {
		itemType = McpElicitationTypeString
	}
	return json.Marshal(struct {
		Type McpElicitationStringType `json:"type"`
		Enum []string                 `json:"enum"`
	}{
		Type: itemType,
		Enum: enum,
	})
}

type McpElicitationPrimitiveSchema struct {
	Type        string                     `json:"type"`
	Title       string                     `json:"title,omitempty"`
	Description string                     `json:"description,omitempty"`
	MinLength   *uint64                    `json:"minLength,omitempty"`
	MaxLength   *uint64                    `json:"maxLength,omitempty"`
	Format      McpElicitationStringFormat `json:"format,omitempty"`
	Default     any                        `json:"default,omitempty"`
	// Minimum and Maximum stay exact JSON numbers so an integer bound above
	// 2^53 survives the round trip instead of rounding to its neighbour
	// (Rust #65600 keeps serde_json::Number here).
	Minimum     *json.Number                `json:"minimum,omitempty"`
	Maximum     *json.Number                `json:"maximum,omitempty"`
	Enum        []string                    `json:"enum,omitempty"`
	AnyOf       []McpElicitationConstOption `json:"anyOf,omitempty"`
	UniqueItems *bool                       `json:"uniqueItems,omitempty"`
	Items       any                         `json:"items,omitempty"`
}

// UnmarshalJSON keeps a numeric default exact. Rust #65600 models a number
// schema's default as a JSON number, so a large integer default such as
// 1000000000000000129 must not round to its float64 neighbour.
func (s *McpElicitationPrimitiveSchema) UnmarshalJSON(data []byte) error {
	type plain McpElicitationPrimitiveSchema
	var decoded plain
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*s = McpElicitationPrimitiveSchema(decoded)
	return nil
}

type McpElicitationStringSchema = McpElicitationPrimitiveSchema
type McpElicitationNumberSchema = McpElicitationPrimitiveSchema
type McpElicitationBooleanSchema = McpElicitationPrimitiveSchema
type McpElicitationSingleSelectEnumSchema = McpElicitationPrimitiveSchema
type McpElicitationMultiSelectEnumSchema = McpElicitationPrimitiveSchema
type McpElicitationLegacyTitledEnumSchema = McpElicitationPrimitiveSchema
type McpElicitationEnumSchema = McpElicitationPrimitiveSchema
type McpElicitationUntitledSingleSelectEnumSchema = McpElicitationPrimitiveSchema
type McpElicitationTitledSingleSelectEnumSchema = McpElicitationPrimitiveSchema
type McpElicitationUntitledMultiSelectEnumSchema = McpElicitationPrimitiveSchema
type McpElicitationTitledMultiSelectEnumSchema = McpElicitationPrimitiveSchema

type McpElicitationSchema struct {
	Schema     string                                   `json:"$schema,omitempty"`
	Type       McpElicitationObjectType                 `json:"type"`
	Properties map[string]McpElicitationPrimitiveSchema `json:"properties"`
	Required   []string                                 `json:"required,omitempty"`
}

func (s *McpElicitationSchema) MarshalJSON() ([]byte, error) {
	properties := map[string]McpElicitationPrimitiveSchema{}
	for key, value := range s.Properties {
		properties[key] = value
	}
	schemaType := s.Type
	if schemaType == "" {
		schemaType = McpElicitationTypeObject
	}
	return json.Marshal(struct {
		Schema     string                                   `json:"$schema,omitempty"`
		Type       McpElicitationObjectType                 `json:"type"`
		Properties map[string]McpElicitationPrimitiveSchema `json:"properties"`
		Required   []string                                 `json:"required,omitempty"`
	}{
		Schema:     s.Schema,
		Type:       schemaType,
		Properties: properties,
		Required:   append([]string(nil), s.Required...),
	})
}

func (s *McpElicitationSchema) Validate() error {
	if s == nil {
		return fmt.Errorf("elicitation schema is required")
	}
	if s.Type != "" && s.Type != McpElicitationTypeObject {
		return fmt.Errorf("elicitation schema type must be object")
	}
	for name, property := range s.Properties {
		name = strings.TrimSpace(name)
		if name == "" {
			return fmt.Errorf("elicitation schema property name is required")
		}
		switch property.Type {
		case "string", "number", "integer", "boolean", "array", "":
		default:
			return fmt.Errorf("unsupported elicitation property type %q", property.Type)
		}
	}
	required := map[string]bool{}
	for _, name := range s.Required {
		name = strings.TrimSpace(name)
		if name == "" {
			return fmt.Errorf("elicitation required property is empty")
		}
		if _, ok := s.Properties[name]; !ok {
			return fmt.Errorf("elicitation required property %q is not declared", name)
		}
		if required[name] {
			return fmt.Errorf("elicitation required property %q is duplicated", name)
		}
		required[name] = true
	}
	return nil
}

func (s *McpElicitationSchema) Normalize() *McpElicitationSchema {
	if s == nil {
		return nil
	}
	out := &McpElicitationSchema{
		Schema:     strings.TrimSpace(s.Schema),
		Type:       s.Type,
		Properties: map[string]McpElicitationPrimitiveSchema{},
		Required:   append([]string(nil), s.Required...),
	}
	if out.Type == "" {
		out.Type = McpElicitationTypeObject
	}
	for key, value := range s.Properties {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if value.Type == "" {
			value.Type = "string"
		}
		out.Properties[key] = value
	}
	sort.Strings(out.Required)
	return out
}
