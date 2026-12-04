package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"codex_go/codexapi"
)

// McpMetadataEdit is one ordered change to MCP request metadata
// (Rust rmcp-client MetadataEdit). Paths are literal object keys relative to
// params._meta.
type McpMetadataEdit struct {
	Path  []string
	Value any
	// Remove deletes the leaf instead of setting it.
	Remove bool
}

// McpRequestEdits is one hook's answer for one outbound message: ordered
// metadata changes plus single-valued additions to the authenticated outgoing
// HTTP headers (Rust McpRequestEdits).
type McpRequestEdits struct {
	Meta    []McpMetadataEdit
	Headers http.Header
}

// McpRequestLike describes one outbound MCP message, including protocol
// negotiation, so a host hook can attach request-specific context
// (Rust McpRequestLike).
type McpRequestLike struct {
	Method   string
	ToolName string
	Meta     map[string]any
}

// McpRequestHook prepares an outbound MCP request or notification. Tool retries
// replay the same edits against fresh metadata, and other messages are prepared
// when the transport is about to send them. Authentication is separate
// (Rust McpRequestHook).
type McpRequestHook func(ctx context.Context, request McpRequestLike) (McpRequestEdits, error)

// McpRequestHookProvider is a shared hook on a server registration. Providers
// compare by identity, so two registrations that attached the same hook object
// share a connection while a replaced hook requires a new one
// (Rust McpRequestHookProvider).
type McpRequestHookProvider struct {
	hook McpRequestHook
}

// NewMcpRequestHookProvider wraps one host-extension hook.
func NewMcpRequestHookProvider(hook McpRequestHook) *McpRequestHookProvider {
	if hook == nil {
		return nil
	}
	return &McpRequestHookProvider{hook: hook}
}

// Identity is the provider's connection-reuse identity (Rust compares the
// shared hook pointer). Two registrations that attach the same provider share a
// connection; a replaced provider requires a new one.
func (p *McpRequestHookProvider) Identity() string {
	if p == nil || p.hook == nil {
		return ""
	}
	return fmt.Sprintf("%p", p)
}

// Prepare runs the hook for one message.
func (p *McpRequestHookProvider) Prepare(ctx context.Context, method string, toolName string, meta any) (*McpRequestEdits, error) {
	if p == nil || p.hook == nil {
		return nil, errors.New("MCP request hook is unavailable")
	}
	request := McpRequestLike{Method: strings.TrimSpace(method), ToolName: strings.TrimSpace(toolName)}
	if object, ok := meta.(map[string]any); ok {
		request.Meta = object
	} else if meta != nil {
		return nil, errors.New("Invalid MCP request metadata")
	}
	edits, err := p.hook(ctx, request)
	if err != nil {
		return nil, err
	}
	return &edits, nil
}

// mcpRequestHookRuntimeAuthHeaders is Rust codex_http_client::RUNTIME_AUTH_HEADERS:
// the headers a runtime credential owns and a hook may never supply.
var mcpRequestHookRuntimeAuthHeaders = []string{
	"authorization",
	"x-openai-agent-assertion",
	"chatgpt-account-id",
	"x-openai-fedramp",
}

// mcpRequestHookReservedHeaderNames mirrors Rust request_hook RESERVED_NAMES.
var mcpRequestHookReservedHeaderNames = []string{
	"x-codex-agent-scope",
	"x-openai-product-sku",
	"x-openai-internal-caller",
	"x-openai-connectors-authorization-schema",
	"x-api-key",
	"x-real-ip",
	"x-original-forwarded-for",
	"x-original-url",
	"x-original-uri",
	"x-rewrite-url",
	"x-http-method",
	"x-http-method-override",
	"x-method-override",
}

var mcpRequestHookReservedHeaderPrefixes = []string{"x-openai-trusted-", "x-forwarded-", "x-envoy-"}

var mcpRequestHookReservedHeaderSuffixes = []string{"-authorization", "-token"}

// mcpRequestHookProtectedMetadataNamespaces are the namespaces Core and MCP own:
// bare keys carry call IDs, tracing and progress, and these namespaces carry
// protocol metadata (Rust validate_metadata_edit).
var mcpRequestHookProtectedMetadataNamespaces = map[string]bool{
	"codex":                   true,
	"openai":                  true,
	"ui":                      true,
	"mcp":                     true,
	"io.modelcontextprotocol": true,
}

