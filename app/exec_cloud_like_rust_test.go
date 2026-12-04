package app

// Rust #65586: `codex exec --cloud` submits a prompt to the hosted Cloud
// backend, streams the same exec events as the remote path, recovers a reply
// whose item completion went missing, and never rewrites the last-message file
// of a failed submission.

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex_go/appserver"
	"codex_go/auth"
	"codex_go/cli"
	"codex_go/cloudbackend"
	"codex_go/cloudclient"
	codexexec "codex_go/exec"
	"codex_go/turn"
)

// Mirrors Rust cli_tests::cloud_exec_rejects_unsupported_options_before_starting_a_thread.
func TestCloudExecRejectsUnsupportedOptionsLikeRust(t *testing.T) {
	cases := []struct {
		name   string
		parsed *cli.Parsed
	}{
		{name: "ephemeral", parsed: &cli.Parsed{Command: cli.CommandExec, Exec: cli.ExecOptions{Cloud: true, Ephemeral: true}}},
		{name: "review", parsed: &cli.Parsed{Command: cli.CommandExec, Exec: cli.ExecOptions{Cloud: true, Subcommand: "review"}}},
		{name: "fork", parsed: &cli.Parsed{Command: cli.CommandExec, Exec: cli.ExecOptions{Cloud: true, Subcommand: "fork"}}},
		{name: "resume with environment", parsed: &cli.Parsed{Command: cli.CommandExec, Exec: cli.ExecOptions{Cloud: true, Subcommand: "resume", CloudEnvironment: "saved"}}},
		{name: "remote", parsed: &cli.Parsed{Command: cli.CommandExec, Exec: cli.ExecOptions{Cloud: true, Remote: "unix://"}}},
		{name: "local permissions", parsed: &cli.Parsed{Command: cli.CommandExec, Exec: cli.ExecOptions{Cloud: true, Shared: cli.SharedOptions{Sandbox: "read-only"}}}},
		{name: "unsupported override", parsed: &cli.Parsed{Command: cli.CommandExec, Exec: cli.ExecOptions{Cloud: true, ConfigOverrides: []string{"approval_policy=never"}}}},
		{name: "environment without cloud", parsed: &cli.Parsed{Command: cli.CommandExec, Exec: cli.ExecOptions{CloudEnvironment: "saved"}}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if err := validateCloudExecOptions(testCase.parsed); err == nil {
				t.Fatalf("validateCloudExecOptions(%#v) = nil, want an error", testCase.parsed.Exec)
			}
		})
	}
	allowed := &cli.Parsed{Command: cli.CommandExec, Exec: cli.ExecOptions{Cloud: true, ConfigOverrides: []string{"model=gpt-5.6-sol"}}}
	if err := validateCloudExecOptions(allowed); err != nil {
		t.Fatalf("model override rejected: %v", err)
	}
}

// Mirrors Rust features::cloud_exec_preserves_chatgpt_login_when_an_api_key_is_exported:
// the Cloud path reads the saved ChatGPT login instead of the exported key, so a
// rejected run leaves auth.json untouched.
func TestCloudExecPreservesChatGPTLoginLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_API_KEY", "test-api-key")
	saved := auth.AuthDotJSON{
		AuthMode: "chatgpt",
		Tokens: map[string]any{
			"access_token":       "test-access-token",
			"account_id":         "test-workspace",
			"chatgpt_account_id": "test-workspace",
			"id_token":           "test-id-token",
			"refresh_token":      "test-refresh-token",
		},
	}
	if err := auth.NewStore(home).Save(saved); err != nil {
		t.Fatalf("Save auth: %v", err)
	}
	before, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		t.Fatalf("read auth.json: %v", err)
	}
	parsed := &cli.Parsed{Command: cli.CommandExec, Exec: cli.ExecOptions{
		Cloud:            true,
		SkipGitRepoCheck: true,
		Subcommand:       "resume",
		Resume:           cli.ExecResumeOptions{SessionID: "invalid-id", Prompt: "hello"},
	}}
	var stdout, stderr bytes.Buffer
	handled, runErr := runCloudExecRequest(context.Background(), parsed, strings.NewReader(""), &stdout, &stderr)
	if !handled {
		t.Fatal("runCloudExecRequest() did not handle --cloud")
	}
	if runErr == nil || !strings.Contains(runErr.Error(), "remote resume requires a thread UUID") {
		t.Fatalf("run error = %v, want the resume UUID rejection", runErr)
	}
	after, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		t.Fatalf("re-read auth.json: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("cloud exec rewrote the saved ChatGPT login")
	}
}

