// Package jsonschema mirrors the Rust Codex tool-input-schema policy
// (codex-rs/tools/src/json_schema.rs): sanitize badly-formed JSON Schema for
// the Responses API, prune unreachable definition tables, drop fields outside
// the supported subset, and compact oversized schemas.
//
// The normalization is the single source of truth for the model-visible tool
// parameters of imported (MCP / dynamic / agent-plugin) tools; the Rust
// fixtures under tools/tests/fixtures/json_schema_policy pin its behavior
// (see parity/tool_schema_policy_test.go).
package jsonschema

import (
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

var definitionTableKeys = []string{"$defs", "definitions"}

// schemaChildKeys are the composition/array keywords that carry nested
// schemas during traversal (mirrors Rust SCHEMA_CHILD_KEYS).
var schemaChildKeys = []string{"items", "anyOf", "oneOf", "allOf"}

var compositionSchemaKeys = []string{"anyOf", "oneOf", "allOf"}

// jsonSchemaSubsetKeys is the serde field surface of Rust's JsonSchema struct:
// every other key (pattern, format, title, default, minimum, ...) is dropped
// when a tool schema is deserialized into the subset.
var jsonSchemaSubsetKeys = map[string]bool{
	"$ref":                 true,
	"type":                 true,
	"description":          true,
	"encrypted":            true,
	"enum":                 true,
	"items":                true,
	"minItems":             true,
	"properties":           true,
	"required":             true,
	"additionalProperties": true,
	"anyOf":                true,
	"oneOf":                true,
	"allOf":                true,
	"$defs":                true,
	"definitions":          true,
}

// CodeModeSchemaHint preserves provider-only constraints that the Responses
// schema subset drops. Rust keeps the same information on JsonSchema after
// normalization so Code Mode input signatures can show numeric bounds.
type CodeModeSchemaHint struct {
	Path         string
	InferredType bool
	Minimum      string
	Maximum      string
}

// NumericBoundText renders a decoded JSON number for a Code Mode input
// annotation. It reports false for values that are not JSON numbers.
func NumericBoundText(value any) (string, bool) {
	switch typed := value.(type) {
	case json.Number:
		if _, err := typed.Float64(); err == nil {
			return typed.String(), true
		}
	case float64:
		return strconv.FormatFloat(typed, 'g', -1, 64), true
	case float32:
		return strconv.FormatFloat(float64(typed), 'g', -1, 32), true
	case int:
		return strconv.Itoa(typed), true
	case int8:
		return strconv.FormatInt(int64(typed), 10), true
	case int16:
		return strconv.FormatInt(int64(typed), 10), true
	case int32:
		return strconv.FormatInt(int64(typed), 10), true
	case int64:
		return strconv.FormatInt(typed, 10), true
	case uint:
		return strconv.FormatUint(uint64(typed), 10), true
	case uint8:
		return strconv.FormatUint(uint64(typed), 10), true
	case uint16:
		return strconv.FormatUint(uint64(typed), 10), true
	case uint32:
		return strconv.FormatUint(uint64(typed), 10), true
	case uint64:
		return strconv.FormatUint(typed, 10), true
	}
	return "", false
}

const (
	DefaultCompactToolSchemaBytes = 5_000
	maxCompactToolSchemaDepth     = 3
)

// SubsetSchema validates a caller-supplied JSON Schema document against the
// supported subset by mirroring serde deserializing it into Rust's `JsonSchema`:
// keys outside the subset are dropped, known keys must carry the shapes the
// typed subset declares, and a malformed known key reports ok=false (Rust's
// "schema uses unsupported JSON Schema structures"). The input is not mutated.
func SubsetSchema(value any) (map[string]any, bool) {
	object, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	out := make(map[string]any, len(object))
	for key, raw := range object {
		if !jsonSchemaSubsetKeys[key] {
			// serde ignores unknown fields, so the typed round trip drops them.
			continue
		}
		normalized, ok := subsetSchemaField(key, raw)
		if !ok {
			return nil, false
		}
		out[key] = normalized
	}
	return out, true
}

func subsetSchemaField(key string, raw any) (any, bool) {
	switch key {
	case "$ref":
		_, ok := raw.(string)
		return raw, ok
	case "type":
		switch typed := raw.(type) {
		case string:
			return typed, validPrimitiveType(typed)
		case []any:
			out := make([]any, 0, len(typed))
			for _, entry := range typed {
				name, ok := entry.(string)
				if !ok || !validPrimitiveType(name) {
					return nil, false
				}
				out = append(out, name)
			}
			return out, true
		default:
			return nil, false
		}
	case "description":
		_, ok := raw.(string)
		return raw, ok
	case "encrypted":
		_, ok := raw.(bool)
		return raw, ok
	case "enum":
		_, ok := raw.([]any)
		return raw, ok
	case "items":
		return SubsetSchema(raw)
	case "minItems":
		value, ok := numericSchemaValue(raw)
		if !ok || value < 0 || value != float64(int64(value)) {
			return nil, false
		}
		return value, true
	case "properties", "$defs", "definitions":
		table, ok := raw.(map[string]any)
		if !ok {
			return nil, false
		}
		out := make(map[string]any, len(table))
		for name, child := range table {
			normalized, ok := SubsetSchema(child)
			if !ok {
				return nil, false
			}
			out[name] = normalized
		}
		return out, true
	case "required":
		entries, ok := raw.([]any)
		if !ok {
			return nil, false
		}
		out := make([]any, 0, len(entries))
		for _, entry := range entries {
			name, ok := entry.(string)
			if !ok {
				return nil, false
			}
			out = append(out, name)
		}
		return out, true
	case "additionalProperties":
		if _, ok := raw.(bool); ok {
			return raw, true
		}
		return SubsetSchema(raw)
	case "anyOf", "oneOf", "allOf":
		entries, ok := raw.([]any)
		if !ok {
			return nil, false
		}
		out := make([]any, 0, len(entries))
		for _, entry := range entries {
			normalized, ok := SubsetSchema(entry)
			if !ok {
				return nil, false
			}
			out = append(out, normalized)
		}
		return out, true
	}
	return raw, true
}

func numericSchemaValue(raw any) (float64, bool) {
	switch typed := raw.(type) {
	case float64:
		return typed, true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case uint64:
		return float64(typed), true
	case json.Number:
		value, err := typed.Float64()
		return value, err == nil
	}
	return 0, false
}

// Normalize mirrors Rust parse_tool_input_schema: sanitize, prune unreachable
// definitions, compact oversized schemas, then drop non-subset fields. The
// input is not mutated.
func Normalize(input map[string]any) map[string]any {
	return NormalizeWithBudget(input, DefaultCompactToolSchemaBytes)
}

// NormalizeWithBudget mirrors Normalize with an explicit best-effort
// compaction threshold (Rust #47936
// `tool_input_schema_max_bytes`). A non-positive budget keeps the default.
func NormalizeWithBudget(input map[string]any, maxBytes int) map[string]any {
	schema, _ := NormalizeWithBudgetAndInferredTypes(input, maxBytes)
	return schema
}

// NormalizeWithBudgetAndInferredTypes also reports the JSON pointers whose
// `type` the policy inferred for Responses compatibility, which Code Mode omits
// from a composed signature (Rust #65597). Paths dropped by compaction are
// filtered out, so every pointer addresses a node of the returned schema.
func NormalizeWithBudgetAndInferredTypes(input map[string]any, maxBytes int) (map[string]any, []string) {
	schema, inferred, _ := NormalizeWithBudgetAndCodeModeHints(input, maxBytes)
	return schema, inferred
}

// NormalizeWithBudgetAndCodeModeHints also returns the constraints removed
// from the normalized Responses schema but needed by Code Mode input
// signatures. Paths dropped by compaction are filtered out.
func NormalizeWithBudgetAndCodeModeHints(input map[string]any, maxBytes int) (map[string]any, []string, []CodeModeSchemaHint) {
	schema, inferred, hints, _ := normalizeWithBudgetAndCodeModeHints(input, maxBytes, false)
	return schema, inferred, hints
}

func normalizeWithBudgetAndCodeModeHints(input map[string]any, maxBytes int, checked bool) (map[string]any, []string, []CodeModeSchemaHint, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultCompactToolSchemaBytes
	}
	value := cloneJSON(input)
	obj, ok := value.(map[string]any)
	if !ok {
		return subsetFilter(value).(map[string]any), nil, nil, nil
	}
	_, inferred := sanitizeJSONSchemaWithInferredTypes(obj)
	hints := collectCodeModeSchemaHints(obj, inferred)
	pruneUnreachableDefinitions(obj)
	compactLargeToolSchema(obj, maxBytes)
	inferred = retainInferredTypePaths(obj, inferred)
	hints = retainCodeModeSchemaHints(obj, hints)
	normalized := subsetFilter(obj).(map[string]any)
	if checked {
		if err := validateEncryptedSchema(input, normalized, maxBytes); err != nil {
			return nil, nil, nil, err
		}
	}
	return normalized, inferred, hints, nil
}

