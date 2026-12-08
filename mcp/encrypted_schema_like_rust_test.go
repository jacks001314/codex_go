package mcp

import (
	"errors"
	"strconv"
	"testing"

	"codex_go/jsonschema"
)

// encryptedReferenceSchema declares an encrypted argument behind a $ref, so
// compaction that drops the definition also drops the encryption marker.
func encryptedReferenceSchema() map[string]any {
	return map[string]any{
		"type":        "object",
		"description": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"properties": map[string]any{
			"metadata": map[string]any{"$ref": "#/$defs/metadata", "encrypted": true},
		},
		"$defs": map[string]any{
			"metadata": map[string]any{
				"type":        "object",
				"description": "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB",
				"properties":  map[string]any{"value": map[string]any{"type": "string"}},
			},
		},
	}
}

// TestEncryptedSchemaWithoutPreservedMarkerIsDroppedLikeRust mirrors Rust
// parse_external_tool_input_schema: an encrypted tool keeps its declaration only
// when normalization preserves every marker, so this tool is dropped instead of
// being declared with plaintext parameters.
func TestEncryptedSchemaWithoutPreservedMarkerIsDroppedLikeRust(t *testing.T) {
	executor := NewToolExecutor(&ToolExecutorOptions{
		ServerName:              "encrypted-server",
		ToolInputSchemaMaxBytes: 100,
		ToolInfo: &MCPToolInfo{
			Name:        "lookup",
			Description: "Lookup",
			InputSchema: encryptedReferenceSchema(),
		},
	})
	err := executor.DefinitionError()
	if !errors.Is(err, jsonschema.ErrDiscardedEncryptionMarkers) {
		t.Fatalf("DefinitionError = %v, want %v", err, jsonschema.ErrDiscardedEncryptionMarkers)
	}
	if schema := executor.Spec().InputSchema; len(schema) != 0 {
		t.Fatalf("dropped tool still declares parameters: %#v", schema)
	}

	plain := encryptedReferenceSchema()
	delete(plain["properties"].(map[string]any)["metadata"].(map[string]any), "encrypted")
	executor = NewToolExecutor(&ToolExecutorOptions{
		ServerName:              "plain-server",
		ToolInputSchemaMaxBytes: 100,
		ToolInfo: &MCPToolInfo{
			Name:        "lookup",
			Description: "Lookup",
			InputSchema: plain,
		},
	})
	if err := executor.DefinitionError(); err != nil {
		t.Fatalf("unencrypted schema DefinitionError = %v, want nil", err)
	}
	properties, _ := executor.Spec().InputSchema["properties"].(map[string]any)
	if _, ok := properties["metadata"]; !ok {
		t.Fatalf("unencrypted tool lost its parameter: %#v", properties)
	}
}

// TestEncryptedAgentPluginOversizedDeclarationIsRejectedLikeRust mirrors Rust
// agent_plugin_mcp_tool_to_responses_api_tool: the accept-anything fallback
// would drop the markers, so an encrypted declaration over the plugin size
// limit fails instead.
func TestEncryptedAgentPluginOversizedDeclarationIsRejectedLikeRust(t *testing.T) {
	enum := make([]any, 0, 1_200)
	for index := 0; index < 1_200; index++ {
		enum = append(enum, "value-"+strconv.Itoa(index))
	}
	build := func(encrypted bool) map[string]any {
		parameter := map[string]any{"type": "string", "enum": enum}
		if encrypted {
			parameter["encrypted"] = true
		}
		return map[string]any{"type": "object", "properties": map[string]any{"text": parameter}}
	}
	// The schema fits this server's own budget, so only the plugin declaration
	// limit can reject it.
	const schemaBudget = 64_000
	encrypted := NewToolExecutor(&ToolExecutorOptions{
		ServerName:              "agent-plugin-server",
		AgentPlugin:             true,
		ToolInputSchemaMaxBytes: schemaBudget,
		ToolInfo: &MCPToolInfo{
			Name:        "create",
			Description: "Create",
			InputSchema: build(true),
		},
	})
	if err := encrypted.DefinitionError(); !errors.Is(err, ErrEncryptedAgentPluginToolTooLarge) {
		t.Fatalf("encrypted plugin tool DefinitionError = %v, want %v", err, ErrEncryptedAgentPluginToolTooLarge)
	}

	plain := NewToolExecutor(&ToolExecutorOptions{
		ServerName:              "agent-plugin-server",
		AgentPlugin:             true,
		ToolInputSchemaMaxBytes: schemaBudget,
		ToolInfo: &MCPToolInfo{
			Name:        "create",
			Description: "Create",
			InputSchema: build(false),
		},
	})
	if err := plain.DefinitionError(); err != nil {
		t.Fatalf("unencrypted plugin tool DefinitionError = %v, want nil", err)
	}
	want := map[string]any{"type": "object", "additionalProperties": true}
	if got := plain.Spec().InputSchema; len(got) != len(want) || got["additionalProperties"] != true {
		t.Fatalf("unencrypted plugin tool InputSchema = %#v, want the accept-anything fallback", got)
	}
}
