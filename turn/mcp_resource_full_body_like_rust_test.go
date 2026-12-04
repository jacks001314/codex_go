package turn

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"codex_go/mcp"
)

// TestMCPResourceReadKeepsTheFullBodyLikeRust covers Rust #65701: an MCP
// resource read hands the complete serialized response to the consumers that
// decode it (Code Mode's nested result and the post-tool-use hook response),
// while the model-visible copy is bounded later by the history budget. Go
// therefore never truncates inside the resource handler, so a script can still
// decode an 8 KiB binary blob under a 1,000-token tool output limit.
func TestMCPResourceReadKeepsTheFullBodyLikeRust(t *testing.T) {
	raw := make([]byte, 8192)
	for i := range raw {
		raw[i] = 0xab
	}
	blob := base64.StdEncoding.EncodeToString(raw)
	payload := mcp.ReadResourcePayloadFromResponse("files", &mcp.MCPResourceReadResponse{
		Contents: []mcp.MCPResourceContent{{URI: "file:///data", Blob: blob}},
	})

	out, err := marshalMCPResourceTool(payload, "files", "read_mcp_resource")
	if err != nil {
		t.Fatalf("marshalMCPResourceTool() error = %v", err)
	}
	if !strings.Contains(out.Body, blob) {
		t.Fatalf("handler body carries %d bytes, want the whole %d-byte blob", len(out.Body), len(blob))
	}
	var decoded struct {
		Contents []struct {
			Blob string `json:"blob"`
		} `json:"contents"`
	}
	if err := json.Unmarshal([]byte(out.Body), &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if len(decoded.Contents) != 1 || decoded.Contents[0].Blob != blob {
		t.Fatalf("decoded blob = %d bytes, want every byte preserved", len(decoded.Contents[0].Blob))
	}
	content, ok := out.Data["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("output content = %#v", out.Data["content"])
	}
	first, _ := content[0].(map[string]any)
	if text, _ := first["text"].(string); text != out.Body {
		t.Fatalf("hook-visible content lost bytes: %d vs %d", len(text), len(out.Body))
	}
}
