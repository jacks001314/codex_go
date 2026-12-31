package mcp

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

const (
	mcpHeaderMethod       = "Mcp-Method"
	mcpHeaderName         = "Mcp-Name"
	mcpHeaderParamPrefix  = "Mcp-Param-"
	mcpHeaderBase64Prefix = "=?base64?"
	mcpHeaderBase64Suffix = "?="
)

// mcpVersionSupportsStandardHeaders reports whether the negotiated MCP
// protocol version is at least the SEP-2243 standard-header version.
func mcpVersionSupportsStandardHeaders(version string) bool {
	version = strings.TrimSpace(version)
	if version == "" {
		return false
	}
	// MCP protocol versions use YYYY-MM-DD, so lexical ordering is date order.
	return version >= modernMCPProtocol
}

func mcpRequiresBase64Header(value string) bool {
	if value == "" {
		return false
	}
	bytes := []byte(value)
	if bytes[0] == ' ' || bytes[0] == '\t' || bytes[len(bytes)-1] == ' ' || bytes[len(bytes)-1] == '\t' {
		return true
	}
	for _, r := range value {
		if r < 0x20 || r > 0x7E {
			return true
		}
	}
	return strings.HasPrefix(value, mcpHeaderBase64Prefix) && strings.HasSuffix(value, mcpHeaderBase64Suffix)
}

func mcpEncodeHeaderValue(value string) string {
	if !mcpRequiresBase64Header(value) {
		return value
	}
	return mcpHeaderBase64Prefix + base64.StdEncoding.EncodeToString([]byte(value)) + mcpHeaderBase64Suffix
}

func mcpExtractHeaderName(method string, params any) (string, bool) {
	object, err := mcpParamsObject(params)
	if err != nil {
		return "", false
	}
	var key string
	switch method {
	case "tools/call", "prompts/get":
		key = "name"
	case "resources/read", "resources/subscribe", "resources/unsubscribe":
		key = "uri"
	case "tasks/get", "tasks/update", "tasks/cancel":
		key = "taskId"
	default:
		return "", false
	}
	value, ok := object[key].(string)
	return value, ok
}

func mcpPrimitiveHeaderValue(value any) (string, bool) {
	switch value := value.(type) {
	case string:
		return value, true
	case bool:
		return strconv.FormatBool(value), true
	case json.Number:
		return value.String(), true
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64), true
	case float32:
		return strconv.FormatFloat(float64(value), 'f', -1, 32), true
	case int:
		return strconv.Itoa(value), true
	case int64:
		return strconv.FormatInt(value, 10), true
	case uint64:
		return strconv.FormatUint(value, 10), true
	default:
		return "", false
	}
}

type mcpParamHeaderAnnotation struct {
	path   []string
	header string
}

// mcpValidateParamHeaderAnnotations mirrors the rmcp client-side validation:
// annotations must be non-empty RFC 9110 tokens, case-insensitively unique, and
// only on primitive properties reached through a properties-only chain.
func mcpValidateParamHeaderAnnotations(schema map[string]any) error {
	if schema == nil {
		return nil
	}
	if _, ok := schema["x-mcp-header"]; ok {
		return fmt.Errorf("x-mcp-header must annotate a property, not the schema root")
	}
	if mcpHasOffChainParamHeader(schema, true) {
		return fmt.Errorf("x-mcp-header must sit on a `properties`-only path from the root")
	}
	return mcpValidateParamHeaderAnnotationsStrict(schema)
}

