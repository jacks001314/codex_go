package appserver

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/tool"
	"codex_go/turn"
)

func newSandboxRetryRouter(t *testing.T) (*RuntimeRouter, string) {
	t.Helper()
	home := t.TempDir()
	cwd := t.TempDir()
	if err := os.WriteFile(config.ConfigPath(home), []byte("model = \"gpt-test\"\napproval_policy = \"on-request\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile config error = %v", err)
	}
	router := NewDefaultRuntimeRouterWithOptions(session.NewStore(home), home, &RuntimeRouterOptions{})
	t.Cleanup(func() { _ = router.Close() })
	params := &turn.TurnStartParams{ThreadID: "thread-retry", CWD: cwd, Model: "gpt-test"}
	if err := router.threads.RegisterTurn("thread-retry", "turn-retry", nil, 0, params); err != nil {
		t.Fatalf("RegisterTurn() error = %v", err)
	}
	return router, cwd
}

// retryShellRequest is the escalated re-attempt the executor hands to the
// approval callback after the sandbox denied the command.
func retryShellRequest(cwd string) *tool.ShellRequest {
	return &tool.ShellRequest{
		Command:            []string{"git", "fetch", "origin", "main"},
		HookCommand:        "git fetch origin main",
		CWD:                cwd,
		SandboxPermissions: sandbox.SandboxPermissionsRequireEscalated,
		ApprovalRequired:   true,
		ApprovalReason:     sandboxDenialRetryReasonForTest,
		Justification:      sandboxDenialRetryReasonForTest,
		SandboxDenialRetry: true,
	}
}

// awaitApproval runs one approval and returns the request the client received.
func awaitApproval(t *testing.T, runtime *RuntimeRouter, requests chan *ServerRequest, run func() (tool.ShellApprovalDecision, error)) *CommandExecutionRequestApprovalParams {
	t.Helper()
	decisionCh := make(chan tool.ShellApprovalDecision, 1)
	errCh := make(chan error, 1)
	go func() {
		decision, err := run()
		decisionCh <- decision
		errCh <- err
	}()
	var request *ServerRequest
	select {
	case request = <-requests:
	case <-time.After(2 * time.Second):
		t.Fatal("approval request was not delivered")
	}
	params, ok := request.Params.(*CommandExecutionRequestApprovalParams)
	if !ok {
		t.Fatalf("params type = %T", request.Params)
	}
	if _, err := runtime.requireServerRequests().Resolve(OK(request.ID, &CommandExecutionRequestApprovalResponse{Decision: CommandExecutionApprovalDecline})); err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	select {
	case <-decisionCh:
		if err := <-errCh; err != nil {
			t.Fatalf("approval error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("approval did not resolve")
	}
	return params
}

// Rust #67933: every retry that removes the sandbox reviews the same command
// item under a fresh `sandbox-retry:` approval id.
func TestSandboxRetryApprovalsUseDistinctIDsLikeRust(t *testing.T) {
	router, cwd := newSandboxRetryRouter(t)
	requests := make(chan *ServerRequest, 4)
	router.SetServerRequestSink(ServerRequestSinkFunc(func(request *ServerRequest) { requests <- request }))
	approval := router.shellApprovalForTurn("thread-retry", "turn-retry", false)

	seen := map[string]bool{}
	for attempt := 0; attempt < 2; attempt++ {
		request := retryShellRequest(cwd)
		params := awaitApproval(t, router, requests, func() (tool.ShellApprovalDecision, error) {
			return approval(context.Background(), &tool.ShellApprovalRequest{
				Request:    request,
				Invocation: &tool.Invocation{CallID: "call-retry"},
			})
		})
		if params.ApprovalID == nil || !strings.HasPrefix(*params.ApprovalID, sandboxRetryApprovalPrefix) {
			t.Fatalf("approval id = %#v, want a %q-prefixed retry id", params.ApprovalID, sandboxRetryApprovalPrefix)
		}
		if params.ItemID != "call-retry" {
			t.Fatalf("item id = %q, want the reviewed command item", params.ItemID)
		}
		seen[*params.ApprovalID] = true
	}
	if len(seen) != 2 {
		t.Fatalf("retry approval ids = %#v, want one per attempt", seen)
	}
}

// Rust #67933: a session-wide approval of the escalated command still leaves the
// retry to a fresh decision, while an ordinary approval keeps using the cache.
func TestSandboxRetryIgnoresSessionApprovalLikeRust(t *testing.T) {
	router, cwd := newSandboxRetryRouter(t)
	requests := make(chan *ServerRequest, 4)
	router.SetServerRequestSink(ServerRequestSinkFunc(func(request *ServerRequest) { requests <- request }))
	approval := router.shellApprovalForTurn("thread-retry", "turn-retry", false)

	remembered := retryShellRequest(cwd)
	router.rememberCommandApprovalForSession("thread-retry", remembered)
	if !router.commandApprovalForSession("thread-retry", remembered) {
		t.Fatal("fixture did not record the session approval")
	}

	plain := retryShellRequest(cwd)
	plain.SandboxDenialRetry = false
	decision, err := approval(context.Background(), &tool.ShellApprovalRequest{
		Request:    plain,
		Invocation: &tool.Invocation{CallID: "call-plain"},
	})
	if err != nil {
		t.Fatalf("plain approval error = %v", err)
	}
	if !decision.Approved || !decision.AllowSession {
		t.Fatalf("plain decision = %#v, want the session approval to cover it", decision)
	}
	select {
	case request := <-requests:
		t.Fatalf("plain approval reached the client: %#v", request.Method)
	default:
	}

	params := awaitApproval(t, router, requests, func() (tool.ShellApprovalDecision, error) {
		return approval(context.Background(), &tool.ShellApprovalRequest{
			Request:    remembered,
			Invocation: &tool.Invocation{CallID: "call-retry"},
		})
	})
	if params.ApprovalID == nil || !strings.HasPrefix(*params.ApprovalID, sandboxRetryApprovalPrefix) {
		t.Fatalf("retry approval id = %#v", params.ApprovalID)
	}
}

// Rust #67933: the permission hook sees that the review asks for escalated
// permissions instead of the sandboxed default.
func TestSandboxRetryPermissionHookSeesEscalationLikeRust(t *testing.T) {
	escalated := shellPermissionRequestToolInput(&tool.ShellRequest{
		HookCommand:        "git fetch origin main",
		Justification:      sandboxDenialRetryReasonForTest,
		SandboxPermissions: sandbox.SandboxPermissionsRequireEscalated,
	})
	if got := escalated["sandbox_permissions"]; got != string(sandbox.SandboxPermissionsRequireEscalated) {
		t.Fatalf("hook sandbox_permissions = %#v", got)
	}
	sandboxed := shellPermissionRequestToolInput(&tool.ShellRequest{
		HookCommand:        "git fetch origin main",
		SandboxPermissions: sandbox.SandboxPermissionsUseDefault,
	})
	if _, present := sandboxed["sandbox_permissions"]; present {
		t.Fatalf("sandboxed request reported sandbox_permissions: %#v", sandboxed)
	}
}
