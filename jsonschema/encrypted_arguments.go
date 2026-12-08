package jsonschema

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ErrDiscardedEncryptionMarkers reports a tool schema whose `encrypted: true`
// marker normalization would drop (Rust validate_tool_input_schema).
var ErrDiscardedEncryptionMarkers = errors.New("tool schema discarded encryption markers")

// ErrEncryptedSchemaTooLarge reports an encrypted tool schema that stays over
// its byte budget after normalization. Rust refuses these rather than send a
// declaration Responses could not decrypt arguments against.
var ErrEncryptedSchemaTooLarge = errors.New("encrypted tool parameters exceed the schema budget")

// HasEncryptedArguments mirrors Rust has_encrypted_arguments: Responses only
// follows properties and items when selecting values to encrypt, so a marker
// anywhere else does not make the call encrypted.
func HasEncryptedArguments(schema map[string]any) bool {
	if encrypted, ok := schema["encrypted"].(bool); ok && encrypted {
		return true
	}
	if items, ok := schema["items"].(map[string]any); ok && HasEncryptedArguments(items) {
		return true
	}
	properties, ok := schema["properties"].(map[string]any)
	if !ok {
		return false
	}
	for _, child := range properties {
		if child, ok := child.(map[string]any); ok && HasEncryptedArguments(child) {
			return true
		}
	}
	return false
}

// preservesEncryption mirrors Rust preserves_encryption: every marker the
// original declared must still be present in the normalized schema.
func preservesEncryption(original any, normalized any) bool {
	schema, ok := original.(map[string]any)
	if !ok {
		return true
	}
	normalizedSchema, _ := normalized.(map[string]any)
	if encrypted, ok := schema["encrypted"].(bool); ok && encrypted {
		value, ok := normalizedSchema["encrypted"].(bool)
		return ok && value
	}
	for key, value := range schema {
		switch key {
		case "properties":
			properties, ok := value.(map[string]any)
			if !ok {
				continue
			}
			normalizedProperties, _ := normalizedSchema["properties"].(map[string]any)
			for name, child := range properties {
				if !preservesEncryption(child, normalizedProperties[name]) {
					return false
				}
			}
		case "items":
			child, ok := value.(map[string]any)
			if !ok {
				continue
			}
			if !preservesEncryption(child, normalizedSchema["items"]) {
				return false
			}
		}
	}
	return true
}

// NormalizeChecked mirrors Rust parse_tool_input_schema, including its
// encryption validation against the default compaction budget.
func NormalizeChecked(input map[string]any) (map[string]any, []string, error) {
	return NormalizeWithBudgetChecked(input, DefaultCompactToolSchemaBytes)
}

// NormalizeWithBudgetChecked mirrors Rust parse_external_tool_input_schema: the
// same normalization as NormalizeWithBudgetAndInferredTypes, but an encrypted
// schema that would lose a marker or stay over the budget is an error instead
// of a silent declaration, which drops the owning tool.
func NormalizeWithBudgetChecked(input map[string]any, maxBytes int) (map[string]any, []string, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultCompactToolSchemaBytes
	}
	value := cloneJSON(input)
	obj, ok := value.(map[string]any)
	if !ok {
		return subsetFilter(value).(map[string]any), nil, nil
	}
	_, inferred := sanitizeJSONSchemaWithInferredTypes(obj)
	pruneUnreachableDefinitions(obj)
	compactLargeToolSchema(obj, maxBytes)
	inferred = retainInferredTypePaths(obj, inferred)
	normalized := subsetFilter(obj).(map[string]any)
	if err := validateEncryptedSchema(input, normalized, maxBytes); err != nil {
		return nil, nil, err
	}
	return normalized, inferred, nil
}

// validateEncryptedSchema mirrors Rust validate_tool_input_schema's encryption
// checks. Only schemas that ask for encryption are held to them.
func validateEncryptedSchema(original map[string]any, normalized map[string]any, maxBytes int) error {
	if !HasEncryptedArguments(original) {
		return nil
	}
	if !preservesEncryption(original, normalized) {
		return ErrDiscardedEncryptionMarkers
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return err
	}
	if len(encoded) > maxBytes {
		return fmt.Errorf("encrypted tool parameters exceed the %d-byte schema budget: %w", maxBytes, ErrEncryptedSchemaTooLarge)
	}
	return nil
}