func mcpValidateParamHeaderAnnotationsStrict(schema map[string]any) error {
	seen := map[string]struct{}{}
	var walk func(properties any, path []string) error
	walk = func(properties any, path []string) error {
		propMap, ok := properties.(map[string]any)
		if !ok {
			return nil
		}
		for name, raw := range propMap {
			propSchema, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			nextPath := append(append([]string(nil), path...), name)
			if headerRaw, ok := propSchema["x-mcp-header"]; ok {
				header, ok := headerRaw.(string)
				prop := strings.Join(nextPath, ".")
				if !ok {
					return fmt.Errorf("property `%s`: x-mcp-header must be a string", prop)
				}
				if header == "" {
					return fmt.Errorf("property `%s`: x-mcp-header must not be empty", prop)
				}
				if !mcpIsHTTPToken(header) {
					return fmt.Errorf("property `%s`: x-mcp-header `%s` is not a valid HTTP token", prop, header)
				}
				lower := strings.ToLower(header)
				if _, exists := seen[lower]; exists {
					return fmt.Errorf("property `%s`: duplicate x-mcp-header `%s` (case-insensitive)", prop, header)
				}
				seen[lower] = struct{}{}
				typeName, _ := propSchema["type"].(string)
				if typeName != "string" && typeName != "integer" && typeName != "boolean" {
					return fmt.Errorf("property `%s`: x-mcp-header requires a primitive type (string/integer/boolean), got %q", prop, typeName)
				}
			}
			if err := walk(propSchema["properties"], nextPath); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(schema["properties"], nil)
}

func mcpIsHTTPToken(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			continue
		}
		switch r {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func mcpHasOffChainParamHeader(value any, onChain bool) bool {
	switch value := value.(type) {
	case map[string]any:
		for key, child := range value {
			switch key {
			case "x-mcp-header":
				if !onChain {
					return true
				}
			case "properties":
				if mcpSchemaMapHasOffChain(child, onChain) {
					return true
				}
			case "$defs", "definitions", "dependentSchemas", "patternProperties":
				if mcpSchemaMapHasOffChain(child, false) {
					return true
				}
			case "default", "const", "enum", "examples":
			default:
				if mcpSubschemaHasOffChain(child, false) {
					return true
				}
			}
		}
	case []any:
		for _, child := range value {
			if mcpSubschemaHasOffChain(child, false) {
				return true
			}
		}
	}
	return false
}

func mcpSchemaMapHasOffChain(value any, onChain bool) bool {
	switch value := value.(type) {
	case map[string]any:
		for _, child := range value {
			if mcpSubschemaHasOffChain(child, onChain) {
				return true
			}
		}
	}
	return false
}

func mcpSubschemaHasOffChain(value any, onChain bool) bool {
	switch value := value.(type) {
	case map[string]any:
		return mcpHasOffChainParamHeader(value, onChain)
	case []any:
		for _, child := range value {
			if mcpSubschemaHasOffChain(child, false) {
				return true
			}
		}
	}
	return false
}

func mcpParamHeaderAnnotations(schema map[string]any) []mcpParamHeaderAnnotation {
	if schema == nil {
		return nil
	}
	var out []mcpParamHeaderAnnotation
	var walk func(properties any, path []string)
	walk = func(properties any, path []string) {
		propMap, ok := properties.(map[string]any)
		if !ok {
			return
		}
		for name, raw := range propMap {
			propSchema, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			nextPath := append(append([]string(nil), path...), name)
			if header, ok := propSchema["x-mcp-header"].(string); ok && header != "" {
				out = append(out, mcpParamHeaderAnnotation{path: nextPath, header: header})
			}
			walk(propSchema["properties"], nextPath)
		}
	}
	walk(schema["properties"], nil)
	return out
}

func mcpValueAtPath(value any, path []string) (any, bool) {
	current := value
	for _, key := range path {
		object, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		next, ok := object[key]
		if !ok {
			return nil, false
		}
		current = next
	}
	return current, true
}

// mcpStandardRequestHeaders builds the SEP-2243 headers for an outbound JSON-RPC
// request. toolSchema is the cached input schema of a called tool when known.
func mcpStandardRequestHeaders(method string, params any, toolSchema map[string]any) http.Header {
	headers := http.Header{}
	if strings.TrimSpace(method) == "" {
		return headers
	}
	headers.Set(mcpHeaderMethod, method)
	if name, ok := mcpExtractHeaderName(method, params); ok {
		headers.Set(mcpHeaderName, mcpEncodeHeaderValue(name))
	}
	if method != "tools/call" || toolSchema == nil {
		return headers
	}
	object, err := mcpParamsObject(params)
	if err != nil {
		return headers
	}
	arguments, _ := object["arguments"]
	for _, annotation := range mcpParamHeaderAnnotations(toolSchema) {
		value, ok := mcpValueAtPath(arguments, annotation.path)
		if !ok || value == nil {
			continue
		}
		encoded, ok := mcpPrimitiveHeaderValue(value)
		if !ok {
			continue
		}
		headers.Set(mcpHeaderParamPrefix+annotation.header, mcpEncodeHeaderValue(encoded))
	}
	return headers
}
