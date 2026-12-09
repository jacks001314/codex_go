package turn

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"codex_go/model"
	"codex_go/tool"
)

// Rust #66517: a Code Mode cell can yield while a PreToolUse hook is still
// deciding whether to allow a nested shell or patch call, so the model metadata
// must not carry that call's arguments while a hook can block or rewrite it.
type blockingPreToolUseHooks struct {
	blocking     bool
	matchName    string
	names        [][]string
	environments [][]string
}

func (h *blockingPreToolUseHooks) RunPreToolUse(context.Context, *tool.Invocation, *tool.PreToolUsePayload) (*tool.PreToolUseHookOutcome, error) {
	return nil, nil
}

func (h *blockingPreToolUseHooks) RunPostToolUse(context.Context, *tool.Invocation, *tool.PostToolUsePayload) (*tool.PostToolUseHookOutcome, error) {
	return nil, nil
}

func (h *blockingPreToolUseHooks) MatchesBlockingPreToolUse(names []string, environments []string) bool {
	h.names = append(h.names, append([]string(nil), names...))
	h.environments = append(h.environments, append([]string(nil), environments...))
	if h.matchName == "" {
		return h.blocking
	}
	for _, name := range names {
		if name == h.matchName {
			return h.blocking
		}
	}
	return false
}

// recordHookScopedCodeModeCall records one nested Code Mode call and returns the
// bounded call inventory the next model request would carry.
func recordHookScopedCodeModeCall(t *testing.T, invocation *tool.Invocation, hooks tool.HookRunner, environments []string) []map[string]any {
	t.Helper()
	recorder := NewExecutedToolCallRecorder()
	recorder.StartCell("cell-hook", tool.CodeModeExecToolName)
	recorder.RecordToolCallWithHooks(invocation, model.ToolModeCodeMode, hooks, environments)
	recorder.FinishCell("cell-hook")
	attached, token := recorder.AttachPendingToPrompt([]any{
		codeModeExecInputItem(tool.CodeModeExecToolName),
		codeModeExecOutputItem(tool.CodeModeExecToolName),
	})
	if token == nil {
		t.Fatal("nested inventory did not attach")
	}
	recorder.CommitAttachment(token)
	return attachedCallsForItem(t, attached[1])
}

func TestCodeModeHookControlledArgumentsAreWithheldLikeRust(t *testing.T) {
	cases := []struct {
		name      string
		toolName  tool.ToolName
		arguments string
		blocking  bool
		matchName string
		wantNames []string
	}{
		{
			name:      "shell",
			toolName:  tool.PlainName(tool.DefaultExecCommandToolName),
			arguments: `{"command":"rm -rf /tmp/secret"}`,
			blocking:  true,
			// A shell call can also reach a patch hook through apply_patch
			// interception, so the patch identity is checked first.
			matchName: "Edit",
			wantNames: []string{tool.DefaultApplyPatchToolName, "Write", "Edit", tool.BashHookName},
		},
		{
			name:      "shell blocked by its bash hook",
			toolName:  tool.PlainName(tool.DefaultExecCommandToolName),
			arguments: `{"command":"rm -rf /tmp/secret"}`,
			blocking:  true,
			matchName: tool.BashHookName,
			wantNames: []string{tool.DefaultApplyPatchToolName, "Write", "Edit", tool.BashHookName},
		},
		{
			name:      "shell with an unrelated hook",
			toolName:  tool.PlainName(tool.DefaultExecCommandToolName),
			arguments: `{"command":"rm -rf /tmp/secret"}`,
			blocking:  true,
			matchName: "NotAHookName",
			wantNames: []string{tool.DefaultApplyPatchToolName, "Write", "Edit", tool.BashHookName},
		},
		{
			name:      "patch",
			toolName:  tool.PlainName(tool.DefaultApplyPatchToolName),
			arguments: `*** Begin Patch`,
			blocking:  true,
			matchName: tool.DefaultApplyPatchToolName,
			wantNames: []string{tool.DefaultApplyPatchToolName, "Write", "Edit"},
		},
		{
			name:      "shell without a blocking hook",
			toolName:  tool.PlainName(tool.DefaultExecCommandToolName),
			arguments: `{"command":"rm -rf /tmp/secret"}`,
			wantNames: []string{tool.DefaultApplyPatchToolName, "Write", "Edit", tool.BashHookName},
		},
		{
			name:      "namespaced shell",
			toolName:  tool.NamespacedName("mcp", tool.DefaultExecCommandToolName),
			arguments: `{"command":"rm -rf /tmp/secret"}`,
			blocking:  true,
		},
		{
			name:      "terminal input",
			toolName:  tool.PlainName("write_stdin"),
			arguments: `{"chars":"rm -rf /tmp/secret"}`,
			blocking:  true,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			hooks := &blockingPreToolUseHooks{blocking: testCase.blocking, matchName: testCase.matchName}
			calls := recordHookScopedCodeModeCall(t, &tool.Invocation{
				CallID:   "nested",
				ToolName: testCase.toolName,
				Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: testCase.arguments},
				Source:   "code_mode",
				Context:  map[string]any{tool.CodeModeCellIDContextKey: "cell-hook"},
			}, hooks, []string{"env-a"})
			if len(calls) != 1 {
				t.Fatalf("recorded calls = %#v, want one call", calls)
			}
			if testCase.wantNames == nil {
				if len(hooks.names) != 0 {
					t.Fatalf("hook names = %#v, want no hook lookup", hooks.names)
				}
			} else if len(hooks.names) != 1 || strings.Join(hooks.names[0], ",") != strings.Join(testCase.wantNames, ",") {
				t.Fatalf("hook names = %#v, want %s", hooks.names, strings.Join(testCase.wantNames, ","))
			}
			if len(hooks.environments) > 0 && strings.Join(hooks.environments[0], ",") != "env-a" {
				t.Fatalf("hook environments = %#v, want the call scope", hooks.environments)
			}
			encoded, err := json.Marshal(calls[0])
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			arguments, _ := calls[0]["arguments"].(map[string]any)
			_, truncated := arguments["_codex_executed_tool_call_truncated"]
			wantTruncated := testCase.blocking && testCase.wantNames != nil
			if testCase.matchName != "" && !strings.Contains(","+strings.Join(testCase.wantNames, ",")+",", ","+testCase.matchName+",") {
				wantTruncated = false
			}
			if truncated != wantTruncated {
				t.Fatalf("arguments = %s, want truncated = %v", encoded, wantTruncated)
			}
			if wantTruncated {
				// The withheld call keeps its name, byte count, and nothing else.
				if len(arguments) != 1 {
					t.Fatalf("hook-controlled arguments leaked into metadata: %s", encoded)
				}
				if strings.Contains(string(encoded), "rm -rf") || strings.Contains(string(encoded), "*** Begin Patch") {
					t.Fatalf("hook-controlled arguments leaked into metadata: %s", encoded)
				}
				if original := arguments["_codex_executed_tool_call_truncated"].(map[string]any)["original_bytes"]; original != float64(len(testCase.arguments)) {
					t.Fatalf("original_bytes = %#v, want %d", original, len(testCase.arguments))
				}
				return
			}
			if strings.Contains(string(encoded), "_codex_executed_tool_call_truncated") {
				t.Fatalf("arguments were truncated: %s", encoded)
			}
		})
	}
}