// Mirrors Rust remote_tests::cloud_exec_only_replaces_output_after_recovering_the_completed_turn.
func TestCloudExecRecoversReplyAndPreservesLastMessageOnFailureLikeRust(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		history     bool
		rejection   int
		wantOutput  string
		wantError   string
		checkThread bool
	}{
		{name: "history available", history: true, wantOutput: "Hello!"},
		{name: "history unavailable", wantOutput: "previous output", wantError: "thread/items/list failed during turn completion"},
		{name: "invalid params rejection", rejection: -32602, wantOutput: "previous output", wantError: "request failed"},
		{name: "server rejection", rejection: -32000, wantOutput: "previous output", wantError: "Check Cloud thread", checkThread: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "last-message")
			if err := os.WriteFile(path, []byte("previous output"), 0o600); err != nil {
				t.Fatalf("seed last message: %v", err)
			}
			requester := newCloudExecRequester(testCase.history, testCase.rejection)
			transport := newCloudAppServerTransport(context.Background(), requester)
			defer transport.close()
			client := &remoteAppServerTUIClient{transport: transport, threadParamsMode: ThreadParamsModeCloud, execClient: true}
			if err := client.initialize(context.Background()); err != nil {
				t.Fatalf("initialize() error = %v", err)
			}
			var stdout, stderr bytes.Buffer
			renderer := codexexec.NewRemoteTurnRenderer(&stdout, &stderr, true, "never", path)
			err := runCloudExecTurn(context.Background(), client, renderer, &stderr, "", "", turn.TurnStartParams{
				TurnTrigger:         "exec",
				ClientUserMessageID: "client-message",
				Input:               []turn.TurnUserInput{{Type: "text", Text: "Say hello"}},
			})
			if testCase.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.wantError) {
					t.Fatalf("run error = %v, want %q", err, testCase.wantError)
				}
			} else if err != nil {
				t.Fatalf("run error = %v", err)
			}
			// Only a non-preflight rejection keeps the Cloud retry context.
			if got := strings.Contains(errText(err), "Check Cloud thread"); got != testCase.checkThread {
				t.Fatalf("run error = %v, Check Cloud thread = %v, want %v", err, got, testCase.checkThread)
			}
			output, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatalf("read last message: %v", readErr)
			}
			if string(output) != testCase.wantOutput {
				t.Fatalf("last message = %q, want %q", string(output), testCase.wantOutput)
			}
			// Cloud repeats turn/started for the admitted turn; the stream keeps
			// one, and a recovered agent message is emitted exactly once.
			wantStarted := 0
			if testCase.rejection == 0 {
				wantStarted = 1
			}
			if got := strings.Count(stdout.String(), `"type":"turn.started"`); got != wantStarted {
				t.Fatalf("turn.started events = %d, want %d: %s", got, wantStarted, stdout.String())
			}
			if testCase.history {
				if got := strings.Count(stdout.String(), `"text":"Hello!"`); got != 1 {
					t.Fatalf("recovered agent messages = %d, want 1: %s", got, stdout.String())
				}
			}
		})
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// newCloudExecRequester scripts one Cloud thread start, one turn start, and the
// completion notifications of the admitted turn.
func newCloudExecRequester(history bool, rejection int) *cloudExecRequester {
	requester := &cloudExecRequester{
		notifications: make(chan cloudbackend.Notification, 8),
		history:       history,
		rejection:     rejection,
	}
	return requester
}

