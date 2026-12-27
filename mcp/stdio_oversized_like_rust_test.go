package mcp

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

// Rust #70628: one oversized reply over the shared stdio transport must fail
// only the call that produced it. A queued/later call on the same connection
// still completes, and the oversized payload is not retained.
func TestStdioClientOversizedReplyFailsOnlyThatCallLikeRust(t *testing.T) {
	if os.Getenv("MCP_STDIO_OVERSIZED_HELPER") == "1" {
		runOversizedStdioHelper(t)
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable() error = %v", err)
	}
	client := newMCPStdioClient(&ServerConfig{
		Command:      executable,
		Args:         []string{"-test.run=TestStdioClientOversizedReplyFailsOnlyThatCallLikeRust", "--"},
		ProtocolMode: MCPProtocol20260728,
		Env: map[string]string{
			"MCP_STDIO_OVERSIZED_HELPER": "1",
			mcpProtocolVersionEnvVar:     modernMCPProtocol,
		},
	})
	defer client.Close()

	// Warm the shared connection.
	var first MCPToolCallResponse
	if err := client.CallWithOptions(&stdioCallOptions{ServerName: "oversized"}, "tools/call",
		map[string]any{"name": "echo", "arguments": map[string]any{"text": "warm"}}, &first); err != nil {
		t.Fatalf("warm call error = %v", err)
	}
	if len(first.Content) != 1 || first.Content[0].Text != "warm" {
		t.Fatalf("warm result = %#v", first)
	}

	// The large call exceeds the negotiated message limit and must fail on its
	// own, without closing the connection.
	var large MCPToolCallResponse
	err = client.CallWithOptions(&stdioCallOptions{ServerName: "oversized"}, "tools/call",
		map[string]any{"name": "huge", "arguments": map[string]any{}}, &large)
	if err == nil {
		t.Fatal("large call succeeded, want per-call oversized error")
	}
	var remote *MCPRemoteError
	if !errors.As(err, &remote) {
		t.Fatalf("large call error = %T %v, want MCPRemoteError", err, err)
	}
	if remote.Code != mcpJSONRPCInternalErrorCode {
		t.Fatalf("large call code = %d, want %d", remote.Code, mcpJSONRPCInternalErrorCode)
	}
	if !strings.Contains(remote.Message, "exceeded") || !strings.Contains(remote.Message, "was discarded") || !strings.Contains(remote.Message, "may already have completed") {
		t.Fatalf("large call message = %q", remote.Message)
	}

	// A normal call after the oversized reply must still work on the same live
	// transport.
	var after MCPToolCallResponse
	if err := client.CallWithOptions(&stdioCallOptions{ServerName: "oversized"}, "tools/call",
		map[string]any{"name": "echo", "arguments": map[string]any{"text": "still here"}}, &after); err != nil {
		t.Fatalf("call after oversized reply error = %v", err)
	}
	if len(after.Content) != 1 || after.Content[0].Text != "still here" {
		t.Fatalf("call after oversized reply = %#v", after)
	}
}

func runOversizedStdioHelper(t *testing.T) {
	t.Helper()
	reader := bufio.NewReader(os.Stdin)
	for {
		data, err := readMCPFrame(reader)
		if err != nil {
			return
		}
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if json.Unmarshal(data, &request) != nil || request.Method == "" {
			continue
		}
		var result any
		switch request.Method {
		case "server/discover":
			result = map[string]any{
				"resultType":        "complete",
				"supportedVersions": []string{modernMCPProtocol},
				"capabilities":      map[string]any{"tools": map[string]any{}},
			}
		case "tools/call":
			name, _ := request.Params["name"].(string)
			if name == "huge" {
				// Emit a single reply well past the 8 MiB message limit. The
				// ID trails the payload so recovery must scan the whole line.
				if _, err := os.Stdout.WriteString(`{"jsonrpc":"2.0","result":{"content":[{"type":"text","text":"` + strings.Repeat("a", 9*1024*1024) + `"}]},"id":`); err != nil {
					t.Fatalf("write oversized payload error = %v", err)
				}
				if _, err := os.Stdout.Write(request.ID); err != nil {
					t.Fatalf("write oversized id error = %v", err)
				}
				if _, err := os.Stdout.WriteString("}\n"); err != nil {
					t.Fatalf("write oversized trailer error = %v", err)
				}
				continue
			}
			arguments, _ := request.Params["arguments"].(map[string]any)
			text, _ := arguments["text"].(string)
			result = map[string]any{"resultType": "complete", "content": []any{map[string]any{"type": "text", "text": text}}}
		default:
			continue
		}
		if err := writeMCPFrame(os.Stdout, map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result}); err != nil {
			t.Fatalf("write response error = %v", err)
		}
	}
}