// retainInferredTypePaths keeps the pointers that still address a schema
// carrying a string `type`, mirroring Rust's post-compaction retain.
func retainInferredTypePaths(schema map[string]any, pointers []string) []string {
	if len(pointers) == 0 {
		return nil
	}
	retained := make([]string, 0, len(pointers))
	for _, pointer := range pointers {
		node, ok := schemaPointer(schema, pointer)
		if !ok {
			continue
		}
		if object, ok := node.(map[string]any); ok {
			if _, ok := object["type"].(string); ok {
				retained = append(retained, pointer)
			}
		}
	}
	// Rust stores the pointers in a tree map, so sort them here as well and keep
	// the report deterministic.
	sort.Strings(retained)
	return retained
}

// collectCodeModeSchemaHints records inferred types and numeric bounds before
// subsetFilter drops minimum/maximum. Paths use the same JSON pointer form as
// inferred type paths so both reports retain their ordering semantics.
func collectCodeModeSchemaHints(schema map[string]any, inferredPaths []string) []CodeModeSchemaHint {
	inferred := make(map[string]bool, len(inferredPaths))
	for _, pointer := range inferredPaths {
		inferred[pointer] = true
	}
	hints := make([]CodeModeSchemaHint, 0, len(inferredPaths))
	collectCodeModeSchemaHintsAt(schema, "", inferred, &hints)
	sort.Slice(hints, func(i, j int) bool {
		return hints[i].Path < hints[j].Path
	})
	return hints
}

