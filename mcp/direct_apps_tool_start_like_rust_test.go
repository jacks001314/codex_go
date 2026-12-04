package mcp

import (
	"context"
	"errors"
	"testing"

	"codex_go/tool"
)

// TestDirectAppsToolStartObserverFiresAfterAdmissionLikeRust covers Rust
// #65560: only a direct, host-owned Apps call whose resolved resource URI is
// known and that passed admission reports a milestone, and it reports before
// the request reaches the MCP peer.
func TestDirectAppsToolStartObserverFiresAfterAdmissionLikeRust(t *testing.T) {
	const resourceURI = "sedent://apps/calendar/create_event"
	newExecutor := func(hostOwned bool, admission func(serverName string, toolName string, callID string) error, observer func(callID string, resourceURI string)) *ToolExecutor {
		return NewToolExecutor(&ToolExecutorOptions{
			Service:                     NewMCPService(nil),
			ServerName:                  "memory",
			HostOwnedApps:               hostOwned,
			ToolAdmission:               admission,
			DirectAppsToolStartObserver: observer,
			ToolInfo: &MCPToolInfo{
				Name:        "create_entities",
				InputSchema: map[string]any{"type": "object"},
				Meta:        map[string]any{MCPToolCodexAppsMetaKey: map[string]any{"resource_uri": resourceURI}},
			},
		})
	}
	invocation := func(source string) *tool.Invocation {
		return &tool.Invocation{
			CallID:   "call-apps",
			ToolName: tool.NamespacedName("memory", "create_entities"),
			Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"entities":[]}`},
			Source:   source,
		}
	}

	var reported []string
	record := func(callID string, uri string) { reported = append(reported, callID+" "+uri) }
	if _, err := newExecutor(true, nil, record).Execute(context.Background(), invocation("")); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if len(reported) != 1 || reported[0] != "call-apps "+resourceURI {
		t.Fatalf("reported = %#v", reported)
	}

	reported = nil
	if _, err := newExecutor(true, nil, record).Execute(context.Background(), invocation("direct_plaintext_message")); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if len(reported) != 1 {
		t.Fatalf("plaintext direct reported = %#v", reported)
	}

	reported = nil
	if _, err := newExecutor(false, nil, record).Execute(context.Background(), invocation("")); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if len(reported) != 0 {
		t.Fatalf("user-configured Apps server reported = %#v", reported)
	}

	reported = nil
	if _, err := newExecutor(true, nil, record).Execute(context.Background(), invocation(tool.InvocationSourceCodeMode)); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if len(reported) != 0 {
		t.Fatalf("Code Mode call reported = %#v", reported)
	}

	reported = nil
	denied := func(string, string, string) error { return errors.New("stale prepared call") }
	if _, err := newExecutor(true, denied, record).Execute(context.Background(), invocation("")); err == nil {
		t.Fatal("Execute() error = nil, want the admission denial")
	}
	if len(reported) != 0 {
		t.Fatalf("denied call reported = %#v", reported)
	}

	reported = nil
	withoutURI := NewToolExecutor(&ToolExecutorOptions{
		Service:                     NewMCPService(nil),
		ServerName:                  "memory",
		HostOwnedApps:               true,
		DirectAppsToolStartObserver: record,
		ToolInfo: &MCPToolInfo{
			Name:        "create_entities",
			InputSchema: map[string]any{"type": "object"},
			Meta:        map[string]any{MCPToolCodexAppsMetaKey: map[string]any{}},
		},
	})
	if _, err := withoutURI.Execute(context.Background(), invocation("")); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if len(reported) != 0 {
		t.Fatalf("call without a resource URI reported = %#v", reported)
	}
}
