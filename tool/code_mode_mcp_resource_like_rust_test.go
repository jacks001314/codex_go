package tool

import (
	"strings"
	"testing"
)

// TestCodeModeNestedResultKeepsTheFullResourceBodyLikeRust covers Rust #65701's
// split: Code Mode's nested call result carries the handler's complete body so a
// script can decode it, while Code Mode's own output limit still applies to what
// the script emits.
func TestCodeModeNestedResultKeepsTheFullResourceBodyLikeRust(t *testing.T) {
	blob := strings.Repeat("ab", 5_462)
	full := `{"contents":[{"uri":"file:///data","blob":"` + blob + `"}]}`
	output := &Output{
		CallID:  "call-resource",
		Success: true,
		Body:    full,
		Data:    map[string]any{"mcpToolCall": true, "server": "files", "tool": "read_mcp_resource"},
	}

	result := codeModeToolResult(output)
	body, _ := result["body"].(string)
	if body != full {
		t.Fatalf("nested result body = %d bytes, want the whole %d-byte resource", len(body), len(full))
	}
	if nested, _ := result["output"].(string); nested != full {
		t.Fatalf("nested output text = %d bytes, want every byte preserved", len(nested))
	}

	emitted := truncateCodeModeOutput(&Output{Success: true, Body: full}, 1_000)
	if emitted == nil || len(emitted.Body) >= len(full) {
		t.Fatalf("script-emitted output = %d bytes, want the 1,000-token limit applied", len(emitted.Body))
	}
}
