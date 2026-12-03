package mcp

import (
	"context"
	"testing"

	"codex_go/apps"
	"codex_go/sandbox"
)

type stubConversationStore struct{}

func (stubConversationStore) Contains(string, MCPToolApprovalKey) bool { return false }

func (stubConversationStore) Save(context.Context, string, MCPToolApprovalKey) error { return nil }

func conversationGrantInput() MCPConversationGrantEligibility {
	key := MCPToolApprovalKey{Server: "codex_apps", Tool: "search", ConnectorID: "connector", LinkID: "link"}
	return MCPConversationGrantEligibility{
		Store:                       stubConversationStore{},
		Key:                         &key,
		Server:                      "codex_apps",
		Mode:                        apps.AppToolApprovalAuto,
		ConnectorID:                 "connector",
		LinkID:                      "link",
		ElicitationAllowed:          true,
		ApprovalPolicy:              sandbox.ApprovalOnRequest,
		PolicyAllowsMCPElicitations: true,
	}
}

// Mirrors Rust #65348's permits_prompt half of mcp_tool_approval_policy.
func TestMCPToolApprovalPermitsPromptLikeRust(t *testing.T) {
	cases := []struct {
		name        string
		policy      sandbox.AskForApproval
		elicitation bool
		want        bool
	}{
		{"never", sandbox.ApprovalNever, true, false},
		{"on-request", sandbox.ApprovalOnRequest, false, true},
		{"unless-trusted", sandbox.ApprovalUnlessTrusted, false, true},
		{"granular with mcp elicitations", sandbox.ApprovalGranular, true, true},
		{"granular without mcp elicitations", sandbox.ApprovalGranular, false, false},
	}
	for _, testCase := range cases {
		if got := MCPToolApprovalPermitsPrompt(testCase.policy, testCase.elicitation); got != testCase.want {
			t.Fatalf("%s: permits prompt = %v, want %v", testCase.name, got, testCase.want)
		}
	}
}

// Mirrors Rust #65348: only a host-owned app tool in Auto mode, on a store-backed
// live thread whose prompt may run and that resolved both a connector and an
// account link, may reuse or save a conversation grant.
func TestMCPConversationGrantEligibilityLikeRust(t *testing.T) {
	if !MCPConversationGrantEligible(conversationGrantInput()) {
		t.Fatal("eligible call was rejected")
	}

	cases := map[string]func(*MCPConversationGrantEligibility){
		"no store":        func(input *MCPConversationGrantEligibility) { input.Store = nil },
		"no key":          func(input *MCPConversationGrantEligibility) { input.Key = nil },
		"elicitation off": func(input *MCPConversationGrantEligibility) { input.ElicitationAllowed = false },
		"prompt mode":     func(input *MCPConversationGrantEligibility) { input.Mode = apps.AppToolApprovalPrompt },
		"never policy":    func(input *MCPConversationGrantEligibility) { input.ApprovalPolicy = sandbox.ApprovalNever },
		"granular denial": func(input *MCPConversationGrantEligibility) {
			input.ApprovalPolicy = sandbox.ApprovalGranular
			input.PolicyAllowsMCPElicitations = false
		},
		"not codex apps": func(input *MCPConversationGrantEligibility) { input.Server = "my_mcp_server" },
		"no connector":   func(input *MCPConversationGrantEligibility) { input.ConnectorID = "  " },
		"no link":        func(input *MCPConversationGrantEligibility) { input.LinkID = "" },
	}
	for name, mutate := range cases {
		input := conversationGrantInput()
		mutate(&input)
		if MCPConversationGrantEligible(input) {
			t.Fatalf("%s: call was accepted as grant-eligible", name)
		}
	}
}