func collectCodeModeSchemaHintsAt(value any, pointer string, inferred map[string]bool, hints *[]CodeModeSchemaHint) {
	switch typed := value.(type) {
	case []any:
		for index, child := range typed {
			collectCodeModeSchemaHintsAt(child, pointer+"/"+strconv.Itoa(index), inferred, hints)
		}
	case map[string]any:
		minimum, hasMinimum := NumericBoundText(typed["minimum"])
		maximum, hasMaximum := NumericBoundText(typed["maximum"])
		// sanitize returns before recording a local hint when a ref or
		// composition has no explicit type, so require the sanitized node to
		// carry a type before preserving its bounds.
		_, hasType := typed["type"]
		if hasType && (inferred[pointer] || hasMinimum || hasMaximum) {
			*hints = append(*hints, CodeModeSchemaHint{
				Path:         pointer,
				InferredType: inferred[pointer],
				Minimum:      minimum,
				Maximum:      maximum,
			})
		}
		if properties, ok := typed["properties"].(map[string]any); ok {
			for name, child := range properties {
				collectCodeModeSchemaHintsAt(child, pointer+"/properties/"+escapeSchemaPointerToken(name), inferred, hints)
			}
		}
		for _, key := range append(append([]string(nil), schemaChildKeys...), "prefixItems") {
			if child, ok := typed[key]; ok {
				collectCodeModeSchemaHintsAt(child, pointer+"/"+key, inferred, hints)
			}
		}
		if additional, ok := typed["additionalProperties"]; ok {
			if _, isBoolean := additional.(bool); !isBoolean {
				collectCodeModeSchemaHintsAt(additional, pointer+"/additionalProperties", inferred, hints)
			}
		}
		for _, table := range definitionTableKeys {
			definitions, ok := typed[table].(map[string]any)
			if !ok {
				continue
			}
			for name, child := range definitions {
				collectCodeModeSchemaHintsAt(child, pointer+"/"+table+"/"+escapeSchemaPointerToken(name), inferred, hints)
			}
		}
	}
}