type cloudExecRequester struct {
	notifications chan cloudbackend.Notification
	history       bool
	rejection     int
	methods       []appserver.Method
	admitted      []turn.TurnStartParams
	environment   *cloudclient.EnvironmentSelection
	closed        bool
}

func (f *cloudExecRequester) Request(_ context.Context, method appserver.Method, params json.RawMessage) (json.RawMessage, *cloudbackend.RPCError) {
	f.methods = append(f.methods, method)
	switch method {
	case appserver.MethodInitialize:
		return json.RawMessage(`{"userAgent":"codex-cloud","platformFamily":"unix","platformOs":"linux"}`), nil
	case appserver.MethodThreadStart:
		return json.RawMessage(`{"thread":{"id":"thread-1","sessionId":"thread-1","preview":"","ephemeral":false,"modelProvider":"openai","createdAt":0,"updatedAt":0,"historyMode":"paginated","status":{"type":"idle"},"cwd":"/workspace","cliVersion":"","source":"cli","turns":[]},"model":"gpt-5.6-sol","modelProvider":"openai","cwd":"/workspace","approvalPolicy":"never","approvalsReviewer":"user","sandbox":{"type":"readOnly"}}`), nil
	case appserver.MethodTurnStart:
		if f.rejection != 0 {
			return nil, &cloudbackend.RPCError{Code: f.rejection, Message: "request failed"}
		}
		go f.emitTurn(f.rejection)
		return json.RawMessage(`{"turn":{"id":"turn-1","items":[],"itemsView":"notLoaded","status":"inProgress"}}`), nil
	case appserver.MethodThreadItemsList:
		if !f.history {
			return nil, &cloudbackend.RPCError{Code: -32603, Message: "history unavailable"}
		}
		return json.RawMessage(`{"data":[{"turnId":"turn-1","item":{"id":"item-1","type":"agentMessage","text":"Hello!","createdAt":0}}]}`), nil
	}
	return nil, &cloudbackend.RPCError{Code: -32601, Message: "Method not found"}
}

func (f *cloudExecRequester) emitTurn(int) {
	f.notifications <- cloudbackend.Notification{
		Method: appserver.NotificationTurnStarted,
		Params: map[string]any{
			"threadId": "thread-1",
			"turn":     map[string]any{"id": "turn-1", "items": []any{}, "itemsView": "notLoaded", "status": "inProgress"},
		},
	}
	f.notifications <- cloudbackend.Notification{
		Method: appserver.NotificationTurnStarted,
		Params: map[string]any{
			"threadId": "thread-1",
			"turn":     map[string]any{"id": "turn-1", "items": []any{}, "itemsView": "notLoaded", "status": "inProgress"},
		},
	}
	time.Sleep(10 * time.Millisecond)
	f.notifications <- cloudbackend.Notification{
		Method: appserver.NotificationTurnCompleted,
		Params: map[string]any{
			"threadId": "thread-1",
			"turn": map[string]any{
				"id":        "turn-1",
				"items":     []any{},
				"itemsView": "notLoaded",
				"status":    "completed",
			},
		},
	}
}

func (f *cloudExecRequester) SubmitUserMessage(_ context.Context, params turn.TurnStartParams) (cloudbackend.CloudUserMessageReceipt, *cloudbackend.RPCError) {
	f.admitted = append(f.admitted, params)
	return cloudbackend.CloudUserMessageReceipt{Kind: cloudbackend.CloudUserMessageSteered, Turn: &appserver.Turn{ID: params.ClientUserMessageID}}, nil
}

func (f *cloudExecRequester) Notifications() <-chan cloudbackend.Notification {
	return f.notifications
}

func (f *cloudExecRequester) AnswerServerRequest(string) error { return nil }

func (f *cloudExecRequester) SetEnvironmentSelection(environment *cloudclient.EnvironmentSelection) {
	f.environment = environment
}

func (f *cloudExecRequester) ListSavedEnvironments(context.Context) ([]cloudclient.SavedEnvironment, error) {
	return nil, nil
}

func (f *cloudExecRequester) Close() { f.closed = true }
