package codemode

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"codex_go/tool"
)

// mcpShapedDelegate answers every nested call with the same result and lets the
// test choose the result format the CLI would put on the wire, which is the
// only difference between an MCP call result and an ordinary JSON value
// (Rust #63540).
type mcpShapedDelegate struct {
	format tool.CodeModeToolResultFormat
}

func (d *mcpShapedDelegate) Invoke(context.Context, tool.CodeModeRemoteNestedCall) (tool.CodeModeRemoteResult, error) {
	fallback := `{"a":1}`
	encoded, err := json.Marshal(map[string]any{
		"success":           true,
		"output":            fallback,
		"body":              fallback,
		"content":           []any{map[string]any{"type": "text", "text": fallback}},
		"structuredContent": map[string]any{"a": 1},
	})
	if err != nil {
		return tool.CodeModeRemoteResult{}, err
	}
	return tool.CodeModeRemoteResult{Value: encoded, Format: d.format}, nil
}

func (d *mcpShapedDelegate) Notify(context.Context, string, string, string) error { return nil }
func (d *mcpShapedDelegate) CellClosed(string)                                    {}

// TestStdioHostSessionDedupesMarkedMCPFallbackLikeRust covers Rust #63540 end to
// end over the host transport: the CLI's per-call result format travels on the
// result envelope, the host tags the value its cell resolves, and text() drops
// the duplicate fallback only for a marked MCP call result while a script copy
// keeps it.
func TestStdioHostSessionDedupesMarkedMCPFallbackLikeRust(t *testing.T) {
	for _, test := range []struct {
		name        string
		format      tool.CodeModeToolResultFormat
		dedup       bool
		wantContent int
	}{
		{name: "dedup off keeps the fallback", format: tool.CodeModeToolResultFormatMCPCallToolResult, dedup: false, wantContent: 2},
		{name: "dedup on omits the marked fallback", format: tool.CodeModeToolResultFormatMCPCallToolResult, dedup: true, wantContent: 1},
		{name: "unmarked result keeps the fallback", format: tool.CodeModeToolResultFormatJSON, dedup: true, wantContent: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			connection, _ := startCatalogTestHost(t)
			session := &remoteSession{
				provider: &fakeRemoteSessionProvider{connection: connection},
				delegate: &mcpShapedDelegate{format: test.format},
				id:       "dedup-e2e",
				options:  SessionOptions{MCPResultDedup: test.dedup},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			response, err := session.Execute(ctx, tool.CodeModeRemoteExecuteRequest{
				ToolCallID: "dedup-cell",
				Source: `
const original = await tools.lookup({});
text(original);
const copy = { ...original };
text(copy);
`,
				EnabledTools: []tool.CodeModeRemoteToolDefinition{{
					Name: "lookup", ToolName: tool.PlainName("lookup"), Description: "Look up a value",
					Kind: tool.PayloadFunction, InputSchema: json.RawMessage(`{"type":"object"}`),
				}},
			}, nil)
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			if response.State != "completed" || strings.TrimSpace(response.ErrorText) != "" {
				t.Fatalf("response = %#v", response)
			}
			body := printedCodeModeTexts(response.ContentItems)
			if got := strings.Count(body, `"content"`); got != test.wantContent {
				t.Fatalf("printed content fields = %d, want %d (%q)", got, test.wantContent, body)
			}
			if got := strings.Count(body, `"structuredContent"`); got != 2 {
				t.Fatalf("printed structuredContent fields = %d, want 2 (%q)", got, body)
			}
		})
	}
}

// printedCodeModeTexts joins the cell's text items the way the CLI renders the
// model-visible observation body.
func printedCodeModeTexts(items []map[string]any) string {
	texts := make([]string, 0, len(items))
	for _, item := range items {
		if item["type"] == "input_text" {
			if text, ok := item["text"].(string); ok {
				texts = append(texts, strings.TrimSpace(text))
			}
		}
	}
	return strings.Join(texts, "\n")
}