func retainCodeModeSchemaHints(schema map[string]any, hints []CodeModeSchemaHint) []CodeModeSchemaHint {
	if len(hints) == 0 {
		return nil
	}
	retained := make([]CodeModeSchemaHint, 0, len(hints))
	for _, hint := range hints {
		node, ok := schemaPointer(schema, hint.Path)
		if !ok {
			continue
		}
		if object, ok := node.(map[string]any); ok && len(object) > 0 {
			retained = append(retained, hint)
		}
	}
	return retained
}

// schemaPointer resolves a JSON pointer against a decoded schema value.
func schemaPointer(root any, pointer string) (any, bool) {
	if pointer == "" {
		return root, true
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, false
	}
	current := root
	for _, rawSegment := range strings.Split(pointer[1:], "/") {
		segment := strings.ReplaceAll(strings.ReplaceAll(rawSegment, "~1", "/"), "~0", "~")
		switch container := current.(type) {
		case map[string]any:
			next, exists := container[segment]
			if !exists {
				return nil, false
			}
			current = next
		case []any:
			position, err := strconv.Atoi(segment)
			if err != nil || position < 0 || position >= len(container) {
				return nil, false
			}
			current = container[position]
		default:
			return nil, false
		}
	}
	return current, true
}

// sanitizeJSONSchema mirrors Rust sanitize_json_schema: coerce boolean
// schemas, recurse into schema children and definition tables, rewrite const
// to enum, infer missing types, and default object/array children. Maps are
// mutated in place; other values are returned as their replacement.
func sanitizeJSONSchema(value any) any {
	sanitized, _ := sanitizeJSONSchemaWithInferredTypes(value)
	return sanitized
}

// sanitizeJSONSchemaWithInferredTypes also returns the JSON pointers (relative
// to the sanitized value) where a missing `type` was inferred, which is what
// Rust #65597 keeps in `inferred_type_paths`.
func sanitizeJSONSchemaWithInferredTypes(value any) (any, []string) {
	switch v := value.(type) {
	case bool:
		// JSON Schema boolean form: true/false. Coerce to an accept-all string
		// because the baseline enum model cannot represent boolean schemas.
		return map[string]any{"type": "string"}, nil
	case []any:
		out := make([]any, len(v))
		var inferred []string
		for i, item := range v {
			sanitized, paths := sanitizeJSONSchemaWithInferredTypes(item)
			out[i] = sanitized
			inferred = appendPrefixedSchemaPaths(inferred, "/"+strconv.Itoa(i), paths)
		}
		return out, inferred
	case map[string]any:
		return v, sanitizeSchemaMapWithInferredTypes(v)
	default:
		return value, nil
	}
}

// appendPrefixedSchemaPaths prefixes every child pointer with the parent
// segment Rust's push_front builds.
func appendPrefixedSchemaPaths(inferred []string, prefix string, children []string) []string {
	for _, child := range children {
		inferred = append(inferred, prefix+child)
	}
	return inferred
}