// mcpRequestHookCoreTurnFields are the turn fields a hook may refresh; every
// other field Core supplied is off limits (Rust validate_metadata_edit).
var mcpRequestHookCoreTurnFields = map[string]bool{
	"mcp_request_meta": true,
	"plugins":          true,
	"context_sources":  true,
}

// ApplyMeta applies the metadata edits to one request's params._meta and returns
// the new value. Existing metadata is never removed and protected fields,
// including the read-only tools marker, cannot be changed
// (Rust McpRequestEdits::apply_meta). A rejected edit leaves the request
// metadata untouched.
func (e *McpRequestEdits) ApplyMeta(meta any) (any, error) {
	if e == nil || len(e.Meta) == 0 {
		return meta, nil
	}
	original, _ := meta.(map[string]any)
	cloned, _ := cloneJSONValue(original).(map[string]any)
	next := map[string]any{}
	for key, value := range cloned {
		next[key] = value
	}
	originalTurnMetadata, _ := original[codexapi.TurnMetadataHeader].(map[string]any)
	var decoded any
	decodedOK := false
	for _, edit := range e.Meta {
		if len(edit.Path) > 0 && edit.Path[0] == codexapi.TurnMetadataHeader && !decodedOK {
			if text, ok := original[codexapi.TurnMetadataHeader].(string); ok {
				var turn any
				if err := json.Unmarshal([]byte(text), &turn); err != nil {
					return nil, fmt.Errorf("Invalid MCP request metadata: %w", err)
				}
				next[codexapi.TurnMetadataHeader] = turn
				decoded, decodedOK = turn, true
			}
		}
		turn := any(originalTurnMetadata)
		if decodedOK {
			turn = decoded
		}
		if err := validateMcpMetadataEdit(edit.Path, turn); err != nil {
			return nil, err
		}
		if err := applyMcpMetadataEdit(next, edit); err != nil {
			return nil, err
		}
	}
	// A parent edit can erase the marker without naming it.
	beforeAny, beforePresent := mcpTurnField(originalTurnMetadata, "mcp_request_meta")
	if decodedOK {
		beforeAny, beforePresent = mcpTurnField(decoded, "mcp_request_meta")
	}
	turnAfter := next[codexapi.TurnMetadataHeader]
	afterAny, afterPresent := mcpTurnField(turnAfter, "mcp_request_meta")
	if beforePresent != afterPresent || (beforePresent && !reflect.DeepEqual(beforeAny, afterAny)) {
		originalMarker, originalPresent, err := mcpReadOnlyMarker(beforeAny, beforePresent)
		if err != nil {
			return nil, err
		}
		editedMarker, editedPresent, err := mcpReadOnlyMarker(afterAny, afterPresent)
		if err != nil {
			return nil, err
		}
		if originalPresent && (originalPresent != editedPresent || !reflect.DeepEqual(originalMarker, editedMarker)) {
			return nil, errors.New("MCP request hook changed a protected read-only marker")
		}
	}
	return next, nil
}

// ApplyHeaders adds the hook's headers to the authenticated outgoing request.
// Preexisting headers belong to configuration, authentication or the transport,
// so a hook can only add names it owns (Rust McpRequestEdits::apply_headers).
func (e *McpRequestEdits) ApplyHeaders(headers http.Header) error {
	if e == nil || len(e.Headers) == 0 {
		return nil
	}
	for name, values := range e.Headers {
		if len(values) != 1 {
			return errors.New("MCP request hook supplied multiple values for an HTTP header")
		}
		if _, exists := headers[http.CanonicalHeaderKey(name)]; exists {
			return errors.New("MCP request hook supplied a protected HTTP header")
		}
		if !mcpRequestHookHeaderNameAllowed(strings.ToLower(name)) {
			return errors.New("MCP request hook supplied a protected HTTP header")
		}
	}
	for name, values := range e.Headers {
		headers.Set(name, values[0])
	}
	return nil
}

