package tool

import (
	"context"
	"strings"
	"testing"

	"codex_go/sandbox"
)

// hookIdentityTestExecutor reports the hook identity of a call without running
// one, so the block-message path sees the same names dispatch produces.
type hookIdentityTestExecutor struct {
	*ExecutorFunc
	toolName *HookToolName
}

func (e *hookIdentityTestExecutor) PreToolUsePayload(invocation *Invocation) (*PreToolUsePayload, bool) {
	return &PreToolUsePayload{
		ToolName:  e.toolName,
		ToolInput: functionHookInput(invocation.Payload.Arguments),
	}, true
}

func blockingPreToolUseTestHooks(reason string) *fakeToolHooks {
	return &fakeToolHooks{pre: &PreToolUseHookOutcome{Blocked: true, BlockReason: reason}}
}

// Rust #66517: a denied shell or patch hook keeps the reason in the tool output
// but no longer echoes the blocked input.
func TestPreToolUseBlockMessageOmitsTheBlockedInputLikeRust(t *testing.T) {
	cases := []struct {
		name     string
		toolName *HookToolName
		reason   string
		want     string
	}{
		{
			name:     "shell",
			toolName: BashHookToolName(),
			reason:   "no destructive commands",
			want:     "Command blocked by PreToolUse hook: no destructive commands",
		},
		{
			name:     "patch",
			toolName: ApplyPatchHookToolName(),
			reason:   "no secret edits",
			want:     "Command blocked by PreToolUse hook: no secret edits",
		},
		{
			name:     "other tool",
			toolName: &HookToolName{Name: "spawn_agent", MatcherAliases: []string{"Agent"}},
			reason:   "no subagents",
			want:     "Tool call blocked by PreToolUse hook: no subagents. Tool: spawn_agent",
		},
		{
			name:     "missing reason",
			toolName: BashHookToolName(),
			want:     "Command blocked by PreToolUse hook: blocked by hook",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := PreToolUseBlockMessage(testCase.toolName, testCase.reason); got != testCase.want {
				t.Fatalf("PreToolUseBlockMessage() = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestBlockedShellAndPatchHooksKeepTheReasonWithoutTheInputLikeRust(t *testing.T) {
	const command = "rm -rf /tmp/secret"
	cases := []struct {
		name      string
		toolName  ToolName
		arguments string
		identity  *HookToolName
	}{
		{
			name:      "shell",
			toolName:  PlainName(DefaultExecCommandToolName),
			arguments: `{"cmd":"` + command + `"}`,
			identity:  BashHookToolName(),
		},
		{
			name:      "patch",
			toolName:  PlainName(DefaultApplyPatchToolName),
			arguments: `*** Begin Patch` + "\n" + `*** Update File: ` + command,
			identity:  ApplyPatchHookToolName(),
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			registry := NewRegistry()
			if err := registry.Register(&hookIdentityTestExecutor{
				ExecutorFunc: NewExecutorFunc(Spec{Name: testCase.toolName}, func(context.Context, *Invocation) (*Output, error) {
					t.Fatal("a blocked call reached its executor")
					return nil, nil
				}),
				toolName: testCase.identity,
			}); err != nil {
				t.Fatalf("register: %v", err)
			}
			router := NewRouter(registry)
			output, err := router.DispatchWithHooks(context.Background(), &Invocation{
				CallID:   "call-blocked",
				ToolName: testCase.toolName,
				Payload:  Payload{Kind: PayloadFunction, Arguments: testCase.arguments},
			}, blockingPreToolUseTestHooks("no destructive commands"))
			if output != nil {
				t.Fatalf("output = %#v, want the block rejection", output)
			}
			if err == nil || !strings.Contains(err.Error(), "Command blocked by PreToolUse hook: no destructive commands") {
				t.Fatalf("error = %v, want the hook reason", err)
			}
			if strings.Contains(err.Error(), command) {
				t.Fatalf("blocked input echoed in the tool output: %v", err)
			}
			if strings.Contains(err.Error(), "Tool: ") {
				t.Fatalf("shell and patch denials keep Rust's command wording: %v", err)
			}
		})
	}
}

// The shell executor supplies the Bash hook identity, so its denials reach the
// same message path.
func TestShellExecutorBlockMessageDropsTheCommandLikeRust(t *testing.T) {
	const command = "rm -rf /tmp/secret"
	executor := NewShellExecutor(&ShellExecutorOptions{
		Validation: ShellValidationOptions{CWD: t.TempDir(), ApprovalPolicy: sandbox.ApprovalOnRequest},
	})
	registry := NewRegistry()
	if err := registry.Register(NewExecutorFunc(Spec{Name: PlainName(DefaultExecCommandToolName)}, executor.Execute)); err != nil {
		t.Fatalf("register: %v", err)
	}
	_, err := NewRouter(registry).DispatchWithHooks(context.Background(), &Invocation{
		CallID:   "call-shell",
		ToolName: PlainName(DefaultExecCommandToolName),
		Payload:  Payload{Kind: PayloadFunction, Arguments: `{"cmd":"` + command + `"}`},
	}, blockingPreToolUseTestHooks("no destructive commands"))
	if err == nil || FromError(err) == nil {
		t.Fatalf("error = %v, want a model-facing rejection", err)
	}
	if strings.Contains(err.Error(), command) {
		t.Fatalf("blocked command echoed in the shell output: %v", err)
	}
}