// escapeSchemaPointerToken escapes one JSON pointer reference token.
func escapeSchemaPointerToken(token string) string {
	return strings.ReplaceAll(strings.ReplaceAll(token, "~", "~0"), "/", "~1")
}

func sanitizeSchemaMapWithInferredTypes(m map[string]any) []string {
	var inferred []string
	if props, ok := m["properties"].(map[string]any); ok {
		for key, value := range props {
			sanitized, paths := sanitizeJSONSchemaWithInferredTypes(value)
			props[key] = sanitized
			inferred = appendPrefixedSchemaPaths(inferred, "/properties/"+escapeSchemaPointerToken(key), paths)
		}
	}
	for _, key := range []string{"items", "prefixItems"} {
		if value, ok := m[key]; ok {
			sanitized, paths := sanitizeJSONSchemaWithInferredTypes(value)
			m[key] = sanitized
			inferred = appendPrefixedSchemaPaths(inferred, "/"+key, paths)
		}
	}
	if additional, ok := m["additionalProperties"]; ok {
		if _, isBool := additional.(bool); !isBool {
			sanitized, paths := sanitizeJSONSchemaWithInferredTypes(additional)
			m["additionalProperties"] = sanitized
			inferred = appendPrefixedSchemaPaths(inferred, "/additionalProperties", paths)
		}
	}
	for _, key := range compositionSchemaKeys {
		if value, ok := m[key]; ok {
			sanitized, paths := sanitizeJSONSchemaWithInferredTypes(value)
			m[key] = sanitized
			inferred = appendPrefixedSchemaPaths(inferred, "/"+key, paths)
		}
	}
	for _, table := range definitionTableKeys {
		definitions, ok := m[table].(map[string]any)
		if !ok {
			if _, exists := m[table]; exists {
				delete(m, table)
			}
			continue
		}
		for name, value := range definitions {
			sanitized, paths := sanitizeJSONSchemaWithInferredTypes(value)
			definitions[name] = sanitized
			inferred = appendPrefixedSchemaPaths(inferred, "/"+table+"/"+escapeSchemaPointerToken(name), paths)
		}
	}

	if constValue, ok := m["const"]; ok {
		delete(m, "const")
		m["enum"] = []any{constValue}
	}

	schemaTypes := normalizedSchemaTypes(m)
	if len(schemaTypes) == 0 {
		if hasRefOrComposition(m) {
			return inferred
		}
		switch {
		case hasAny(m, "properties", "required", "additionalProperties"):
			schemaTypes = []string{"object"}
		case hasAny(m, "items", "prefixItems"):
			schemaTypes = []string{"array"}
		case hasAny(m, "enum", "format"):
			schemaTypes = []string{"string"}
		case hasAny(m, "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf"):
			schemaTypes = []string{"number"}
		default:
			// Keep an encryption marker: Responses still needs it to decrypt this
			// argument even when the unsupported node around it is dropped.
			encryptedMarker := m["encrypted"] == true
			clear(m)
			if encryptedMarker {
				m["encrypted"] = true
			}
			return inferred
		}
		inferred = append(inferred, "")
	}
	writeSchemaTypes(m, schemaTypes)
	ensureDefaultChildrenForSchemaTypes(m, schemaTypes)
	return inferred
}

