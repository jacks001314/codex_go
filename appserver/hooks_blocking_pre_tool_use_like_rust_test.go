package appserver

import (
	"testing"

	"codex_go/tool"
)

// Rust #66517 `Hooks::has_blocking_pre_tool_use`: only a matching synchronous
// PreToolUse handler can still deny or rewrite a call, so only its presence
// keeps the call's arguments out of model metadata.
func TestHasBlockingPreToolUseMatchLikeRust(t *testing.T) {
	cases := []struct {
		name      string
		hooks     []HookMetadata
		toolNames []string
		want      bool
	}{
		{
			name:      "sync alias match",
			hooks:     []HookMetadata{hookRunnerMetadata("alias", HookEventPreToolUse, "Write|Edit", 0)},
			toolNames: []string{tool.DefaultApplyPatchToolName, "Write", "Edit"},
			want:      true,
		},
		{
			name:      "async handler cannot control the call",
			hooks:     []HookMetadata{asyncHookRunnerMetadata(hookRunnerMetadata("async", HookEventPreToolUse, "Edit", 0))},
			toolNames: []string{tool.DefaultApplyPatchToolName, "Write", "Edit"},
		},
		{
			name:      "unmatched shell name for a patch call",
			hooks:     []HookMetadata{hookRunnerMetadata("shell", HookEventPreToolUse, "Bash", 0)},
			toolNames: []string{tool.DefaultApplyPatchToolName, "Write", "Edit"},
		},
		{
			name:      "disabled handler",
			hooks:     []HookMetadata{disabledHookMetadata(hookRunnerMetadata("disabled", HookEventPreToolUse, "Bash", 0))},
			toolNames: []string{tool.BashHookName},
		},
		{
			name:      "post hook only",
			hooks:     []HookMetadata{hookRunnerMetadata("post", HookEventPostToolUse, "Bash", 0)},
			toolNames: []string{tool.BashHookName},
		},
		{
			name:      "no names",
			hooks:     []HookMetadata{hookRunnerMetadata("all", HookEventPreToolUse, "", 0)},
			toolNames: nil,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			first := ""
			if len(testCase.toolNames) > 0 {
				first = testCase.toolNames[0]
			}
			if got := HasBlockingPreToolUseMatch(testCase.hooks, testCase.toolNames); got != testCase.want {
				t.Fatalf("HasBlockingPreToolUseMatch(%s) = %v, want %v", first, got, testCase.want)
			}
		})
	}
}

// The call's environment scope decides which environment-owned hooks apply,
// while host-local hooks stay eligible for every call.
func TestBlockingPreToolUseMatchHonorsTheCallEnvironmentScopeLikeRust(t *testing.T) {
	adapter := &ToolHookAdapter{
		Runner: NewHookRunner(),
		Hooks: []HookMetadata{
			environmentHookMetadata(hookRunnerMetadata("env", HookEventPreToolUse, "Bash", 0), "env-a"),
		},
	}
	if adapter.MatchesBlockingPreToolUse([]string{tool.BashHookName}, []string{"env-a"}) != true {
		t.Fatal("the owning environment hook did not match its own call")
	}
	if adapter.MatchesBlockingPreToolUse([]string{tool.BashHookName}, []string{"env-b"}) {
		t.Fatal("another environment's hook matched the call")
	}
}

func asyncHookRunnerMetadata(metadata HookMetadata) HookMetadata {
	metadata.ExecutionMode = HookExecutionAsync
	return metadata
}

func disabledHookMetadata(metadata HookMetadata) HookMetadata {
	metadata.Enabled = false
	return metadata
}

func environmentHookMetadata(metadata HookMetadata, environmentID string) HookMetadata {
	metadata.EnvironmentID = &environmentID
	return metadata
}