func mcpRequestHookHeaderNameAllowed(name string) bool {
	if !strings.HasPrefix(name, "x-") {
		return false
	}
	for _, reserved := range mcpRequestHookRuntimeAuthHeaders {
		if name == reserved {
			return false
		}
	}
	for _, reserved := range mcpRequestHookReservedHeaderNames {
		if name == reserved {
			return false
		}
	}
	for _, prefix := range mcpRequestHookReservedHeaderPrefixes {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	for _, suffix := range mcpRequestHookReservedHeaderSuffixes {
		if strings.HasSuffix(name, suffix) {
			return false
		}
	}
	return true
}

func validateMcpMetadataEdit(path []string, originalTurnMetadata any) error {
	if len(path) == 0 {
		return errors.New("Empty MCP metadata path")
	}
	if len(path) > 128 {
		return errors.New("Invalid MCP metadata path")
	}
	for _, segment := range path {
		if segment == "" {
			return errors.New("Invalid MCP metadata path")
		}
	}
	key := path[0]
	if key != codexapi.TurnMetadataHeader {
		namespace, name, found := strings.Cut(key, "/")
		if !found || namespace == "" || name == "" {
			return errors.New("MCP request hook changed protocol metadata")
		}
		if mcpRequestHookProtectedMetadataNamespaces[namespace] {
			return errors.New("MCP request hook changed protected metadata")
		}
		return nil
	}
	if len(path) < 2 {
		return errors.New("Cannot replace or remove the whole MCP turn")
	}
	field := path[1]
	if mcpRequestHookCoreTurnFields[field] {
		return nil
	}
	turn, _ := originalTurnMetadata.(map[string]any)
	if _, exists := turn[field]; !exists {
		return nil
	}
	return errors.New("MCP request hook changed a Core turn field")
}

func applyMcpMetadataEdit(meta map[string]any, edit McpMetadataEdit) error {
	if len(edit.Path) == 0 {
		return errors.New("Empty MCP metadata path")
	}
	leaf := edit.Path[len(edit.Path)-1]
	object := meta
	for _, key := range edit.Path[:len(edit.Path)-1] {
		entry, exists := object[key]
		if !exists {
			if edit.Remove {
				return errors.New("Missing MCP metadata parent")
			}
			child := map[string]any{}
			object[key] = child
			object = child
			continue
		}
		child, ok := entry.(map[string]any)
		if !ok {
			return errors.New("MCP metadata parent must be an object")
		}
		object = child
	}
	if edit.Remove {
		if _, exists := object[leaf]; !exists {
			return errors.New("Missing MCP metadata target")
		}
		delete(object, leaf)
		return nil
	}
	object[leaf] = edit.Value
	return nil
}

// mcpTurnField reads one field from a turn-metadata value, which may be an
// object or its JSON encoding. The second result reports whether the field was
// present, so a null field is never mistaken for a missing one.
func mcpTurnField(turn any, field string) (any, bool) {
	switch value := turn.(type) {
	case map[string]any:
		fieldValue, exists := value[field]
		return fieldValue, exists
	case string:
		var decoded map[string]any
		if err := json.Unmarshal([]byte(value), &decoded); err != nil {
			return nil, false
		}
		fieldValue, exists := decoded[field]
		return fieldValue, exists
	default:
		return nil, false
	}
}

// mcpReadOnlyMarker returns the read-only tools marker of one mcp_request_meta
// value (Rust read_only_marker). A missing value carries no marker, while a
// value that cannot be read is an error.
func mcpReadOnlyMarker(fields any, present bool) (any, bool, error) {
	if !present {
		return nil, false, nil
	}
	switch value := fields.(type) {
	case map[string]any:
		marker, exists := value[mcpReadOnlyToolsMetaKey]
		return marker, exists, nil
	case string:
		var decoded map[string]any
		if err := json.Unmarshal([]byte(value), &decoded); err != nil {
			return nil, false, fmt.Errorf("Invalid MCP request metadata: %w", err)
		}
		marker, exists := decoded[mcpReadOnlyToolsMetaKey]
		return marker, exists, nil
	default:
		return nil, false, errors.New("Invalid MCP request metadata")
	}
}

// SetMcpRequestHook binds a host-extension request hook to a host-local
// Streamable HTTP MCP server (Rust #65608). The hook supplies per-message
// metadata and headers, so the connection must not follow redirects away from
// the origin the hook prepared for.
func SetMcpRequestHook(config *ServerConfig, provider *McpRequestHookProvider) (*ServerConfig, error) {
	if config == nil {
		return nil, errors.New("MCP request preparation requires a server config")
	}
	if provider == nil {
		return nil, errors.New("MCP request preparation requires a hook")
	}
	if !config.IsLocalEnvironment() || strings.TrimSpace(config.URL) == "" {
		return nil, errors.New("MCP request preparation requires host-local HTTP")
	}
	cloned := cloneServerConfig(config)
	cloned.RequestHook = provider
	cloned.DisableRedirects = true
	return &cloned, nil
}
