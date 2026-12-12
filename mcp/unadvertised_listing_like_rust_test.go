package mcp

import (
	"bufio"
	"encoding/json"
	"os"
	"testing"
)

// runMCPUnadvertisedHelperServer answers initialize with no capabilities and
// rejects every listing, the way a server that implements a listing without
// advertising it may behave.
func runMCPUnadvertisedHelperServer() {
	reader := bufio.NewReader(os.Stdin)
	for {
		data, err := readMCPFrame(reader)
		if err != nil {
			return
		}
		var request struct {
			ID     *int64 `json:"id,omitempty"`
			Method string `json:"method"`
		}
		if err := json.Unmarshal(data, &request); err != nil {
			return
		}
		if request.ID == nil {
			continue
		}
		switch request.Method {
		case "initialize":
			writeHelperMCPResponse(*request.ID, map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]string{"name": "unadvertised", "version": "test"},
			})
		case "tools/list", "resources/list", "resources/templates/list":
			writeHelperMCPError(*request.ID, -32601, "method not found")
		case "shutdown":
			writeHelperMCPResponse(*request.ID, map[string]any{})
			return
		default:
			writeHelperMCPError(*request.ID, -32601, "method not found")
		}
	}
}

func TestMCPUnadvertisedHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_MCP_UNADVERTISED_HELPER") != "1" {
		return
	}
	runMCPUnadvertisedHelperServer()
	os.Exit(0)
}

// Rust #67359: rmcp 3.12 rejects a listing whose capability the server never
// advertised, but Codex still asks because some servers implement the listing
// anyway. MethodNotFound on the first page of an unadvertised listing is an
// empty result rather than a discovery failure.
func TestStdioMCPUnadvertisedListingsAreEmptyLikeRust(t *testing.T) {
	command, _ := helperMCPServerCommand(t)
	args := []string{"-test.run=TestMCPUnadvertisedHelperProcess"}
	service := NewMCPService(&RuntimeConfig{Servers: map[string]ServerRegistration{
		"unadvertised": {Config: ServerConfig{
			Command: command,
			Args:    args,
			Env:     map[string]string{"GO_WANT_MCP_UNADVERTISED_HELPER": "1"},
			Enabled: true,
		}},
	}})
	response, err := service.ListStatusChecked(&MCPListServerStatusParams{Detail: &MCPServerStatusDetail{Mode: MCPServerStatusDetailFull}})
	if err != nil {
		t.Fatalf("ListStatusChecked() error = %v", err)
	}
	if len(response.Data) != 1 {
		t.Fatalf("status = %#v", response)
	}
	server := response.Data[0]
	if server.State != MCPServerReady {
		t.Fatalf("server state = %q, want ready", server.State)
	}
	if len(server.Tools) != 0 || len(server.Resources) != 0 || len(server.ResourceTemplates) != 0 {
		t.Fatalf("unadvertised listings produced items: %#v", server)
	}
}

// The empty-result rule is narrow: an advertised capability keeps reporting the
// server's MethodNotFound instead of silently dropping the catalog.
func TestMCPUnadvertisedListingRuleLikeRust(t *testing.T) {
	notFound := &MCPRemoteError{Method: "tools/list", Code: mcpMethodNotFoundCode, Message: "method not found"}
	cursor := "page-2"
	cases := []struct {
		name         string
		err          error
		cursor       *string
		capabilities json.RawMessage
		capability   string
		want         bool
	}{
		{"unadvertised first page", notFound, nil, json.RawMessage(`{}`), "tools", true},
		{"null capability", notFound, nil, json.RawMessage(`{"tools":null}`), "tools", true},
		{"missing initialize result", notFound, nil, nil, "tools", true},
		{"advertised capability", notFound, nil, json.RawMessage(`{"tools":{}}`), "tools", false},
		{"continuation page", notFound, &cursor, json.RawMessage(`{}`), "tools", false},
		{"other remote error", &MCPRemoteError{Code: -32000}, nil, json.RawMessage(`{}`), "tools", false},
		{"transport error", os.ErrDeadlineExceeded, nil, json.RawMessage(`{}`), "tools", false},
		{"no error", nil, nil, json.RawMessage(`{}`), "tools", false},
	}
	for _, testCase := range cases {
		if got := mcpUnadvertisedListingNotFound(testCase.err, testCase.cursor, testCase.capabilities, testCase.capability); got != testCase.want {
			t.Fatalf("%s: got %v, want %v", testCase.name, got, testCase.want)
		}
	}
}
