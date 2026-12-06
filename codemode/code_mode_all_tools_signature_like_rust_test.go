package codemode

import (
	"encoding/json"
	"strings"
	"testing"

	"codex_go/tool"
)

// TestProtocolToolDefinitionsCarrySignatureLikeRust pins Rust #64939's
// structured ALL_TOOLS metadata on the code-mode wire: a caller-rendered
// TypeScript signature must reach the host as `signature`, while an entry with
// no signature omits the key the way Rust's Option with skip_serializing_if
// does.
func TestProtocolToolDefinitionsCarrySignatureLikeRust(t *testing.T) {
	const signature = "search(input: string): Promise<string>;"
	definitions := protocolToolDefinitions([]tool.CodeModeRemoteToolDefinition{
		{Name: "search", ToolName: tool.PlainName("search"), Kind: tool.PayloadFunction, Signature: signature},
		{Name: "exec_command", ToolName: tool.PlainName("exec_command"), Kind: tool.PayloadFunction},
	})
	if len(definitions) != 2 {
		t.Fatalf("definitions = %d, want 2", len(definitions))
	}
	if definitions[0].Signature == nil || *definitions[0].Signature != signature {
		t.Fatalf("signed entry signature = %v, want %q", definitions[0].Signature, signature)
	}
	if definitions[1].Signature != nil {
		t.Fatalf("unsigned entry signature = %q, want nil", *definitions[1].Signature)
	}

	signed, err := json.Marshal(ExecuteRequest{ToolCallID: "call", EnabledTools: definitions[:1]})
	if err != nil {
		t.Fatalf("Marshal(signed) error = %v", err)
	}
	var roundTripped ExecuteRequest
	if err := json.Unmarshal(signed, &roundTripped); err != nil {
		t.Fatalf("Unmarshal(signed) error = %v", err)
	}
	if len(roundTripped.EnabledTools) != 1 || roundTripped.EnabledTools[0].Signature == nil || *roundTripped.EnabledTools[0].Signature != signature {
		t.Fatalf("wire request lost the rendered signature: %s", signed)
	}

	unsigned, err := json.Marshal(ExecuteRequest{ToolCallID: "call", EnabledTools: definitions[1:]})
	if err != nil {
		t.Fatalf("Marshal(unsigned) error = %v", err)
	}
	if strings.Contains(string(unsigned), "signature") {
		t.Fatalf("unsigned entry should omit signature, got %s", unsigned)
	}
}

// TestProtocolToolDefinitionSignatureIsOptionalLikeRust keeps the wire contract
// honest for hosts that never see a rendered signature: the field is absent from
// the JSON entirely instead of serializing as null.
func TestProtocolToolDefinitionSignatureIsOptionalLikeRust(t *testing.T) {
	encoded, err := json.Marshal(ProtocolToolDefinition{
		Name:     "exec_command",
		ToolName: ToolName{Name: "exec_command"},
		Kind:     ProtocolToolKindFunction,
	})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if strings.Contains(string(encoded), "signature") {
		t.Fatalf("ProtocolToolDefinition without signature serialized %s", encoded)
	}
}