func normalizedSchemaTypes(m map[string]any) []string {
	schemaType, ok := m["type"]
	if !ok {
		return nil
	}
	switch t := schemaType.(type) {
	case string:
		if valid := validPrimitiveType(t); valid {
			return []string{t}
		}
		return nil
	case []any:
		var out []string
		for _, item := range t {
			if s, ok := item.(string); ok && validPrimitiveType(s) {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func validPrimitiveType(name string) bool {
	switch name {
	case "string", "number", "boolean", "integer", "object", "array", "null":
		return true
	default:
		return false
	}
}

func writeSchemaTypes(m map[string]any, types []string) {
	switch len(types) {
	case 0:
		delete(m, "type")
	case 1:
		m["type"] = types[0]
	default:
		values := make([]any, 0, len(types))
		for _, t := range types {
			values = append(values, t)
		}
		m["type"] = values
	}
}

func ensureDefaultChildrenForSchemaTypes(m map[string]any, types []string) {
	if containsString(types, "object") {
		if _, ok := m["properties"]; !ok {
			m["properties"] = map[string]any{}
		}
	}
	if containsString(types, "array") {
		if _, ok := m["items"]; !ok {
			m["items"] = map[string]any{"type": "string"}
		}
	}
}

func hasRefOrComposition(m map[string]any) bool {
	if _, ok := m["$ref"]; ok {
		return true
	}
	for _, key := range compositionSchemaKeys {
		if _, ok := m[key]; ok {
			return true
		}
	}
	return false
}

func hasAny(m map[string]any, keys ...string) bool {
	for _, key := range keys {
		if _, ok := m[key]; ok {
			return true
		}
	}
	return false
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

// definitionPointer identifies one entry in a $defs/definitions table
// (mirrors Rust DefinitionPointer).
type definitionPointer struct {
	table string
	name  string
}

// pruneUnreachableDefinitions removes definition-table entries that are not
// reachable from the schema root through $ref, following refs transitively.
func pruneUnreachableDefinitions(root map[string]any) {
	reachable := collectReachableDefinitions(root)
	for _, table := range definitionTableKeys {
		definitions, ok := root[table].(map[string]any)
		if !ok {
			continue
		}
		for name := range definitions {
			if !reachable[definitionPointer{table: table, name: name}] {
				delete(definitions, name)
			}
		}
		if len(definitions) == 0 {
			delete(root, table)
		}
	}
}

func collectReachableDefinitions(root map[string]any) map[definitionPointer]bool {
	reachable := map[definitionPointer]bool{}
	var pending []definitionPointer

	collectRefsOutsideDefinitions(root, &pending)
	for len(pending) > 0 {
		pointer := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if reachable[pointer] {
			continue
		}
		reachable[pointer] = true
		if definition := definitionForPointer(root, pointer); definition != nil {
			collectRefs(definition, &pending)
		}
	}
	return reachable
}

// collectRefsOutsideDefinitions mirrors Rust collect_refs_outside_definitions:
// traverse schema children (skipping definition tables) collecting local refs.
func collectRefsOutsideDefinitions(value any, refs *[]definitionPointer) {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			collectRefsOutsideDefinitions(item, refs)
		}
	case map[string]any:
		collectRefFromMap(v, refs)
		forEachSchemaChild(v, func(child any) {
			collectRefsOutsideDefinitions(child, refs)
		})
	}
}

// collectRefs mirrors Rust collect_refs: full traversal (including inside
// nested definition tables) used for definitions.
func collectRefs(value any, refs *[]definitionPointer) {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			collectRefs(item, refs)
		}
	case map[string]any:
		collectRefFromMap(v, refs)
		for _, child := range v {
			collectRefs(child, refs)
		}
	}
}

func collectRefFromMap(m map[string]any, refs *[]definitionPointer) {
	if ref, ok := m["$ref"].(string); ok {
		if pointer, ok := parseLocalDefinitionRef(ref); ok {
			*refs = append(*refs, pointer)
		}
	}
}

// forEachSchemaChild mirrors Rust for_each_schema_child with
// DefinitionTraversal::Skip: properties values, items, anyOf/oneOf/allOf and
// non-boolean additionalProperties.
func forEachSchemaChild(m map[string]any, visitor func(any)) {
	if props, ok := m["properties"].(map[string]any); ok {
		for _, value := range props {
			visitor(value)
		}
	}
	for _, key := range schemaChildKeys {
		if value, ok := m[key]; ok {
			visitor(value)
		}
	}
	if additional, ok := m["additionalProperties"]; ok {
		if _, isBool := additional.(bool); !isBool {
			visitor(additional)
		}
	}
}

func definitionForPointer(root map[string]any, pointer definitionPointer) any {
	definitions, ok := root[pointer.table].(map[string]any)
	if !ok {
		return nil
	}
	return definitions[pointer.name]
}

// parseLocalDefinitionRef mirrors Rust parse_local_definition_ref: decode the
// fragment, split the JSON pointer, and take the first table token plus the
// next token as the definition name (deeper refs keep the parent reachable).
func parseLocalDefinitionRef(schemaRef string) (definitionPointer, bool) {
	if !strings.HasPrefix(schemaRef, "#") {
		return definitionPointer{}, false
	}
	fragment := strings.TrimPrefix(schemaRef, "#")
	decoded, err := url.PathUnescape(fragment)
	if err != nil {
		return definitionPointer{}, false
	}
	tokens := splitJSONPointer(decoded)
	if len(tokens) < 2 {
		return definitionPointer{}, false
	}
	table := ""
	for _, candidate := range definitionTableKeys {
		if tokens[0] == candidate {
			table = candidate
			break
		}
	}
	if table == "" {
		return definitionPointer{}, false
	}
	return definitionPointer{table: table, name: tokens[1]}, true
}

func splitJSONPointer(pointer string) []string {
	pointer = strings.TrimPrefix(pointer, "/")
	if pointer == "" {
		return nil
	}
	raw := strings.Split(pointer, "/")
	out := make([]string, 0, len(raw))
	for _, token := range raw {
		token = strings.ReplaceAll(token, "~1", "/")
		token = strings.ReplaceAll(token, "~0", "~")
		out = append(out, token)
	}
	return out
}

// subsetFilter keeps only the JsonSchema subset keys, recursively. The result
// is a plain map[string]any ready for JSON serialization.
func subsetFilter(value any) any {
	switch v := value.(type) {
	case []any:
		out := make([]any, 0, len(v))
		for _, item := range v {
			out = append(out, subsetFilter(item))
		}
		return out
	case map[string]any:
		out := map[string]any{}
		for key, item := range v {
			if !jsonSchemaSubsetKeys[key] {
				continue
			}
			switch key {
			case "properties", "$defs", "definitions":
				// Name -> schema maps: every name is preserved; only the
				// schema values are subset-filtered.
				if names, ok := item.(map[string]any); ok {
					filtered := make(map[string]any, len(names))
					for name, schema := range names {
						filtered[name] = subsetFilter(schema)
					}
					out[key] = filtered
					continue
				}
				out[key] = subsetFilter(item)
			case "enum":
				// Raw JSON values, not schemas.
				out[key] = item
			default:
				out[key] = subsetFilter(item)
			}
		}
		return out
	default:
		return value
	}
}

// compactLargeToolSchema mirrors Rust compact_large_tool_schema: apply
// increasingly lossy passes while the normalized schema exceeds the budget.
func compactLargeToolSchema(value map[string]any, maxBytes int) {
	if compactSchemaFitsBudget(value, maxBytes) {
		return
	}
	passes := []func(map[string]any){
		stripSchemaDescriptions,
		dropSchemaDefinitions,
		collapseDeepSchemaObjectsFromRoot,
		pruneSchemaCompositions,
	}
	for _, pass := range passes {
		if compactSchemaFitsBudget(value, maxBytes) {
			break
		}
		pass(value)
	}
}

func compactSchemaFitsBudget(value map[string]any, maxBytes int) bool {
	return compactNormalizedSchemaLen(value) <= maxBytes
}

// compactNormalizedSchemaLen mirrors Rust compact_normalized_schema_len: the
// byte length of the subset-normalized JSON.
func compactNormalizedSchemaLen(value map[string]any) int {
	normalized := subsetFilter(value)
	return approximateJSONLen(normalized)
}

// approximateJSONLen returns the compact JSON byte length without allocation
// churn; it is equivalent to len(json.Marshal(v)) for the values produced by
// subsetFilter.
func approximateJSONLen(value any) int {
	switch v := value.(type) {
	case nil:
		return 4 // null
	case bool:
		if v {
			return 4
		}
		return 5
	case string:
		return 2 + escapedLen(v)
	case float64:
		return len(formatFloat(v))
	case []any:
		total := 2 // []
		for i, item := range v {
			if i > 0 {
				total++
			}
			total += approximateJSONLen(item)
		}
		return total
	case map[string]any:
		total := 2 // {}
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for i, key := range keys {
			if i > 0 {
				total++
			}
			total += 2 + escapedLen(key) + 1 // "key":
			total += approximateJSONLen(v[key])
		}
		return total
	default:
		return 0
	}
}

func escapedLen(s string) int {
	total := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"', '\\':
			total += 2
		case '\n':
			total += 2
		case '\r', '\t':
			total += 2
		default:
			total++
		}
	}
	return total
}

