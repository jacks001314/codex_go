package appserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"codex_go/mcp"
	"codex_go/sandbox"
)

// appserverExactIntegerSchema builds the decoded form schema the MCP client
// produces for a large integer bound: every number keeps its exact token
// (Rust #65600 keeps these values as JSON numbers).
func appserverExactIntegerSchema(reference json.Number) map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string", "default": "John Doe"},
			"reference": map[string]any{
				"type":    "integer",
				"minimum": reference,
				"maximum": reference,
				"default": reference,
			},
			"score": map[string]any{"type": "number", "default": "95.5"},
		},
	}
}

// TestAppserverMCPElicitationParamsKeepExactIntegerBoundsLikeRust covers Rust
// #65600: the form the client receives keeps the exact integer bounds and
// default, so a field whose minimum and maximum are 9007199254740993 is not
// rounded to 9007199254740992 on the wire.
func TestAppserverMCPElicitationParamsKeepExactIntegerBoundsLikeRust(t *testing.T) {
	const reference = "9007199254740993"
	params := appserverMCPElicitationParams(&mcp.MCPElicitationRequest{
		ServerName:      "docs",
		ThreadID:        "thread-1",
		Method:          "elicitation/create",
		Mode:            "form",
		Message:         "Pick a reference",
		RequestedSchema: appserverExactIntegerSchema(json.Number(reference)),
	})
	encoded, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	for _, key := range []string{"minimum", "maximum", "default"} {
		if !strings.Contains(string(encoded), `"`+key+`":`+reference) {
			t.Fatalf("%s lost its exact value: %s", key, encoded)
		}
	}
	if strings.Contains(string(encoded), "9007199254740992") {
		t.Fatalf("wire form rounded the exact bound: %s", encoded)
	}
}

// TestAppserverMCPElicitationSubmitsExactIntegerDefaultLikeRust accepts the
// reviewed form's exact default: the content returned to the MCP server keeps
// the submitted integer token instead of a rounded float.
func TestAppserverMCPElicitationSubmitsExactIntegerDefaultLikeRust(t *testing.T) {
	const reference = "9007199254740993"
	broker := NewServerRequestBroker()
	broker.SetSink(ServerRequestSinkFunc(func(request *ServerRequest) {
		if request.Method != ServerRequestMCPElicitation {
			t.Fatalf("method = %s", request.Method)
		}
		// The client's own JSON carries the exact integer token, so the
		// response decoder (not the test) must keep it exact.
		_, _ = broker.Resolve(OK(request.ID, json.RawMessage(`{"action":"accept","content":{"name":"John Doe","reference":9007199254740993}}`)))
	}))
	profile := sandbox.FullAccessPermissionProfile()
	handler := &appserverMCPElicitationHandler{
		broker: broker,
		authority: func(string, string, string, string, string) mcpElicitationAuthority {
			return mcpElicitationAuthority{
				ApprovalPolicy:    sandbox.ApprovalNever,
				ApprovalsReviewer: "user",
				PermissionProfile: &profile,
			}
		},
	}
	handler.EnableFullAccessFormInput()
	response, err := handler.HandleMCPElicitation(context.Background(), &mcp.MCPElicitationRequest{
		ServerName:      "docs",
		ThreadID:        "thread-1",
		Method:          "elicitation/create",
		Mode:            "form",
		Message:         "Pick a reference",
		RequestedSchema: appserverExactIntegerSchema(json.Number(reference)),
	})
	if err != nil {
		t.Fatalf("HandleMCPElicitation() error = %v", err)
	}
	if response == nil || response.Action != mcp.MCPElicitationActionAccept {
		t.Fatalf("response = %#v, want accepted", response)
	}
	encoded, err := json.Marshal(response.Content)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if !strings.Contains(string(encoded), `"reference":`+reference) {
		t.Fatalf("submitted content = %s, want the exact integer", encoded)
	}
}