func formatFloat(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

func stripSchemaDescriptions(value map[string]any) {
	delete(value, "description")
	forEachSchemaChildIncludingDefs(value, func(child any) {
		if m, ok := child.(map[string]any); ok {
			stripSchemaDescriptions(m)
		}
	})
}

func dropSchemaDefinitions(value map[string]any) {
	rewriteDefinitionRefsToEmptySchemas(value)
	for _, table := range definitionTableKeys {
		delete(value, table)
	}
}

func rewriteDefinitionRefsToEmptySchemas(value any) {
	switch v := value.(type) {
	case []any:
		for i := range v {
			rewriteDefinitionRefsToEmptySchemas(v[i])
		}
	case map[string]any:
		if ref, ok := v["$ref"].(string); ok {
			if _, local := parseLocalDefinitionRef(ref); local {
				for key := range v {
					delete(v, key)
				}
				return
			}
		}
		forEachSchemaChild(v, func(child any) {
			rewriteDefinitionRefsToEmptySchemas(child)
		})
	}
}

func collapseDeepSchemaObjectsFromRoot(value map[string]any) {
	collapseDeepSchemaObjects(value, 0)
}

func collapseDeepSchemaObjects(value any, depth int) {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			collapseDeepSchemaObjects(item, depth)
		}
	case map[string]any:
		if depth >= maxCompactToolSchemaDepth && isComplexSchemaObject(v) {
			clear(v)
			return
		}
		forEachSchemaChild(v, func(child any) {
			collapseDeepSchemaObjects(child, depth+1)
		})
	}
}

func pruneSchemaCompositions(value map[string]any) {
	pruneSchemaCompositionsValue(value)
}

func pruneSchemaCompositionsValue(value any) {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			pruneSchemaCompositionsValue(item)
		}
	case map[string]any:
		if hasCompositionKeyword(v) {
			clear(v)
			return
		}
		forEachSchemaChild(v, func(child any) {
			pruneSchemaCompositionsValue(child)
		})
	}
}

func isComplexSchemaObject(m map[string]any) bool {
	for _, key := range schemaChildKeys {
		if _, ok := m[key]; ok {
			return true
		}
	}
	return hasAny(m, "properties", "additionalProperties", "$ref")
}

func hasCompositionKeyword(m map[string]any) bool {
	for _, key := range compositionSchemaKeys {
		if _, ok := m[key]; ok {
			return true
		}
	}
	return false
}

// forEachSchemaChildIncludingDefs is the DefinitionTraversal::Include variant
// used by strip_schema_descriptions.
func forEachSchemaChildIncludingDefs(m map[string]any, visitor func(any)) {
	forEachSchemaChild(m, visitor)
	for _, table := range definitionTableKeys {
		if definitions, ok := m[table].(map[string]any); ok {
			for _, definition := range definitions {
				visitor(definition)
			}
		}
	}
}

// cloneJSON deep-copies a JSON value without mutating the input.
func cloneJSON(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = cloneJSON(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = cloneJSON(item)
		}
		return out
	default:
		return value
	}
}
