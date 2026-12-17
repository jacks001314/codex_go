package execserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"codex_go/install"
	"codex_go/network"
	"codex_go/sandbox"
	"codex_go/utils"

	"github.com/coder/websocket"
)

const stdioInitialization = `{"id":0,"method":"initialize","params":{"clientName":"stdio-test"}}` + "\n" +
	`{"method":"initialized","params":{}}` + "\n"

func TestPrepareExecutorNetworkProxyValidatesCallbackParamsLikeRust(t *testing.T) {
	server := NewServer()
	zero := uint64(0)
	for _, test := range []struct {
		name   string
		params *ExecParams
		want   string
	}{
		{name: "zero-timeout", params: &ExecParams{ProcessID: "p", NetworkProxy: &RemoteNetworkProxyLaunchConfig{PolicyDecisionTimeoutMS: &zero}}, want: "network policy decision callback timeout must be nonzero"},
		{name: "empty-process", params: &ExecParams{NetworkProxy: &RemoteNetworkProxyLaunchConfig{PolicyDecisionTimeoutMS: uint64PtrForExecServerTest(1)}}, want: "callback-enabled process ID must be non-empty"},
		{name: "long-process", params: &ExecParams{ProcessID: strings.Repeat("p", MaxNetworkPolicyProcessIDBytes+1), NetworkProxy: &RemoteNetworkProxyLaunchConfig{PolicyDecisionTimeoutMS: uint64PtrForExecServerTest(1)}}, want: "callback-enabled process ID must be non-empty"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, _, _, err := server.prepareExecutorNetworkProxy(context.Background(), test.params)
			var failure *requestFailure
			if !errors.As(err, &failure) || failure.code != -32602 || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %#v", err)
			}
		})
	}
}

func TestPrepareExecutorNetworkProxyStartsExecutorLocalProxyAndClosesLikeRust(t *testing.T) {
	server := NewServer()
	environmentID := "remote-test"
	params := &ExecParams{
		ProcessID: "proxy-process",
		EnvPolicy: &ExecEnvPolicy{Inherit: "none", Set: map[string]string{"BASE": "kept"}},
		Env:       map[string]string{"HTTP_PROXY": "http://controller.invalid:9999"},
		Sandbox:   json.RawMessage(`{}`),
		NetworkProxy: &RemoteNetworkProxyLaunchConfig{
			Proxy:         RemoteNetworkProxyConfig{Enabled: true, EnableSOCKS5: false, Mode: string(network.ProxyModeFull)},
			EnvironmentID: &environmentID,
		},
	}
	preparedParams, prepared, policyCancel, err := server.prepareExecutorNetworkProxy(context.Background(), params)
	if err != nil {
		t.Fatal(err)
	}
	if prepared == nil || policyCancel == nil {
		t.Fatalf("prepared proxy = %#v cancel=%v", prepared, policyCancel)
	}
	defer policyCancel()
	proxyURL := preparedParams.Env["HTTP_PROXY"]
	if proxyURL == "" || proxyURL == "http://controller.invalid:9999" || preparedParams.Env["BASE"] != "kept" || preparedParams.EnvPolicy != nil {
		t.Fatalf("prepared env = %#v", preparedParams.Env)
	}
	if preparedParams.ManagedNetwork == nil || len(preparedParams.ManagedNetwork.LoopbackPorts) != 1 || !preparedParams.EnforceManagedNetwork {
		t.Fatalf("prepared managed network = %#v", preparedParams)
	}
	address := strings.TrimPrefix(proxyURL, "http://")
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatalf("executor-local proxy is not listening at %s: %v", address, err)
	}
	_ = conn.Close()
	if err := prepared.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		conn, err = net.DialTimeout("tcp", address, 20*time.Millisecond)
		if err != nil {
			return
		}
		_ = conn.Close()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("executor-local proxy still accepts connections after Close at %s", address)
}

func TestPrepareExecutorNetworkProxyWindowsNativeLaunchStripsControllerProxyLikeRust(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows native launches have the shared-ingress SID restriction")
	}
	server := NewServer()
	preparedParams, prepared, policyCancel, err := server.prepareExecutorNetworkProxy(context.Background(), &ExecParams{
		ProcessID: "native-process",
		EnvPolicy: &ExecEnvPolicy{Inherit: "none"},
		Env: map[string]string{
			"HTTP_PROXY":                         "http://controller.invalid:9999",
			"http_proxy":                         "http://controller.invalid:9999",
			"NO_PROXY":                           "localhost",
			network.ProxyActiveEnvKey:            "1",
			network.ProxyAllowLocalBindingEnvKey: "0",
			"KEEP":                               "yes",
		},
		NetworkProxy: &RemoteNetworkProxyLaunchConfig{Proxy: RemoteNetworkProxyConfig{Enabled: true, Mode: string(network.ProxyModeFull)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if prepared != nil || policyCancel != nil || preparedParams.NetworkProxy != nil || preparedParams.ManagedNetwork != nil || preparedParams.EnforceManagedNetwork {
		t.Fatalf("native Windows prepared state = %#v proxy=%#v", preparedParams, prepared)
	}
	if preparedParams.Env["KEEP"] != "yes" || preparedParams.Env["HTTP_PROXY"] != "" || preparedParams.Env["http_proxy"] != "" || preparedParams.Env["NO_PROXY"] != "" || preparedParams.Env[network.ProxyActiveEnvKey] != "" {
		t.Fatalf("native Windows env = %#v", preparedParams.Env)
	}
}

func uint64PtrForExecServerTest(value uint64) *uint64 { return &value }

// Rust #62050 ShellStartupCredentials::for_command: only a plain `bash -c`
// masks, only the exact captured zsh login command replays a protected
// snapshot, and everything else keeps the child's real credentials.
func TestShellStartupCredentialsClassificationLikeRust(t *testing.T) {
	bashCommand := []string{"/bin/bash", "-c", "echo hi"}
	zshSnapshot := &ShellInfo{Name: "zsh", Path: "/bin/zsh"}
	for _, testCase := range []struct {
		name   string
		params *ExecParams
		env    map[string]string
		unix   bool
		want   shellStartupCredentials
	}{
		{name: "plain bash command", params: &ExecParams{Argv: bashCommand}, unix: true, want: shellStartupMaskedCommand},
		{name: "zsh login snapshot", params: &ExecParams{Argv: []string{"/bin/zsh", "-lc", "echo hi"}, ShellSnapshot: &ShellSnapshotRequest{ScopeID: "scope", Shell: *zshSnapshot}}, unix: true, want: shellStartupProtectedSnapshot},
		{name: "snapshot program mismatch", params: &ExecParams{Argv: []string{"/opt/bin/zsh", "-lc", "echo hi"}, ShellSnapshot: &ShellSnapshotRequest{ScopeID: "scope", Shell: *zshSnapshot}}, unix: true, want: shellStartupUnmaskedCommand},
		{name: "snapshot non-login", params: &ExecParams{Argv: []string{"/bin/zsh", "-c", "echo hi"}, ShellSnapshot: &ShellSnapshotRequest{ScopeID: "scope", Shell: *zshSnapshot}}, unix: true, want: shellStartupUnmaskedCommand},
		{name: "snapshot with arg0", params: &ExecParams{Argv: []string{"/bin/zsh", "-lc", "echo hi"}, Arg0: stringPtrForExecServerTest("codex"), ShellSnapshot: &ShellSnapshotRequest{ScopeID: "scope", Shell: *zshSnapshot}}, unix: true, want: shellStartupUnmaskedCommand},
		{name: "bash snapshot", params: &ExecParams{Argv: bashCommand, ShellSnapshot: &ShellSnapshotRequest{ScopeID: "scope", Shell: ShellInfo{Name: "bash", Path: "/bin/bash"}}}, unix: true, want: shellStartupUnmaskedCommand},
		{name: "login bash", params: &ExecParams{Argv: []string{"/bin/bash", "-lc", "echo hi"}}, unix: true, want: shellStartupUnmaskedCommand},
		{name: "zsh command", params: &ExecParams{Argv: []string{"/bin/zsh", "-c", "echo hi"}}, unix: true, want: shellStartupUnmaskedCommand},
		{name: "arg0", params: &ExecParams{Argv: bashCommand, Arg0: stringPtrForExecServerTest("codex")}, unix: true, want: shellStartupUnmaskedCommand},
		{name: "startup profile", params: &ExecParams{Argv: bashCommand}, env: map[string]string{"BASH_ENV": "profile"}, unix: true, want: shellStartupUnmaskedCommand},
		{name: "ssh startup", params: &ExecParams{Argv: bashCommand}, env: map[string]string{"SSH2_CLIENT": "remote"}, unix: true, want: shellStartupUnmaskedCommand},
		{name: "non unix host", params: &ExecParams{Argv: bashCommand}, unix: false, want: shellStartupUnmaskedCommand},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var snapshot *ShellInfo
			if testCase.params.ShellSnapshot != nil {
				snapshot = &testCase.params.ShellSnapshot.Shell
			}
			got := classifyShellStartup(testCase.params.Argv, testCase.params.Arg0, snapshot, testCase.env, testCase.unix)
			if got != testCase.want {
				t.Fatalf("classify = %d, want %d", got, testCase.want)
			}
		})
	}
}

// A shell snapshot that is not a captured zsh login replays nothing protected,
// so the child keeps its real credentials instead of masking them.
func TestShellStartupCredentialsForCommandMatchesUnclassifiedStartups(t *testing.T) {
	if got := shellStartupCredentialsForCommand(nil, nil); got != shellStartupUnmaskedCommand {
		t.Fatalf("nil params = %d, want unmasked", got)
	}
	params := &ExecParams{Argv: []string{"/bin/zsh", "-lc", "echo hi"}, ShellSnapshot: &ShellSnapshotRequest{ScopeID: "scope", Shell: ShellInfo{Name: "zsh", Path: "/bin/zsh"}}}
	want := shellStartupUnmaskedCommand
	if shellStartupPlatformSupportsCredentials() {
		want = shellStartupProtectedSnapshot
	}
	if got := shellStartupCredentialsForCommand(params, map[string]string{}); got != want {
		t.Fatalf("classified = %d, want %d", got, want)
	}
}

func stringPtrForExecServerTest(value string) *string { return &value }

func TestExecServerFSHelperProcess(t *testing.T) {
	found := false
	for _, arg := range os.Args {
		if arg == FSHelperArg1 {
			found = true
			break
		}
	}
	if !found {
		return
	}
	os.Exit(RunFSHelper(os.Stdin, os.Stdout, os.Stderr))
}

func TestStdioInitializeAndEnvironmentInfo(t *testing.T) {
	input := `{"id":1,"method":"initialize","params":{"clientName":"test"}}` + "\n" +
		`{"method":"initialized","params":{}}` + "\n" +
		`{"id":2,"method":"environment/info","params":{}}` + "\n"
	var stdout bytes.Buffer
	if err := NewServer().Serve(context.Background(), strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	output := stdout.String()
	if !strings.Contains(output, `"sessionId"`) || !strings.Contains(output, `"shell"`) {
		t.Fatalf("stdout = %q", output)
	}
	// Rust 646f7c0a91 defines the bit as "this executor supports
	// environmentConfig/read"; a bare stub registers no reader, so it must
	// report false (see TestEnvironmentConfigReadCapabilityMatchesDispatchLikeRust).
	if !strings.Contains(output, `"environmentConfigRead":false`) {
		t.Fatalf("local environment info should not advertise an unimplemented environmentConfig/read: %q", output)
	}
}

func TestLocalEnvironmentInfoReportsTemporaryDirectoriesAndCapability(t *testing.T) {
	// Rust 92fb33b758 maps TMPDIR on Unix and TEMP/TMP on Windows, so the test
	// sets the variable it is about instead of assuming the host exports one.
	tempDir := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("TEMP", tempDir)
		t.Setenv("TMP", tempDir)
	} else {
		t.Setenv("TMPDIR", tempDir)
	}
	info := localEnvironmentInfo()
	if info == nil {
		t.Fatal("localEnvironmentInfo() = nil")
	}
	// The canonical local executor supports environmentConfig/read (Rust
	// 646f7c0a91); a Server narrows the bit to whether a reader is registered.
	if !info.Capabilities.EnvironmentConfigRead {
		t.Fatalf("EnvironmentConfigRead = false, want true for the canonical local executor")
	}
	if !info.Capabilities.SandboxedFileStreaming {
		t.Fatalf("SandboxedFileStreaming = false, want true (Rust #38356)")
	}
	if !info.Capabilities.FileWriteStreaming {
		t.Fatalf("FileWriteStreaming = false, want true (Rust #50177)")
	}
	wantURI, uriErr := utils.FromHostNativePath(tempDir)
	if uriErr != nil {
		t.Fatalf("FromHostNativePath(%q) error = %v", tempDir, uriErr)
	}
	if len(info.TemporaryDirectories) != 1 || info.TemporaryDirectories[0] != wantURI.String() {
		t.Fatalf("TemporaryDirectories = %#v, want [%s]", info.TemporaryDirectories, wantURI.String())
	}
	// Rust #41204: the local executor reports its user home directory.
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		if strings.TrimSpace(info.UserHomeDir) == "" {
			t.Fatalf("UserHomeDir empty, want %q (Rust #41204)", home)
		}
	}
}

// Rust 92fb33b758 compares the raw environment value, so a temporary
// directory that ends in whitespace must survive into the reported URI.
func TestLocalTemporaryDirectoriesKeepsTrailingWhitespaceLikeRust(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows strips trailing whitespace from paths")
	}
	tempDir := t.TempDir() + " "
	t.Setenv("TMPDIR", tempDir)
	wantURI, uriErr := utils.FromHostNativePath(tempDir)
	if uriErr != nil {
		t.Fatalf("FromHostNativePath(%q) error = %v", tempDir, uriErr)
	}
	got := localTemporaryDirectories("")
	if len(got) != 1 || got[0] != wantURI.String() {
		t.Fatalf("localTemporaryDirectories() = %#v, want [%s]", got, wantURI.String())
	}
}

func TestEnvironmentCapabilitiesSandboxedFileStreamingWire(t *testing.T) {
	raw := []byte(`{"shell":{"name":"bash","path":"/bin/bash"},"capabilities":{"sandboxedFileStreaming":true,"fileWriteStreaming":true}}`)
	var info EnvironmentInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("Unmarshal EnvironmentInfo error = %v", err)
	}
	if !info.Capabilities.SandboxedFileStreaming {
		t.Fatalf("SandboxedFileStreaming = false, want true from wire")
	}
	if !info.Capabilities.FileWriteStreaming {
		t.Fatalf("FileWriteStreaming = false, want true from wire (Rust #50177)")
	}
	legacy := []byte(`{"shell":{"name":"bash","path":"/bin/bash"},"capabilities":{}}`)
	var legacyInfo EnvironmentInfo
	if err := json.Unmarshal(legacy, &legacyInfo); err != nil {
		t.Fatalf("Unmarshal legacy EnvironmentInfo error = %v", err)
	}
	if legacyInfo.Capabilities.SandboxedFileStreaming {
		t.Fatal("legacy executor should default SandboxedFileStreaming to false")
	}
	if legacyInfo.Capabilities.FileWriteStreaming {
		t.Fatal("legacy executor should default FileWriteStreaming to false")
	}
}

func TestLocalTemporaryDirectoriesDedupesAndSkipsRelativeOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows TEMP/TMP resolution only")
	}
	t.Setenv("TEMP", "C:\\Temp")
	t.Setenv("TMP", "C:\\Temp")
	t.Setenv("TMPDIR", "relative-temp")
	got := localTemporaryDirectories("C:\\work")
	if len(got) != 1 || got[0] != "file:///C:/Temp" {
		t.Fatalf("TemporaryDirectories = %#v, want [file:///C:/Temp]", got)
	}
}

func TestStdioInitializeAndEnvironmentStatus(t *testing.T) {
	input := `{"id":1,"method":"initialize","params":{"clientName":"test"}}` + "\n" +
		`{"method":"initialized","params":{}}` + "\n" +
		`{"id":2,"method":"environment/status","params":{}}` + "\n"
	var stdout bytes.Buffer
	if err := NewServer().Serve(context.Background(), strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	output := stdout.String()
	if !strings.Contains(output, `"sessionId"`) || !strings.Contains(output, `"status":"ready"`) {
		t.Fatalf("stdout = %q", output)
	}
}

func TestStdioMalformedJSONReportsRustErrorAndKeepsRunning(t *testing.T) {
	input := "not-json\n" + `{"id":1,"method":"initialize","params":{"clientName":"test"}}` + "\n"
	var stdout bytes.Buffer
	if err := NewServer().Serve(context.Background(), strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("stdout = %q", stdout.String())
	}
	if !strings.Contains(lines[0], `"id":-1`) || !strings.Contains(lines[0], `"code":-32600`) || !strings.Contains(lines[0], "failed to parse JSON-RPC message from exec-server stdio") {
		t.Fatalf("malformed response = %s", lines[0])
	}
	if !strings.Contains(lines[1], `"id":1`) || !strings.Contains(lines[1], `"sessionId"`) {
		t.Fatalf("initialize response = %s", lines[1])
	}
}

func TestRequestIDAcceptsOnlyRustStringOrIntegerVariants(t *testing.T) {
	for _, invalid := range []string{
		`{"id":null,"method":"initialize","params":{"clientName":"test"}}`,
		`{"id":1.5,"method":"initialize","params":{"clientName":"test"}}`,
		`{"id":true,"method":"initialize","params":{"clientName":"test"}}`,
	} {
		out, ok := NewServer().handleLine(context.Background(), []byte(invalid))
		if !ok {
			t.Fatalf("handleLine(%s) produced no response", invalid)
		}
		response, responseOK := out.(response)
		if !responseOK || response.ID.value != -1 || response.Error == nil || response.Error.Code != -32600 {
			t.Fatalf("handleLine(%s) = %#v", invalid, out)
		}
	}
	for _, valid := range []string{
		`{"id":1,"method":"initialize","params":{"clientName":"test"}}`,
		`{"id":"request-1","method":"initialize","params":{"clientName":"test"}}`,
	} {
		out, ok := NewServer().handleLine(context.Background(), []byte(valid))
		if !ok {
			t.Fatalf("handleLine(%s) produced no response", valid)
		}
		response, responseOK := out.(response)
		if !responseOK || response.Error != nil {
			t.Fatalf("handleLine(%s) = %#v", valid, out)
		}
	}
}

func TestConnectionInitializationSequenceAndResumeValidationMatchRust(t *testing.T) {
	server := NewServer()
	input := `{"id":1,"method":"environment/info","params":{}}` + "\n" +
		`{"id":2,"method":"initialize","params":{"clientName":"test"}}` + "\n" +
		`{"id":3,"method":"environment/info","params":{}}` + "\n" +
		`{"method":"initialized","params":{}}` + "\n" +
		`{"id":4,"method":"environment/info","params":{}}` + "\n" +
		`{"id":5,"method":"environment/status","params":{}}` + "\n" +
		`{"id":6,"method":"initialize","params":{"clientName":"test"}}` + "\n"
	var stdout bytes.Buffer
	if err := server.Serve(context.Background(), strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	output := stdout.String()
	for _, message := range []string{
		"client must call initialize before using environment info methods",
		"client must send initialized before using environment info methods",
		"initialize may only be sent once per connection",
		`"id":4,"result":{"shell"`,
		`"id":5,"result":{"status":"ready"}`,
	} {
		if !strings.Contains(output, message) {
			t.Fatalf("stdout = %q, missing %q", output, message)
		}
	}

	resumeInput := `{"id":1,"method":"initialize","params":{"clientName":"test","resumeSessionId":"missing-session"}}` + "\n"
	stdout.Reset()
	if err := server.Serve(context.Background(), strings.NewReader(resumeInput), &stdout); err != nil {
		t.Fatalf("Serve(resume) error = %v", err)
	}
	if !strings.Contains(stdout.String(), "unknown session id missing-session") {
		t.Fatalf("resume stdout = %q", stdout.String())
	}
}

func TestConnectionClosesOnUnexpectedClientMessagesLikeRust(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{name: "response", input: `{"id":1,"result":null}` + "\n"},
		{name: "error", input: `{"id":1,"error":{"code":-32600,"message":"client error"}}` + "\n"},
		{name: "unknown notification", input: `{"method":"unexpected/notification","params":{}}` + "\n"},
		{name: "initialized before initialize", input: `{"method":"initialized","params":{}}` + "\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var stdout bytes.Buffer
			input := test.input + `{"id":2,"method":"initialize","params":{"clientName":"must-not-run"}}` + "\n"
			if err := NewServer().Serve(context.Background(), strings.NewReader(input), &stdout); err != nil {
				t.Fatalf("Serve() error = %v", err)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q", stdout.String())
			}
		})
	}
}

func TestConnectionStreamDetachPreservesSessionRegistryLikeRust(t *testing.T) {
	server := NewServer()
	server.detachedSessionTTL = time.Minute
	defer server.shutdownSessions()

	client, peer := net.Pipe()
	done := make(chan error, 1)
	go func() {
		defer peer.Close()
		done <- server.serveConnectionStream(context.Background(), peer, peer)
	}()

	if _, err := io.WriteString(client, `{"id":1,"method":"initialize","params":{"clientName":"relay-stream-test"}}`+"\n"); err != nil {
		t.Fatalf("write initialize: %v", err)
	}
	line, err := bufio.NewReader(client).ReadBytes('\n')
	if err != nil {
		t.Fatalf("read initialize response: %v", err)
	}
	var initialized response
	if err := json.Unmarshal(line, &initialized); err != nil {
		t.Fatalf("decode initialize response: %v", err)
	}
	if initialized.Error != nil {
		t.Fatalf("initialize response error = %#v", initialized.Error)
	}

	if err := client.Close(); err != nil {
		t.Fatalf("close client: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveConnectionStream() error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveConnectionStream did not stop after disconnect")
	}

	server.registryMu.Lock()
	sessionCount := len(server.sessions)
	server.registryMu.Unlock()
	if sessionCount != 1 {
		t.Fatalf("detached relay stream left %d sessions, want 1", sessionCount)
	}
}

func TestSessionRegistryMatchesRustAttachResumeAndExpiry(t *testing.T) {
	server := NewServer()
	server.detachedSessionTTL = 40 * time.Millisecond
	newConnection := func() context.Context {
		return withConnectionProtocolState(withHTTPBodyStreamRegistry(context.WithValue(context.Background(), processNotifierContextKey{}, processNotifier(func(string, any) {}))))
	}
	initialize := func(ctx context.Context, resume *string) (string, error) {
		result, err := server.handleRequest(ctx, &request{
			Method: MethodInitialize,
			Params: mustMarshalRawMessage(t, InitializeParams{ClientName: "session-registry-test", ResumeSessionID: resume}),
		})
		if err != nil {
			return "", err
		}
		response, ok := result.(InitializeResponse)
		if !ok {
			t.Fatalf("initialize response = %#v", result)
		}
		return response.SessionID, nil
	}

	first := newConnection()
	firstSessionID, err := initialize(first, nil)
	if err != nil {
		t.Fatalf("first initialize error = %v", err)
	}
	second := newConnection()
	secondSessionID, err := initialize(second, nil)
	if err != nil {
		t.Fatalf("second initialize error = %v", err)
	}
	if firstSessionID == secondSessionID {
		t.Fatalf("new sessions reused id %q", firstSessionID)
	}

	activeResume := newConnection()
	_, err = initialize(activeResume, &firstSessionID)
	var failure *requestFailure
	if !errors.As(err, &failure) || failure.code != -32010 || failure.message != "session "+firstSessionID+" is already attached to another connection" {
		t.Fatalf("active resume error = %#v", err)
	}

	server.detachConnection(first)
	resumedSessionID, err := initialize(activeResume, &firstSessionID)
	if err != nil {
		t.Fatalf("detached resume error = %v", err)
	}
	if resumedSessionID != firstSessionID {
		t.Fatalf("resumed session id = %q, want %q", resumedSessionID, firstSessionID)
	}

	server.detachConnection(activeResume)
	time.Sleep(80 * time.Millisecond)
	expiredResume := newConnection()
	_, err = initialize(expiredResume, &firstSessionID)
	if !errors.As(err, &failure) || failure.code != -32600 || failure.message != "unknown session id "+firstSessionID {
		t.Fatalf("expired resume error = %#v", err)
	}

	server.detachConnection(second)
}

func TestSessionRegistryIsolatesFileHandlesLikeRust(t *testing.T) {
	server := NewServer()
	newInitializedConnection := func() context.Context {
		ctx := withConnectionProtocolState(withHTTPBodyStreamRegistry(context.WithValue(context.Background(), processNotifierContextKey{}, processNotifier(func(string, any) {}))))
		if _, err := server.handleRequest(ctx, &request{
			Method: MethodInitialize,
			Params: mustMarshalRawMessage(t, InitializeParams{ClientName: "session-isolation-test"}),
		}); err != nil {
			t.Fatalf("initialize error = %v", err)
		}
		state := protocolStateFromContext(ctx)
		state.mu.Lock()
		state.initialized = true
		state.mu.Unlock()
		return ctx
	}

	firstPath := filepath.Join(t.TempDir(), "first.txt")
	secondPath := filepath.Join(t.TempDir(), "second.txt")
	if err := os.WriteFile(firstPath, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secondPath, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	first := newInitializedConnection()
	second := newInitializedConnection()
	for _, item := range []struct {
		ctx  context.Context
		path string
	}{{first, firstPath}, {second, secondPath}} {
		if _, err := server.handleRequest(item.ctx, &request{
			Method: MethodFSOpen,
			Params: mustMarshalRawMessage(t, FSOpenParams{HandleID: "shared-handle", Path: pathToURI(item.path)}),
		}); err != nil {
			t.Fatalf("open %s error = %v", item.path, err)
		}
	}
	read := func(ctx context.Context) string {
		result, err := server.handleRequest(ctx, &request{
			Method: MethodFSReadBlock,
			Params: mustMarshalRawMessage(t, FSReadBlockParams{HandleID: "shared-handle", Len: 16}),
		})
		if err != nil {
			t.Fatalf("read block error = %v", err)
		}
		response := result.(*FSReadBlockResponse)
		data, err := base64.StdEncoding.DecodeString(response.Chunk)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if got := read(first); got != "first" {
		t.Fatalf("first session read = %q", got)
	}
	if got := read(second); got != "second" {
		t.Fatalf("second session read = %q", got)
	}
	for _, ctx := range []context.Context{first, second} {
		if _, err := server.handleRequest(ctx, &request{
			Method: MethodFSClose,
			Params: mustMarshalRawMessage(t, FSCloseParams{HandleID: "shared-handle"}),
		}); err != nil {
			t.Fatalf("close handle error = %v", err)
		}
	}
	server.detachConnection(first)
	server.detachConnection(second)
}

// Mirrors Rust #50177: `fs/open` mode "replace" creates or truncates a file for
// positional `fs/writeBlock` writes, chunk/offset bounds are enforced, a read
// handle rejects writes, and a rejected replacement open never truncates.
func TestFileWriteStreamingLikeRust(t *testing.T) {
	server := NewServer()
	connection := withConnectionProtocolState(withHTTPBodyStreamRegistry(context.WithValue(context.Background(), processNotifierContextKey{}, processNotifier(func(string, any) {}))))
	if _, err := server.handleRequest(connection, &request{
		Method: MethodInitialize,
		Params: mustMarshalRawMessage(t, InitializeParams{ClientName: "file-write-streaming-test"}),
	}); err != nil {
		t.Fatalf("initialize error = %v", err)
	}
	protocol := protocolStateFromContext(connection)
	protocol.mu.Lock()
	protocol.initialized = true
	protocol.mu.Unlock()

	path := filepath.Join(t.TempDir(), "stream.bin")
	open := func(handleID string, mode string) error {
		_, err := server.handleRequest(connection, &request{
			Method: MethodFSOpen,
			Params: mustMarshalRawMessage(t, FSOpenParams{HandleID: handleID, Path: pathToURI(path), Mode: mode}),
		})
		return err
	}
	write := func(handleID string, offset uint64, data []byte) error {
		_, err := server.handleRequest(connection, &request{
			Method: MethodFSWriteBlock,
			Params: mustMarshalRawMessage(t, FSWriteBlockParams{HandleID: handleID, Offset: offset, Chunk: base64.StdEncoding.EncodeToString(data)}),
		})
		return err
	}
	closeHandle := func(handleID string) {
		t.Helper()
		if _, err := server.handleRequest(connection, &request{
			Method: MethodFSClose,
			Params: mustMarshalRawMessage(t, FSCloseParams{HandleID: handleID}),
		}); err != nil {
			t.Fatalf("close %s error = %v", handleID, err)
		}
	}

	if err := open("w", "replace"); err != nil {
		t.Fatalf("replace open error = %v", err)
	}
	if err := write("w", 0, []byte("hello")); err != nil {
		t.Fatalf("write first block error = %v", err)
	}
	if err := write("w", 5, []byte("world")); err != nil {
		t.Fatalf("write second block error = %v", err)
	}
	closeHandle("w")
	if content, err := os.ReadFile(path); err != nil || string(content) != "helloworld" {
		t.Fatalf("written content = %q err=%v", string(content), err)
	}

	// Replacement truncates an existing file.
	if err := os.WriteFile(path, []byte("previous-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := open("w2", "replace"); err != nil {
		t.Fatalf("replace open error = %v", err)
	}
	if info, err := os.Stat(path); err != nil || info.Size() != 0 {
		t.Fatalf("replacement did not truncate: info=%v err=%v", info, err)
	}
	closeHandle("w2")

	// A duplicate handle is rejected without truncating the file.
	if err := open("dup", "replace"); err != nil {
		t.Fatal(err)
	}
	if err := write("dup", 0, []byte("keep")); err != nil {
		t.Fatal(err)
	}
	if err := open("dup", "replace"); err == nil {
		t.Fatal("duplicate handle must be rejected")
	}
	if content, err := os.ReadFile(path); err != nil || string(content) != "keep" {
		t.Fatalf("duplicate open truncated content: %q err=%v", string(content), err)
	}
	closeHandle("dup")

	// Chunk and offset bounds are enforced.
	if err := open("bounds", "replace"); err != nil {
		t.Fatal(err)
	}
	if err := write("bounds", 0, nil); err == nil {
		t.Fatal("empty chunk must be rejected")
	}
	if err := write("bounds", 0, make([]byte, fileWriteChunkSize+1)); err == nil {
		t.Fatal("oversized chunk must be rejected")
	}
	if err := write("bounds", math.MaxUint64, []byte("x")); err == nil {
		t.Fatal("offset beyond the signed 64-bit limit must be rejected")
	}
	closeHandle("bounds")

	// A read handle rejects writes (read/write handle permissions).
	if err := os.WriteFile(path, []byte("readonly"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := open("r", "read"); err != nil {
		t.Fatal(err)
	}
	if err := write("r", 0, []byte("x")); err == nil {
		t.Fatal("writing through a read handle must fail")
	}
	closeHandle("r")
}

func TestLongPollReadFailsAfterSessionDetachLikeRust(t *testing.T) {
	server := NewServer()
	server.detachedSessionTTL = 50 * time.Millisecond
	connection := withConnectionProtocolState(withHTTPBodyStreamRegistry(context.WithValue(context.Background(), processNotifierContextKey{}, processNotifier(func(string, any) {}))))
	if _, err := server.handleRequest(connection, &request{
		Method: MethodInitialize,
		Params: mustMarshalRawMessage(t, InitializeParams{ClientName: "long-poll-resume-test"}),
	}); err != nil {
		t.Fatalf("initialize error = %v", err)
	}
	protocol := protocolStateFromContext(connection)
	protocol.mu.Lock()
	protocol.initialized = true
	sessionServer := protocol.session.server
	protocol.mu.Unlock()

	state, err := sessionServer.reserveProcessState(connection, &ExecParams{ProcessID: "quiet"})
	if err != nil {
		t.Fatalf("reserveProcessState() error = %v", err)
	}
	state.mu.Lock()
	state.starting = false
	state.openStreams = 1
	state.mu.Unlock()

	readDone := make(chan error, 1)
	go func() {
		waitMS := uint64(5_000)
		_, readErr := server.handleRequest(connection, &request{
			Method: MethodProcessRead,
			Params: mustMarshalRawMessage(t, ReadParams{ProcessID: "quiet", WaitMS: &waitMS}),
		})
		readDone <- readErr
	}()

	time.Sleep(25 * time.Millisecond)
	started := time.Now()
	server.detachConnection(connection)
	select {
	case readErr := <-readDone:
		var failure *requestFailure
		if !errors.As(readErr, &failure) || failure.code != -32600 || failure.message != "session has been resumed by another connection" {
			t.Fatalf("long-poll detach error = %#v", readErr)
		}
		if elapsed := time.Since(started); elapsed >= time.Second {
			t.Fatalf("long-poll detach took %s", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("long-poll read remained blocked after session detach")
	}
}

func TestProcessStartingStateMatchesRustReadWriteAndTerminate(t *testing.T) {
	server := NewServer()
	params := &ExecParams{ProcessID: "starting", PipeStdin: true}
	state, err := server.reserveProcessState(context.Background(), params)
	if err != nil {
		t.Fatalf("reserveProcessState() error = %v", err)
	}
	write, err := server.writeProcess(&WriteParams{ProcessID: "starting", Chunk: "eA==", WriteID: "write-1"})
	if err != nil || write.Status != "starting" {
		t.Fatalf("write while starting = %#v, err = %v", write, err)
	}
	if _, err := server.readProcess(&ReadParams{ProcessID: "starting"}); err == nil || err.Error() != "process id starting is starting" {
		t.Fatalf("read while starting error = %v", err)
	}
	terminated, err := server.terminateProcess(&TerminateParams{ProcessID: "starting"})
	if err != nil || !terminated.Running {
		t.Fatalf("terminate while starting = %#v, err = %v", terminated, err)
	}
	if server.activateProcessState("starting", state, exec.Command("unused"), nil, false, false, 2) {
		t.Fatal("cancelled process start was activated")
	}
	terminated, err = server.terminateProcess(&TerminateParams{ProcessID: "starting"})
	if err != nil || terminated.Running {
		t.Fatalf("second terminate = %#v, err = %v", terminated, err)
	}
}

func mustMarshalRawMessage(t *testing.T, value any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestStdioTransportPushesOrderedProcessNotificationsLikeRust(t *testing.T) {
	inputReader, inputWriter := io.Pipe()
	outputReader, outputWriter := io.Pipe()
	defer inputWriter.Close()
	defer outputReader.Close()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- NewServer().Serve(context.Background(), inputReader, outputWriter)
	}()
	command := []string{"sh", "-c", "printf stdio-pushed"}
	if runtime.GOOS == "windows" {
		command = []string{"powershell", "-NoProfile", "-Command", "[Console]::Out.Write('stdio-pushed')"}
	}
	startParams, err := json.Marshal(ExecParams{
		ProcessID: "stdio-pushed",
		Argv:      command,
		CWD:       mustCurrentPathURI(t),
		EnvPolicy: &ExecEnvPolicy{Inherit: "all", IgnoreDefaultExcludes: true},
		Env:       map[string]string{},
	})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	writeDone := make(chan error, 1)
	go func() {
		for _, line := range []string{
			`{"id":1,"method":"initialize","params":{"clientName":"stdio-push-test"}}`,
			`{"method":"initialized","params":{}}`,
			fmt.Sprintf(`{"id":2,"method":"process/start","params":%s}`, startParams),
		} {
			if _, err := fmt.Fprintln(inputWriter, line); err != nil {
				writeDone <- err
				return
			}
		}
		writeDone <- nil
	}()
	scanner := bufio.NewScanner(outputReader)
	lastSeq := uint64(0)
	var output strings.Builder
	sawExit := false
	deadline := time.After(3 * time.Second)
	for {
		lineCh := make(chan string, 1)
		go func() {
			if scanner.Scan() {
				lineCh <- scanner.Text()
			}
		}()
		select {
		case line := <-lineCh:
			select {
			case writeErr := <-writeDone:
				if writeErr != nil {
					t.Fatalf("write request error = %v", writeErr)
				}
				writeDone = nil
			default:
			}
			var message map[string]json.RawMessage
			if err := json.Unmarshal([]byte(line), &message); err != nil {
				t.Fatalf("notification JSON error = %v: %s", err, line)
			}
			var method string
			_ = json.Unmarshal(message["method"], &method)
			if method == "" {
				continue
			}
			var params struct {
				Seq      uint64 `json:"seq"`
				Chunk    string `json:"chunk"`
				ExitCode int    `json:"exitCode"`
			}
			if err := json.Unmarshal(message["params"], &params); err != nil {
				t.Fatalf("notification params error = %v", err)
			}
			if params.Seq != lastSeq+1 {
				t.Fatalf("notification seq = %d after %d", params.Seq, lastSeq)
			}
			lastSeq = params.Seq
			switch method {
			case MethodProcessOutput:
				data, _ := base64.StdEncoding.DecodeString(params.Chunk)
				output.Write(data)
			case MethodProcessExited:
				sawExit = params.ExitCode == 0
			case MethodProcessClosed:
				if output.String() != "stdio-pushed" || !sawExit {
					t.Fatalf("stdio pushed output=%q sawExit=%v", output.String(), sawExit)
				}
				_ = inputWriter.Close()
				select {
				case err := <-serveDone:
					if err != nil && !errors.Is(err, io.ErrClosedPipe) {
						t.Fatalf("Serve() error = %v", err)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("Serve() did not stop")
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for stdio process notifications")
		}
	}
}

func TestStdioProcessStartReadAndWriteClosed(t *testing.T) {
	cwd := mustCurrentPathURI(t)
	input := `{"id":1,"method":"initialize","params":{"clientName":"test"}}` + "\n" +
		`{"method":"initialized","params":{}}` + "\n" +
		`{"id":2,"method":"process/start","params":{"processId":"proc-1","argv":["go","version"],"cwd":` + quote(cwd) + `,"env":{},"tty":false}}` + "\n" +
		`{"id":3,"method":"process/write","params":{"processId":"proc-1","chunk":"` + base64.StdEncoding.EncodeToString([]byte("ignored\n")) + `","writeId":"w1"}}` + "\n" +
		`{"id":4,"method":"process/read","params":{"processId":"proc-1","afterSeq":0}}` + "\n"
	var stdout bytes.Buffer
	if err := newSequentialStdioServer().Serve(context.Background(), strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	output := stdout.String()
	if !strings.Contains(output, `"processId":"proc-1"`) || !strings.Contains(output, `"status":"stdinClosed"`) {
		t.Fatalf("stdout = %q", output)
	}
}

func TestProcessStartWireCWDRequiresRustPathURI(t *testing.T) {
	server := NewServer()
	for _, cwd := range []string{"", ".", filepath.Join("relative", "dir")} {
		_, err := server.handleRequest(context.Background(), &request{
			Method: MethodProcessStart,
			Params: mustMarshalRawMessage(t, ExecParams{
				ProcessID: "invalid-cwd",
				Argv:      []string{"go", "version"},
				CWD:       cwd,
				Env:       map[string]string{},
			}),
		})
		var failure *requestFailure
		if !errors.As(err, &failure) || failure.code != -32602 || !strings.Contains(failure.message, "cwd must be an absolute file URI") {
			t.Fatalf("cwd %q error = %#v", cwd, err)
		}
	}
}

func TestProcessStartFailureRemovesReservationAndClosedIDsRemainReservedLikeRust(t *testing.T) {
	previousRetention := execServerExitedProcessRetention
	execServerExitedProcessRetention = 75 * time.Millisecond
	defer func() { execServerExitedProcessRetention = previousRetention }()
	server := NewServer()
	processID := "reserved"
	if _, err := server.startProcess(context.Background(), &ExecParams{
		ProcessID: processID,
		Argv:      []string{"codex-go-command-that-does-not-exist"},
		EnvPolicy: &ExecEnvPolicy{Inherit: "all", IgnoreDefaultExcludes: true},
		Env:       map[string]string{},
	}); err == nil {
		t.Fatal("startProcess() error = nil, want spawn failure")
	}
	command := []string{"sh", "-c", "exit 0"}
	if runtime.GOOS == "windows" {
		command = []string{"powershell", "-NoProfile", "-Command", "exit 0"}
	}
	// Hold the closed notification until the duplicate-ID assertion finishes.
	// A 75ms retention window can otherwise expire while startProcess resolves
	// the executable on a busy Windows machine.
	closedNotification := make(chan struct{})
	releaseNotification := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseNotification) }) }
	defer release()
	ctx := context.WithValue(context.Background(), processNotifierContextKey{}, processNotifier(func(method string, _ any) {
		if method == MethodProcessClosed {
			close(closedNotification)
			<-releaseNotification
		}
	}))
	if _, err := server.startProcess(ctx, &ExecParams{
		ProcessID: processID,
		Argv:      command,
		EnvPolicy: &ExecEnvPolicy{Inherit: "all", IgnoreDefaultExcludes: true},
		Env:       map[string]string{},
	}); err != nil {
		t.Fatalf("retry startProcess() error = %v", err)
	}
	select {
	case <-closedNotification:
	case <-time.After(10 * time.Second):
		t.Fatal("process did not close")
	}
	if _, err := server.startProcess(context.Background(), &ExecParams{
		ProcessID: processID,
		Argv:      command,
		EnvPolicy: &ExecEnvPolicy{Inherit: "all", IgnoreDefaultExcludes: true},
		Env:       map[string]string{},
	}); err == nil || !strings.Contains(err.Error(), "process reserved already exists") {
		t.Fatalf("duplicate closed start error = %v", err)
	}
	release()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && server.lookup(processID) != nil {
		time.Sleep(10 * time.Millisecond)
	}
	if server.lookup(processID) != nil {
		t.Fatal("closed process was not removed after retention period")
	}
	if _, err := server.startProcess(context.Background(), &ExecParams{
		ProcessID: processID,
		Argv:      command,
		EnvPolicy: &ExecEnvPolicy{Inherit: "all", IgnoreDefaultExcludes: true},
		Env:       map[string]string{},
	}); err != nil {
		t.Fatalf("start after retention error = %v", err)
	}
}

func TestProcessStartRejectsNonCanonicalEnvironmentInheritLikeRust(t *testing.T) {
	server := NewServer()
	for _, inherit := range []string{"", "ALL", " all "} {
		_, err := server.startProcess(context.Background(), &ExecParams{
			ProcessID: "env-" + inherit,
			Argv:      []string{"go", "version"},
			EnvPolicy: &ExecEnvPolicy{Inherit: inherit},
			Env:       map[string]string{},
		})
		if err == nil {
			t.Fatalf("startProcess(inherit=%q) error = nil", inherit)
		}
	}
}

func TestProcessWriteAcceptsWhitespaceWriteIDLikeRust(t *testing.T) {
	server := NewServer()
	command := []string{"sh", "-c", "read line"}
	if runtime.GOOS == "windows" {
		command = []string{"powershell", "-NoProfile", "-Command", "[Console]::In.ReadLine() | Out-Null"}
	}
	if _, err := server.startProcess(context.Background(), &ExecParams{
		ProcessID: "whitespace-write-id",
		Argv:      command,
		EnvPolicy: &ExecEnvPolicy{Inherit: "all", IgnoreDefaultExcludes: true},
		Env:       map[string]string{},
		PipeStdin: true,
	}); err != nil {
		t.Fatalf("startProcess() error = %v", err)
	}
	response, err := server.writeProcess(&WriteParams{
		ProcessID: "whitespace-write-id",
		Chunk:     base64.StdEncoding.EncodeToString([]byte("done\n")),
		WriteID:   " ",
	})
	if err != nil || response.Status != "accepted" {
		t.Fatalf("writeProcess() = %#v, %v", response, err)
	}
	_ = server.lookup("whitespace-write-id").terminate()
}

func TestProcessWriteAndSignalValidateParamsBeforeUnknownProcessLikeRust(t *testing.T) {
	server := NewServer()
	if _, err := server.writeProcess(&WriteParams{ProcessID: "missing", Chunk: "%%%", WriteID: "write-1"}); err == nil {
		t.Fatal("writeProcess(invalid base64) error = nil")
	}
	if _, err := server.writeProcess(&WriteParams{ProcessID: "missing", Chunk: "eA==", WriteID: ""}); err == nil {
		t.Fatal("writeProcess(empty write id) error = nil")
	}
	if _, err := server.signalProcess(&SignalParams{ProcessID: "missing", Signal: "kill"}); err == nil {
		t.Fatal("signalProcess(invalid signal) error = nil")
	}
	response, err := server.writeProcess(&WriteParams{ProcessID: "missing", Chunk: "eA==", WriteID: "write-1"})
	if err != nil || response.Status != "unknownProcess" {
		t.Fatalf("writeProcess(unknown) = %#v, %v", response, err)
	}
}

type execServerTestWriteCloser struct {
	bytes.Buffer
}

func (w *execServerTestWriteCloser) Close() error { return nil }

func TestProcessWriteIDCacheIsBoundedLikeRust(t *testing.T) {
	stdin := &execServerTestWriteCloser{}
	state := &processState{
		stdin:        stdin,
		pipeStdin:    true,
		seenWriteIDs: map[string]bool{},
	}
	for index := 0; index <= retainedWriteIDsPerProcess; index++ {
		writeID := fmt.Sprintf("write-%d", index)
		response, err := state.write(&WriteParams{Chunk: "eA==", WriteID: writeID})
		if err != nil || response.Status != "accepted" {
			t.Fatalf("write %d = %#v, %v", index, response, err)
		}
	}
	if len(state.seenWriteIDs) != retainedWriteIDsPerProcess || state.seenWriteIDs["write-0"] || !state.seenWriteIDs[fmt.Sprintf("write-%d", retainedWriteIDsPerProcess)] {
		t.Fatalf("retained write ids = %d, oldest=%v newest=%v", len(state.seenWriteIDs), state.seenWriteIDs["write-0"], state.seenWriteIDs[fmt.Sprintf("write-%d", retainedWriteIDsPerProcess)])
	}
}

func TestProcessReadMaxBytesIncludesFirstOversizedChunkAndNormalExitHasNoFailureLikeRust(t *testing.T) {
	state := &processState{
		chunks:  []outputChunk{{Seq: 1, Stream: "stdout", Chunk: []byte("oversized")}},
		nextSeq: 2,
	}
	zero := 0
	response := state.readLocked(0, &zero)
	if len(response.Chunks) != 1 || response.NextSeq != 2 {
		t.Fatalf("readLocked(maxBytes=0) = %#v", response)
	}

	server := NewServer()
	command := []string{"sh", "-c", "exit 7"}
	if runtime.GOOS == "windows" {
		command = []string{"powershell", "-NoProfile", "-Command", "exit 7"}
	}
	if _, err := server.startProcess(context.Background(), &ExecParams{
		ProcessID: "normal-nonzero-exit",
		Argv:      command,
		EnvPolicy: &ExecEnvPolicy{Inherit: "all", IgnoreDefaultExcludes: true},
		Env:       map[string]string{},
	}); err != nil {
		t.Fatalf("startProcess() error = %v", err)
	}
	waitMS := uint64(3_000)
	response, err := server.readProcess(&ReadParams{ProcessID: "normal-nonzero-exit", WaitMS: &waitMS})
	if err != nil || !response.Exited || response.ExitCode == nil || *response.ExitCode != 7 || response.Failure != nil {
		t.Fatalf("readProcess() = %#v, %v", response, err)
	}
}

func TestProcessStateTransportsLocallyClassifiedSandboxDenialLikeRust(t *testing.T) {
	state := &processState{
		id:          "sandbox-denial",
		nextSeq:     1,
		sandboxType: sandbox.SandboxTypeLinuxSeccomp,
	}
	state.cond = sync.NewCond(&state.mu)
	state.mu.Lock()
	state.appendLocked("stderr", []byte("bash: /workspace/locked: Permission denied"))
	state.mu.Unlock()
	exitCode := 1
	state.finishWithCode(nil, &exitCode)

	state.mu.Lock()
	response := state.readLocked(0, nil)
	state.mu.Unlock()
	if !response.Exited || !response.SandboxDenied || response.ExitCode == nil || *response.ExitCode != 1 {
		t.Fatalf("read response = %#v", response)
	}
}

func TestProcessSandboxTypeProtocolMappingMatchesRust(t *testing.T) {
	tests := []struct {
		internal sandbox.SandboxType
		wire     ProcessSandboxType
	}{
		{sandbox.SandboxTypeNone, ProcessSandboxNone},
		{sandbox.SandboxTypeMacosSeatbelt, ProcessSandboxMacosSeatbelt},
		{sandbox.SandboxTypeLinuxSeccomp, ProcessSandboxLinuxSeccomp},
		{sandbox.SandboxTypeWindowsRestrictedToken, ProcessSandboxWindowsRestrictedToken},
	}
	for _, test := range tests {
		if got := processSandboxTypeToProtocol(test.internal); got != test.wire {
			t.Fatalf("protocol type for %q = %q", test.internal, got)
		}
		wire := test.wire
		if got := SandboxTypeFromProtocol(&wire); got == nil || *got != test.internal {
			t.Fatalf("internal type for %q = %#v", test.wire, got)
		}
	}
}

func TestStdioJSONRPCProtocolErrors(t *testing.T) {
	input := stdioInitialization + `{"id":1,"method":"unknown/method","params":{}}` + "\n" +
		`{"id":2,"method":"process/read","params":{"processId":123}}` + "\n"
	var stdout bytes.Buffer
	if err := NewServer().Serve(context.Background(), strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	output := stdout.String()
	if !strings.Contains(output, `"code":-32601`) || !strings.Contains(output, "exec-server stub does not implement `unknown/method` yet") {
		t.Fatalf("missing unknown method error: %q", output)
	}
	if !strings.Contains(output, `"code":-32602`) || !strings.Contains(output, `"invalid params:`) {
		t.Fatalf("missing invalid params error: %q", output)
	}
}

func TestStdioNotificationWithNestedIDDoesNotRequireRequestID(t *testing.T) {
	input := `{"method":"initialized","params":{"id":"nested-only"}}` + "\n"
	var stdout bytes.Buffer
	if err := NewServer().Serve(context.Background(), strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want no response for notification", stdout.String())
	}
}

func TestStdioProcessStartRejectsInvalidOrUnsupportedSandboxAndMissingManagedNetworkContext(t *testing.T) {
	cwd := mustCurrentPathURI(t)
	input := stdioInitialization + `{"id":1,"method":"process/start","params":{"processId":"sandboxed","argv":["go","version"],"cwd":` + quote(cwd) + `,"env":{},"sandbox":{"mode":"readOnly"}}}` + "\n" +
		`{"id":2,"method":"process/start","params":{"processId":"networked","argv":["go","version"],"cwd":` + quote(cwd) + `,"env":{},"sandbox":{"permissions":{"type":"managed","file_system":{"type":"restricted","entries":[{"path":{"type":"special","value":{"kind":"root"}},"access":"read"}]},"network":"restricted"},"windowsSandboxLevel":"disabled"},"enforceManagedNetwork":true}}` + "\n"
	var stdout bytes.Buffer
	if err := NewServer().Serve(context.Background(), strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	output := stdout.String()
	if !strings.Contains(output, "managed network enforcement requires managedNetwork context") {
		t.Fatalf("stdout = %q", output)
	}
	if runtime.GOOS == "windows" {
		if !strings.Contains(output, `"code":-32602`) || !strings.Contains(output, "invalid sandbox context: permissions are required") {
			t.Fatalf("stdout = %q", output)
		}
	} else if !strings.Contains(output, `"code":-32602`) || !strings.Contains(output, "invalid sandbox context") {
		t.Fatalf("stdout = %q", output)
	}
}

func TestPrepareExecProcessNativeLaunchIgnoresManagedNetworkWithoutSandboxLikeRust(t *testing.T) {
	command, _, _, err := prepareExecProcess(&ExecParams{
		Argv:                  []string{"go", "version"},
		EnforceManagedNetwork: true,
	}, "")
	if err != nil || len(command) != 2 {
		t.Fatalf("prepareExecProcess() = %#v, %v", command, err)
	}
}

func TestNativePermissionProfileJSONConvertsPathURIs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "write root")
	uri, err := utils.FromHostNativePath(path)
	if err != nil {
		t.Fatalf("FromHostNativePath() error = %v", err)
	}
	raw := json.RawMessage(`{"type":"managed","file_system":{"type":"restricted","entries":[{"path":{"type":"path","path":` + quote(uri.String()) + `},"access":"write"}]},"network":"restricted"}`)
	converted, err := nativePermissionProfileJSON(raw)
	if err != nil {
		t.Fatalf("nativePermissionProfileJSON() error = %v", err)
	}
	if !strings.Contains(converted, quote(path)) {
		t.Fatalf("converted = %s, want native path %q", converted, path)
	}
}

func TestPrepareExecProcessWithoutSandboxAcceptsPathURI(t *testing.T) {
	dir := t.TempDir()
	uri, err := utils.FromHostNativePath(dir)
	if err != nil {
		t.Fatalf("FromHostNativePath() error = %v", err)
	}
	command, cwd, _, err := prepareExecProcess(&ExecParams{Argv: []string{"go", "version"}, CWD: uri.String()}, "")
	if err != nil {
		t.Fatalf("prepareExecProcess() error = %v", err)
	}
	if len(command) != 2 || command[0] != "go" || cwd != dir {
		t.Fatalf("command = %#v, cwd = %q", command, cwd)
	}
}

// Mirrors Rust #42716 runtime-path propagation: session handoff keeps the
// host-resolved CODEX_HOME symlink opt-out on the exec-server instance.
func TestSessionServerCarriesAllowedSymlinkedCodexHomeLikeRust(t *testing.T) {
	parent := NewServer()
	allowed := t.TempDir()
	parent.SetAllowedSymlinkedCodexHome(allowed)
	child := newSessionServerWithRuntimeOptions(parent.httpClient, parent)
	if got := child.allowedSymlinkedCodexHomeValue(); got != allowed {
		t.Fatalf("session allowed home = %q, want %q", got, allowed)
	}
}

func TestStdioFileSystemMethods(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "hello.txt")
	dirURI := pathToURI(filepath.Dir(path))
	pathURI := pathToURI(path)
	encoded := base64.StdEncoding.EncodeToString([]byte("hello"))
	input := stdioInitialization + `{"id":1,"method":"fs/createDirectory","params":{"path":` + quote(dirURI) + `,"recursive":true}}` + "\n" +
		`{"id":2,"method":"fs/writeFile","params":{"path":` + quote(pathURI) + `,"dataBase64":` + quote(encoded) + `}}` + "\n" +
		`{"id":3,"method":"fs/readFile","params":{"path":` + quote(pathURI) + `}}` + "\n" +
		`{"id":4,"method":"fs/getMetadata","params":{"path":` + quote(pathURI) + `}}` + "\n" +
		`{"id":5,"method":"fs/readDirectory","params":{"path":` + quote(dirURI) + `}}` + "\n" +
		`{"id":6,"method":"fs/canonicalize","params":{"path":` + quote(pathURI) + `}}` + "\n" +
		`{"id":7,"method":"fs/open","params":{"handleId":"h1","path":` + quote(pathURI) + `}}` + "\n" +
		`{"id":8,"method":"fs/readBlock","params":{"handleId":"h1","offset":1,"len":3}}` + "\n" +
		`{"id":9,"method":"fs/close","params":{"handleId":"h1"}}` + "\n"
	var stdout bytes.Buffer
	if err := newSequentialStdioServer().Serve(context.Background(), strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	output := stdout.String()
	if !strings.Contains(output, encoded) || !strings.Contains(output, `"isFile":true`) || !strings.Contains(output, `"fileName":"hello.txt"`) || !strings.Contains(output, base64.StdEncoding.EncodeToString([]byte("ell"))) {
		t.Fatalf("stdout = %q", output)
	}
}

func TestFilesystemWirePathsRequirePathURIsLikeRust(t *testing.T) {
	nativePath := filepath.Join(t.TempDir(), "value.txt")
	tests := []struct {
		method string
		params any
	}{
		{MethodFSReadFile, FSReadFileParams{Path: nativePath}},
		{MethodFSOpen, FSOpenParams{HandleID: "h", Path: nativePath}},
		{MethodFSWriteFile, FSWriteFileParams{Path: nativePath}},
		{MethodFSCreateDirectory, FSCreateDirectoryParams{Path: nativePath}},
		{MethodFSGetMetadata, FSGetMetadataParams{Path: nativePath}},
		{MethodFSCanonicalize, FSCanonicalizeParams{Path: nativePath}},
		{MethodFSReadDirectory, FSReadDirectoryParams{Path: nativePath}},
		{MethodFSWalk, FSWalkParams{Path: nativePath}},
		{MethodFSRemove, FSRemoveParams{Path: nativePath}},
		{MethodFSCopy, FSCopyParams{SourcePath: nativePath, DestinationPath: pathToURI(nativePath)}},
	}
	for _, test := range tests {
		t.Run(test.method, func(t *testing.T) {
			_, err := NewServer().handleRequest(context.Background(), &request{
				Method: test.method,
				Params: mustMarshalRawMessage(t, test.params),
			})
			var failure *requestFailure
			if !errors.As(err, &failure) || failure.code != -32602 || !strings.Contains(failure.message, "absolute file URI") {
				t.Fatalf("handleRequest() error = %#v", err)
			}
		})
	}
}

func TestFilesystemWireSandboxPathsRequirePathURIsLikeRust(t *testing.T) {
	path := pathToURI(filepath.Join(t.TempDir(), "value.txt"))
	native := t.TempDir()
	for name, sandboxContext := range map[string]*FileSystemSandboxContext{
		"cwd":                 {CWD: native},
		"workspace root":      {WorkspaceRoots: []string{native}},
		"temporary directory": {TemporaryDirectories: []string{native}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewServer().handleRequest(context.Background(), &request{
				Method: MethodFSReadFile,
				Params: mustMarshalRawMessage(t, FSReadFileParams{Path: path, Sandbox: sandboxContext}),
			})
			var failure *requestFailure
			if !errors.As(err, &failure) || failure.code != -32602 || !strings.Contains(failure.message, "absolute file URI") {
				t.Fatalf("handleRequest() error = %#v", err)
			}
		})
	}
}

func TestNormalizeFSSandboxForWireIncludesTemporaryDirectoriesLikeRust(t *testing.T) {
	dir := t.TempDir()
	normalized, err := normalizeFSSandboxForWire(&FileSystemSandboxContext{TemporaryDirectories: []string{dir}})
	if err != nil {
		t.Fatalf("normalizeFSSandboxForWire() error = %v", err)
	}
	want := pathToURI(dir)
	if len(normalized.TemporaryDirectories) != 1 || normalized.TemporaryDirectories[0] != want {
		t.Fatalf("temporary directories = %#v, want [%q]", normalized.TemporaryDirectories, want)
	}
}

func TestResolvePathRejectsForeignPathURILikeRust(t *testing.T) {
	foreign := "file:///usr/local/file.txt"
	if runtime.GOOS != "windows" {
		foreign = "file:///C:/Users/Alice/file.txt"
	}
	if _, err := resolvePath(foreign); err == nil {
		t.Fatalf("resolvePath(%q) error = nil", foreign)
	}
}

func TestFilesystemHandleAndReadLimitsMatchRust(t *testing.T) {
	server := NewServer()
	path := filepath.Join(t.TempDir(), "value.txt")
	if err := os.WriteFile(path, []byte("abcdef"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	opened, err := server.openFile(&FSOpenParams{HandleID: "", Path: path})
	if err != nil || opened.HandleID != "" {
		t.Fatalf("openFile(empty handle) = %#v, %v", opened, err)
	}
	if _, err := server.openFile(&FSOpenParams{HandleID: "", Path: path}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("duplicate open error = %v", err)
	}
	for _, length := range []int{0, fileReadChunkSize + 1} {
		if _, err := server.readBlock(&FSReadBlockParams{HandleID: "", Len: length}); err == nil || !strings.Contains(err.Error(), "between 1") {
			t.Fatalf("readBlock(len=%d) error = %v", length, err)
		}
	}
	response, err := server.readBlock(&FSReadBlockParams{HandleID: "", Offset: 1, Len: 3})
	if err != nil || response.Chunk != base64.StdEncoding.EncodeToString([]byte("bcd")) || response.EOF {
		t.Fatalf("readBlock() = %#v, %v", response, err)
	}
	if _, err := server.closeFile(&FSCloseParams{HandleID: strings.Repeat("x", maxFileHandleIDBytes+1)}); err == nil {
		t.Fatal("closeFile(long handle) error = nil")
	}
	_, _ = server.closeFile(&FSCloseParams{HandleID: ""})
}

// Mirrors Rust #50162: capacity bounds registered handles and in-flight opens,
// and is released on failed opens and on close.
func TestFilesystemOpenCapacityBoundsInFlightOpensLikeRust(t *testing.T) {
	server := NewServer()
	path := filepath.Join(t.TempDir(), "value.txt")
	if err := os.WriteFile(path, []byte("abcdef"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	// A failed open releases its reserved slot.
	if _, err := server.openFile(&FSOpenParams{HandleID: "missing", Path: filepath.Join(t.TempDir(), "absent.txt")}); err == nil {
		t.Fatal("openFile(missing) error = nil")
	}
	if len(server.fileSlots) != 0 {
		t.Fatalf("slots in use after failed open = %d, want 0", len(server.fileSlots))
	}

	// A rejected duplicate releases its reserved slot as well.
	if _, err := server.openFile(&FSOpenParams{HandleID: "dup", Path: path}); err != nil {
		t.Fatalf("openFile(dup) error = %v", err)
	}
	if _, err := server.openFile(&FSOpenParams{HandleID: "dup", Path: path}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("duplicate open error = %v", err)
	}
	if len(server.fileSlots) != 1 {
		t.Fatalf("slots in use after duplicate = %d, want 1", len(server.fileSlots))
	}

	// Fill the capacity; the limit applies to registered handles.
	for i := 1; i < maxOpenFiles; i++ {
		if _, err := server.openFile(&FSOpenParams{HandleID: fmt.Sprintf("h-%d", i), Path: path}); err != nil {
			t.Fatalf("openFile(h-%d) error = %v", i, err)
		}
	}
	if len(server.fileSlots) != maxOpenFiles {
		t.Fatalf("slots in use = %d, want %d", len(server.fileSlots), maxOpenFiles)
	}
	if _, err := server.openFile(&FSOpenParams{HandleID: "overflow", Path: path}); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("overflow open error = %v", err)
	}

	// Closing one handle restores exactly one slot and admits a new open.
	if _, err := server.closeFile(&FSCloseParams{HandleID: "h-1"}); err != nil {
		t.Fatalf("closeFile(h-1) error = %v", err)
	}
	if len(server.fileSlots) != maxOpenFiles-1 {
		t.Fatalf("slots in use after close = %d, want %d", len(server.fileSlots), maxOpenFiles-1)
	}
	if _, err := server.openFile(&FSOpenParams{HandleID: "reused", Path: path}); err != nil {
		t.Fatalf("openFile(reused) error = %v", err)
	}
}

// Mirrors Rust #50162's concurrent-duplicate-ID coverage: exactly one open of a
// contested handle ID wins, and the losers release their reserved slots.
func TestFilesystemConcurrentDuplicateHandleIDsLikeRust(t *testing.T) {
	server := NewServer()
	path := filepath.Join(t.TempDir(), "value.txt")
	if err := os.WriteFile(path, []byte("abcdef"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	var mu sync.Mutex
	successes := 0
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := server.openFile(&FSOpenParams{HandleID: "race", Path: path}); err == nil {
				mu.Lock()
				successes++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if successes != 1 {
		t.Fatalf("concurrent duplicate opens succeeded %d times, want 1", successes)
	}
	if len(server.fileSlots) != 1 {
		t.Fatalf("slots in use = %d, want 1", len(server.fileSlots))
	}
	response, err := server.readBlock(&FSReadBlockParams{HandleID: "race", Len: 6})
	if err != nil || response.Chunk != base64.StdEncoding.EncodeToString([]byte("abcdef")) || response.EOF {
		t.Fatalf("readBlock(race) = %#v, %v", response, err)
	}
}

// Mirrors Rust #50162's retained-descriptor coverage: closing a handle frees
// its capacity immediately, while an operation that already pinned the file
// finishes on the still-open descriptor and only then releases it.
func TestFilesystemCloseReleasesCapacityWhileReadUsesFileLikeRust(t *testing.T) {
	server := NewServer()
	path := filepath.Join(t.TempDir(), "value.txt")
	if err := os.WriteFile(path, []byte("abcdef"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if _, err := server.openFile(&FSOpenParams{HandleID: "live", Path: path}); err != nil {
		t.Fatalf("openFile(live) error = %v", err)
	}
	entry, err := server.acquireFileHandle("live")
	if err != nil {
		t.Fatalf("acquireFileHandle(live) error = %v", err)
	}
	if _, err := server.closeFile(&FSCloseParams{HandleID: "live"}); err != nil {
		t.Fatalf("closeFile(live) error = %v", err)
	}
	if len(server.fileSlots) != 0 {
		t.Fatalf("slots in use after close = %d, want 0", len(server.fileSlots))
	}
	if _, err := server.openFile(&FSOpenParams{HandleID: "next", Path: path}); err != nil {
		t.Fatalf("openFile(next) error = %v", err)
	}
	buffer := make([]byte, 3)
	if count, readErr := entry.file.ReadAt(buffer, 1); readErr != nil || count != 3 || string(buffer) != "bcd" {
		t.Fatalf("retained read = %q, %v", buffer, readErr)
	}
	server.releaseFileHandle(entry)
	if _, readErr := entry.file.ReadAt(make([]byte, 1), 0); readErr == nil {
		t.Fatal("descriptor still open after the last pin was released")
	}
}

func TestFilesystemRequiredSandboxRejectsReadWhenDisabled(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows disabled sandbox rejection")
	}
	path := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	oldCommand := fsHelperCommandForExecutable
	fsHelperCommandForExecutable = func(string) []string {
		return []string{os.Args[0], "-test.run=^TestExecServerFSHelperProcess$", "--", FSHelperArg1}
	}
	defer func() { fsHelperCommandForExecutable = oldCommand }()
	params := &FSReadFileParams{
		Path: path,
		Sandbox: &FileSystemSandboxContext{
			Permissions:         json.RawMessage(`{"type":"managed","file_system":{"type":"restricted","entries":[{"path":{"type":"glob_pattern","pattern":"*.txt"},"access":"deny"}]},"network":"restricted"}`),
			CWD:                 filepath.Dir(path),
			WindowsSandboxLevel: "disabled",
		},
	}
	required, _, _, _, _, prepErr := prepareFSSandboxForOperation(params.Sandbox, MethodFSReadFile)
	if prepErr != nil || !required {
		t.Fatalf("expected restricted read: required=%v err=%v", required, prepErr)
	}
	response, err := readFile(context.Background(), params)
	var failure *requestFailure
	if !errors.As(err, &failure) || failure.code != -32602 || !strings.Contains(failure.message, "filesystem sandbox cannot be enforced") {
		t.Fatalf("disabled helper must reject restricted read, got response=%v err=%v", response, err)
	}

}

func TestReadFileRejectsFilesOverRustLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.bin")
	file, err := os.Create(path)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if err := file.Truncate(maxReadFileBytes + 1); err != nil {
		_ = file.Close()
		t.Fatalf("Truncate() error = %v", err)
	}
	_ = file.Close()
	if _, err := readFile(context.Background(), &FSReadFileParams{Path: path}); err == nil || !strings.Contains(err.Error(), "file is too large") {
		t.Fatalf("readFile(large) error = %v", err)
	}
}

func TestStdioFileSystemWalk(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "root.txt"), []byte("root"), 0o600); err != nil {
		t.Fatalf("WriteFile(root) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(nested, "note.txt"), []byte("nested"), 0o600); err != nil {
		t.Fatalf("WriteFile(nested) error = %v", err)
	}

	dirURI := pathToURI(dir)
	input := stdioInitialization + `{"id":1,"method":"fs/walk","params":{"path":` + quote(dirURI) + `,"options":{"maxDepth":4,"maxDirectories":10,"maxEntries":10,"followDirectorySymlinks":false}}}` + "\n" +
		`{"id":2,"method":"fs/walk","params":{"path":` + quote(dirURI) + `,"options":{"maxDepth":4,"maxDirectories":1,"maxEntries":10,"followDirectorySymlinks":false}}}` + "\n"
	var stdout bytes.Buffer
	if err := NewServer().Serve(context.Background(), strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	output := stdout.String()
	if !strings.Contains(output, `"kind":"directory"`) || !strings.Contains(output, `"kind":"file"`) || !strings.Contains(output, `"truncated":true`) {
		t.Fatalf("stdout = %q", output)
	}
}

func TestWalkPathEmptyDirectoryUsesEmptyArrays(t *testing.T) {
	response, err := walkPath(context.Background(), &FSWalkParams{Path: t.TempDir(), Options: FSWalkOptions{MaxDepth: 4, MaxDirectories: 10, MaxEntries: 10}})
	if err != nil {
		t.Fatalf("walkPath() error = %v", err)
	}
	data, err := json.Marshal(response)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if !strings.Contains(string(data), `"entries":[]`) || !strings.Contains(string(data), `"errors":[]`) {
		t.Fatalf("walk response = %s", data)
	}
}

func TestWalkPathUsesRustBreadthFirstOrderAndRequiresBounds(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}
	for path, contents := range map[string]string{
		filepath.Join(dir, "root.txt"):      "root",
		filepath.Join(nested, "nested.txt"): "nested",
	} {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatalf("WriteFile(%s) error = %v", path, err)
		}
	}
	response, err := walkPath(context.Background(), &FSWalkParams{Path: dir, Options: FSWalkOptions{MaxDepth: 4, MaxDirectories: 10, MaxEntries: 10}})
	if err != nil {
		t.Fatalf("walkPath() error = %v", err)
	}
	wantPaths := []string{
		pathToURI(nested),
		pathToURI(filepath.Join(dir, "root.txt")),
		pathToURI(filepath.Join(nested, "nested.txt")),
	}
	if len(response.Entries) != len(wantPaths) {
		t.Fatalf("walk entries = %#v", response.Entries)
	}
	for i, want := range wantPaths {
		if response.Entries[i].Path != want {
			t.Fatalf("walk entry %d = %#v, want path %q", i, response.Entries[i], want)
		}
	}
	if _, err := walkPath(context.Background(), &FSWalkParams{Path: dir}); err == nil || err.Error() != "filesystem walk limits must be greater than zero" {
		t.Fatalf("unbounded walk error = %v", err)
	}
}

func TestCanonicalizeMissingPathFailsLikeRust(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	if _, err := canonicalize(context.Background(), &FSCanonicalizeParams{Path: missing}); err == nil {
		t.Fatal("canonicalize(missing) error = nil")
	}
}

func TestStdioProcessReadWaitsForOutput(t *testing.T) {
	shell, args := waitOutputCommand()
	cwd := mustCurrentPathURI(t)
	input := stdioInitialization + `{"id":1,"method":"process/start","params":{"processId":"proc-wait","argv":[` + quote(shell)
	for _, arg := range args {
		input += `,` + quote(arg)
	}
	input += `],"cwd":` + quote(cwd) + `,"env":{},"tty":false,"pipeStdin":false}}` + "\n" +
		`{"id":2,"method":"process/read","params":{"processId":"proc-wait","afterSeq":0,"waitMs":1500}}` + "\n"
	var stdout bytes.Buffer
	if err := newSequentialStdioServer().Serve(context.Background(), strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	var read *ReadResponse
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		var envelope struct {
			ID     int           `json:"id"`
			Result *ReadResponse `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &envelope); err != nil {
			continue
		}
		if envelope.ID == 2 {
			read = envelope.Result
			break
		}
	}
	if read == nil {
		t.Fatalf("read response missing in %q", stdout.String())
	}
	if output := decodedChunks(read.Chunks, "stdout"); !strings.Contains(output, "delayed") {
		t.Fatalf("stdout chunks = %q response = %+v raw = %q", output, read, stdout.String())
	}
}

func TestStartProcessHonorsArg0(t *testing.T) {
	server := NewServer()
	arg0 := "codex-custom-arg0"
	if _, err := server.startProcess(context.Background(), &ExecParams{
		ProcessID: "proc-arg0",
		Argv:      []string{os.Args[0], "-test.run=TestExecServerArg0Helper"},
		CWD:       "",
		EnvPolicy: &ExecEnvPolicy{
			Inherit:               "core",
			IgnoreDefaultExcludes: true,
		},
		Env:  map[string]string{"CODEX_EXEC_SERVER_ARG0_HELPER": "1"},
		Arg0: &arg0,
	}); err != nil {
		t.Fatalf("startProcess() error = %v", err)
	}
	after := uint64(0)
	wait := uint64(5000)
	read, err := server.readProcess(&ReadParams{ProcessID: "proc-arg0", AfterSeq: &after, WaitMS: &wait})
	if err != nil {
		t.Fatalf("readProcess() error = %v", err)
	}
	output := decodedChunks(read.Chunks, "stdout")
	if output != arg0 {
		t.Fatalf("stdout = %q, want arg0 %q", output, arg0)
	}
}

func TestExecServerArg0Helper(t *testing.T) {
	if os.Getenv("CODEX_EXEC_SERVER_ARG0_HELPER") != "1" {
		return
	}
	_, _ = os.Stdout.WriteString(os.Args[0])
	os.Exit(0)
}

func TestChildEnvPolicy(t *testing.T) {
	params := &ExecParams{
		EnvPolicy: &ExecEnvPolicy{
			Inherit:               "none",
			IgnoreDefaultExcludes: true,
			Set:                   map[string]string{"FROM_POLICY": "yes"},
		},
		Env: map[string]string{"FROM_ENV": "yes"},
	}
	env := childEnv(params)
	wantLen := 2
	if runtime.GOOS == "windows" {
		wantLen = 3
		if env["PATHEXT"] != ".COM;.EXE;.BAT;.CMD" {
			t.Fatalf("childEnv() = %#v", env)
		}
	}
	if env["FROM_POLICY"] != "yes" || env["FROM_ENV"] != "yes" || len(env) != wantLen {
		t.Fatalf("childEnv() = %#v", env)
	}
}

func TestChildEnvAppliesExecutionMetadataLikeRust(t *testing.T) {
	threadID := "019d25f0-6728-7ce2-908f-c3c187323e5b"
	empty := ""
	for _, testCase := range []struct {
		name          string
		metadata      *ExecMetadata
		wantThread    string
		wantThreadSet bool
		wantCallID    string
		wantCallSet   bool
	}{
		{
			name:          "metadata wins over policy and overlay",
			metadata:      &ExecMetadata{ThreadID: &threadID, ToolCallID: execMetadataStringPtr("current-call")},
			wantThread:    threadID,
			wantThreadSet: true,
			wantCallID:    "current-call",
			wantCallSet:   true,
		},
		{
			name:        "missing thread clears stale context",
			metadata:    &ExecMetadata{ToolCallID: execMetadataStringPtr("call-only")},
			wantCallID:  "call-only",
			wantCallSet: true,
		},
		{
			name:          "empty call ID is preserved",
			metadata:      &ExecMetadata{ThreadID: &threadID, ToolCallID: &empty},
			wantThread:    threadID,
			wantThreadSet: true,
			wantCallSet:   true,
		},
		{
			name:          "NUL call ID is omitted",
			metadata:      &ExecMetadata{ThreadID: &threadID, ToolCallID: execMetadataStringPtr("bad\x00call")},
			wantThread:    threadID,
			wantThreadSet: true,
		},
		{
			name:          "no metadata preserves thread and removes call",
			wantThread:    "overlay-thread",
			wantThreadSet: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			params := &ExecParams{
				Metadata: testCase.metadata,
				EnvPolicy: &ExecEnvPolicy{
					Inherit:               "none",
					IgnoreDefaultExcludes: true,
					Set: map[string]string{
						"KEPT":               "policy",
						"CODEX_THREAD_ID":    "policy-thread",
						"CODEX_TOOL_CALL_ID": "policy-call",
					},
				},
				Env: map[string]string{
					"CODEX_THREAD_ID":    "overlay-thread",
					"CODEX_TOOL_CALL_ID": "overlay-call",
				},
			}
			env := childEnv(params)
			thread, threadSet := env["CODEX_THREAD_ID"]
			if thread != testCase.wantThread || threadSet != testCase.wantThreadSet {
				t.Fatalf("thread = %q, present=%t; want %q, present=%t; env=%#v",
					thread, threadSet, testCase.wantThread, testCase.wantThreadSet, env)
			}
			callID, callSet := env["CODEX_TOOL_CALL_ID"]
			if callID != testCase.wantCallID || callSet != testCase.wantCallSet {
				t.Fatalf("call id = %q, present=%t; want %q, present=%t; env=%#v",
					callID, callSet, testCase.wantCallID, testCase.wantCallSet, env)
			}
			if env["KEPT"] != "policy" {
				t.Fatalf("unrelated policy value changed: %#v", env)
			}
		})
	}
}

func TestChildEnvWithoutMetadataRemovesCaseVariantCallIDLikeRust(t *testing.T) {
	env := childEnv(&ExecParams{
		Env: map[string]string{
			"CODEX_THREAD_ID":    "prewarm-thread",
			"Codex_Thread_Id":    "mixed-thread",
			"CODEX_TOOL_CALL_ID": "stale-call",
			"Codex_Tool_Call_Id": "mixed-call",
			"codex_tool_call_id": "lower-call",
			"UNRELATED":          "kept",
		},
	})
	if env["CODEX_THREAD_ID"] != "prewarm-thread" || env["UNRELATED"] != "kept" {
		t.Fatalf("thread context or unrelated value changed: %#v", env)
	}
	if env["Codex_Thread_Id"] != "mixed-thread" {
		t.Fatalf("thread context was changed without metadata: %#v", env)
	}
	if runtime.GOOS == "windows" {
		for key := range env {
			if strings.EqualFold(key, "CODEX_TOOL_CALL_ID") {
				t.Fatalf("case-variant call id survived on Windows: %#v", env)
			}
		}
		return
	}
	if env["Codex_Tool_Call_Id"] != "mixed-call" || env["codex_tool_call_id"] != "lower-call" {
		t.Fatalf("Unix exact-name metadata handling changed case variants: %#v", env)
	}
}

func TestExecParamsMetadataWireShapeLikeRust(t *testing.T) {
	threadID := "019d25f0-6728-7ce2-908f-c3c187323e5b"
	callID := ""
	encoded, err := json.Marshal(ExecParams{
		ProcessID: "p1",
		Metadata:  &ExecMetadata{ThreadID: &threadID, ToolCallID: &callID},
		Argv:      []string{"echo"},
	})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if !strings.Contains(string(encoded), `"metadata":{"threadId":"`+threadID+`","toolCallId":""}`) {
		t.Fatalf("metadata wire shape = %s", encoded)
	}
	var decoded ExecParams
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if decoded.Metadata == nil || decoded.Metadata.ThreadID == nil || *decoded.Metadata.ThreadID != threadID ||
		decoded.Metadata.ToolCallID == nil || *decoded.Metadata.ToolCallID != "" {
		t.Fatalf("decoded metadata = %#v", decoded.Metadata)
	}
}

func execMetadataStringPtr(value string) *string {
	return &value
}

func TestChildEnvRemovesParentLifetimeControl(t *testing.T) {
	for _, params := range []*ExecParams{
		{Env: map[string]string{CodexExecServerExitOnStdinCloseEnvVar: "true", "KEEP": "yes"}},
		{
			EnvPolicy: &ExecEnvPolicy{Inherit: "all", IgnoreDefaultExcludes: true},
			Env:       map[string]string{CodexExecServerExitOnStdinCloseEnvVar: "true", "KEEP": "yes"},
		},
	} {
		env := childEnv(params)
		if hasEnvKey(env, CodexExecServerExitOnStdinCloseEnvVar) || env["KEEP"] != "yes" {
			t.Fatalf("childEnv() = %#v", env)
		}
	}
}

func TestCopyPathPreservesSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	root := t.TempDir()
	source := filepath.Join(root, "src")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatalf("MkdirAll(source) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(source, "target.txt"), []byte("target"), 0o600); err != nil {
		t.Fatalf("WriteFile(target) error = %v", err)
	}
	if err := os.Symlink("target.txt", filepath.Join(source, "target-link")); err != nil {
		t.Fatalf("Symlink(target-link) error = %v", err)
	}

	destination := filepath.Join(root, "dst")
	if _, err := copyPath(context.Background(), &FSCopyParams{SourcePath: source, DestinationPath: destination, Recursive: true}); err != nil {
		t.Fatalf("copyPath(directory) error = %v", err)
	}
	copiedLink := filepath.Join(destination, "target-link")
	info, err := os.Lstat(copiedLink)
	if err != nil {
		t.Fatalf("Lstat(copiedLink) error = %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("copied link mode = %v, want symlink", info.Mode())
	}
	target, err := os.Readlink(copiedLink)
	if err != nil {
		t.Fatalf("Readlink(copiedLink) error = %v", err)
	}
	if target != "target.txt" {
		t.Fatalf("copied link target = %q, want target.txt", target)
	}

	singleLink := filepath.Join(root, "single-link")
	if _, err := copyPath(context.Background(), &FSCopyParams{SourcePath: filepath.Join(source, "target-link"), DestinationPath: singleLink}); err != nil {
		t.Fatalf("copyPath(symlink) error = %v", err)
	}
	info, err = os.Lstat(singleLink)
	if err != nil {
		t.Fatalf("Lstat(singleLink) error = %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("single copied link mode = %v, want symlink", info.Mode())
	}
}

func TestGetMetadataIncludesCreatedAtOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("createdAtMs is only available through this backend on Windows")
	}
	path := filepath.Join(t.TempDir(), "created.txt")
	if err := os.WriteFile(path, []byte("created"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	metadata, err := getMetadata(context.Background(), &FSGetMetadataParams{Path: path})
	if err != nil {
		t.Fatalf("getMetadata() error = %v", err)
	}
	if metadata.CreatedAtMS == 0 {
		t.Fatalf("createdAtMs = 0, want Windows creation timestamp")
	}
}

func TestNoFollowSymlinkComponentRejectsLinkedPaths(t *testing.T) {
	// Rust #39659/#39666: no-follow operations reject links in any path
	// component.
	// Rust resolves the fixture root before no-follow operations; a temp path
	// under a symlinked ancestor such as macOS /var would otherwise be rejected.
	dir := canonicalTempDir(t)
	outside := canonicalTempDir(t)
	if err := os.WriteFile(filepath.Join(outside, "target.txt"), []byte("target"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "linked")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if linkPath, err := noFollowSymlinkComponent(filepath.Join(dir, "linked", "target.txt")); err != nil || linkPath == "" {
		t.Fatalf("noFollowSymlinkComponent = %q, %v; want linked component", linkPath, err)
	}
	plain := filepath.Join(dir, "plain.txt")
	if err := os.WriteFile(plain, []byte("plain"), 0o600); err != nil {
		t.Fatal(err)
	}
	if linkPath, err := noFollowSymlinkComponent(plain); err != nil || linkPath != "" {
		t.Fatalf("noFollowSymlinkComponent(plain) = %q, %v; want empty", linkPath, err)
	}
	// A leaf symlink is also rejected.
	if err := os.Symlink(filepath.Join(outside, "target.txt"), filepath.Join(dir, "leaf.txt")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if linkPath, err := noFollowSymlinkComponent(filepath.Join(dir, "leaf.txt")); err != nil || linkPath == "" {
		t.Fatalf("leaf symlink = %q, %v; want rejected", linkPath, err)
	}
}

func TestWriteFileNoFollowRejectsSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "linked")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	disabled := false
	_, err := writeFile(context.Background(), &FSWriteFileParams{
		Path:           filepath.Join(dir, "linked", "secret.txt"),
		DataBase64:     base64.StdEncoding.EncodeToString([]byte("evil")),
		FollowSymlinks: &disabled,
	})
	if err == nil || !strings.Contains(err.Error(), "traverses symlink") {
		t.Fatalf("no-follow write error = %v", err)
	}
	if data, readErr := os.ReadFile(filepath.Join(outside, "secret.txt")); readErr != nil || string(data) != "secret" {
		t.Fatalf("outside file mutated: %q, %v", data, readErr)
	}
}

func TestRemovePathDefaultsRecursiveAndForce(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "dir")
	if err := os.MkdirAll(filepath.Join(directory, "nested"), 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(directory, "nested", "file.txt"), []byte("data"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if _, err := removePath(context.Background(), &FSRemoveParams{Path: directory}); err != nil {
		t.Fatalf("removePath(default recursive) error = %v", err)
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatalf("Stat(directory) error = %v, want not exist", err)
	}
	if _, err := removePath(context.Background(), &FSRemoveParams{Path: filepath.Join(root, "missing")}); err != nil {
		t.Fatalf("removePath(default force missing) error = %v", err)
	}
}

func TestWriteFileInvalidBase64Message(t *testing.T) {
	_, err := writeFile(context.Background(), &FSWriteFileParams{Path: filepath.Join(t.TempDir(), "bad.txt"), DataBase64: "not base64"})
	if err == nil || !strings.Contains(err.Error(), "fs/writeFile requires valid base64 dataBase64") {
		t.Fatalf("writeFile() error = %v", err)
	}
}

func quote(value string) string {
	data, _ := json.Marshal(value)
	return string(data)
}

// newSequentialStdioServer dispatches one request at a time. The legacy stdio
// tests pipeline dependent requests and read their replies in order, so they
// select sequential dispatch explicitly (Rust #67263: `--concurrent-requests 1`).
func newSequentialStdioServer() *Server {
	server := NewServer()
	server.SetConcurrentRequests(1)
	return server
}

func mustCurrentPathURI(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd() error = %v", err)
	}
	return pathToURI(cwd)
}

func decodedChunks(chunks []outputChunk, stream string) string {
	var out strings.Builder
	for _, chunk := range chunks {
		if chunk.Stream != stream {
			continue
		}
		out.Write(chunk.Chunk)
	}
	return out.String()
}

// Mirrors Rust #49972: retained output keeps raw shared bytes while the wire
// still carries base64, and decoding returns independent owned bytes.
func TestOutputChunkSharesBytesAndSerializesBase64LikeRust(t *testing.T) {
	chunk := outputChunk{Seq: 1, Stream: "stdout", Chunk: []byte("hello")}
	encoded, err := json.Marshal(chunk)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	var wire map[string]any
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatalf("wire JSON error = %v", err)
	}
	if wire["chunk"] != base64.StdEncoding.EncodeToString([]byte("hello")) {
		t.Fatalf("wire chunk = %#v, want base64 hello", wire["chunk"])
	}
	var restored outputChunk
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if string(restored.Chunk) != "hello" {
		t.Fatalf("restored chunk = %q, want hello", restored.Chunk)
	}
}

func waitOutputCommand() (string, []string) {
	if runtime.GOOS == "windows" {
		return "powershell", []string{"-NoProfile", "-Command", "Start-Sleep -Milliseconds 100; Write-Output delayed"}
	}
	return "sh", []string{"-c", "sleep 0.1; printf 'delayed\n'"}
}

func TestStdioHTTPRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("x-codex-test") != "yes" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.Header.Get("x-codex-test"))
		}
		w.Header().Set("x-codex-response", "ok")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("response-body"))
	}))
	defer server.Close()

	body := base64.StdEncoding.EncodeToString([]byte("request-body"))
	input := stdioInitialization + `{"id":1,"method":"http/request","params":{"method":"POST","url":` + quote(server.URL) + `,"headers":[{"name":"x-codex-test","value":"yes"}],"bodyBase64":` + quote(body) + `,"requestId":"http-1"}}` + "\n"
	var stdout bytes.Buffer
	if err := NewServer().Serve(context.Background(), strings.NewReader(input), &stdout); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	output := stdout.String()
	var got struct {
		ID     int                 `json:"id"`
		Result HTTPRequestResponse `json:"result"`
	}
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		var candidate struct {
			ID     int                 `json:"id"`
			Result HTTPRequestResponse `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &candidate); err == nil && candidate.ID == 1 {
			got = candidate
		}
	}
	if got.Result.Status == 0 {
		t.Fatalf("stdout = %q, http response missing", output)
	}
	hasHeader := false
	for _, header := range got.Result.Headers {
		if strings.EqualFold(header.Name, "x-codex-response") && header.Value == "ok" {
			hasHeader = true
			break
		}
	}
	if got.Result.Status != http.StatusCreated || got.Result.BodyBase64 != base64.StdEncoding.EncodeToString([]byte("response-body")) || !hasHeader {
		t.Fatalf("stdout = %q", output)
	}
}

func TestHTTPRequestRejectsInvalidHeadersLikeRust(t *testing.T) {
	for name, header := range map[string]HTTPHeader{
		"name":  {Name: "Bad Header", Value: "bad-name"},
		"value": {Name: "X-Bad-Value", Value: "bad\nvalue"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := doHTTPRequest(context.Background(), &HTTPRequestParams{
				Method:  "GET",
				URL:     "http://127.0.0.1/",
				Headers: []HTTPHeader{header},
			})
			if err == nil || !strings.Contains(err.Error(), "header") {
				t.Fatalf("doHTTPRequest() error = %v", err)
			}
		})
	}
}

func TestHTTPRequestResolvesExecutorHeaderEnvironmentLikeRust(t *testing.T) {
	gotHeaders := make(chan http.Header, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		gotHeaders <- request.Header.Clone()
		writer.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	t.Setenv("NODE_REPL_AUTH_TOKEN", "executor-token")
	t.Setenv("LINEAR_API_KEY", "linear-token")
	authEnv := "NODE_REPL_AUTH_TOKEN"
	linearEnv := "LINEAR_API_KEY"
	if _, err := doHTTPRequest(context.Background(), &HTTPRequestParams{
		Method: http.MethodGet,
		URL:    upstream.URL,
		Headers: []HTTPHeader{
			{Name: "Authorization", Value: "Bearer ", ValueEnvVar: &authEnv},
			{Name: "X-Linear-Authorization", Value: "Bearer ", ValueEnvVar: &linearEnv},
		},
	}); err != nil {
		t.Fatalf("doHTTPRequest() error = %v", err)
	}
	got := <-gotHeaders
	if got.Get("Authorization") != "Bearer executor-token" ||
		got.Get("X-Linear-Authorization") != "Bearer linear-token" {
		t.Fatalf("resolved headers = %#v", got)
	}
}

func TestHTTPRequestRejectsInvalidExecutorHeaderEnvironmentLikeRust(t *testing.T) {
	t.Setenv("EMPTY_EXECUTOR_TOKEN", "")
	t.Setenv("OPENAI_API_KEY", "host-secret")
	tests := []struct {
		name string
		env  string
		want string
	}{
		{
			name: "missing",
			env:  "MISSING_EXECUTOR_TOKEN",
			want: "requires executor environment variable MISSING_EXECUTOR_TOKEN",
		},
		{
			name: "empty",
			env:  "EMPTY_EXECUTOR_TOKEN",
			want: "requires a non-empty executor environment variable EMPTY_EXECUTOR_TOKEN",
		},
		{
			name: "protected",
			env:  "openai_api_key",
			want: "cannot use executor environment variable openai_api_key",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			envVar := tt.env
			_, err := doHTTPRequest(context.Background(), &HTTPRequestParams{
				Method: http.MethodGet,
				URL:    "http://127.0.0.1:1/",
				Headers: []HTTPHeader{{
					Name:        "Authorization",
					Value:       "Bearer ",
					ValueEnvVar: &envVar,
				}},
			})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("doHTTPRequest() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestHTTPHeaderValueEnvVarWireShape(t *testing.T) {
	envVar := "NODE_REPL_AUTH_TOKEN"
	encoded, err := json.Marshal(HTTPHeader{Name: "Authorization", Value: "Bearer ", ValueEnvVar: &envVar})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if !bytes.Contains(encoded, []byte(`"valueEnvVar":"NODE_REPL_AUTH_TOKEN"`)) {
		t.Fatalf("encoded header = %s", encoded)
	}
	encoded, err = json.Marshal(HTTPHeader{Name: "X-Test", Value: "literal"})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if bytes.Contains(encoded, []byte("valueEnvVar")) {
		t.Fatalf("literal header unexpectedly emitted valueEnvVar: %s", encoded)
	}
}

func TestHTTPRequestValidatesMethodURLRedirectAndZeroTimeoutLikeRust(t *testing.T) {
	for name, params := range map[string]HTTPRequestParams{
		"empty-method":     {Method: "", URL: "http://127.0.0.1/"},
		"unsupported-url":  {Method: "GET", URL: "file:///tmp/value"},
		"missing-url-host": {Method: "GET", URL: "http:/value"},
		"redirect-case":    {Method: "GET", URL: "http://127.0.0.1/", RedirectPolicy: "STOP"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := doHTTPRequest(context.Background(), &params); err == nil {
				t.Fatal("doHTTPRequest() error = nil")
			}
		})
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	zero := uint64(0)
	if _, err := doHTTPRequest(context.Background(), &HTTPRequestParams{Method: "GET", URL: upstream.URL, TimeoutMS: &zero}); err == nil {
		t.Fatal("doHTTPRequest(timeoutMs=0) error = nil")
	}
}

func TestWebSocketHTTPRequestStreamsBodyAfterResponseLikeRust(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("alpha"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		_, _ = w.Write([]byte("beta"))
	}))
	defer upstream.Close()

	serverCtx, cancelServer := context.WithCancel(context.Background())
	defer cancelServer()
	urlCh := make(chan string, 1)
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- NewServer().ServeTransport(serverCtx, "ws://127.0.0.1:0", nil, &execServerURLChannelWriter{url: urlCh})
	}()
	var serverURL string
	select {
	case serverURL = <-urlCh:
	case <-time.After(3 * time.Second):
		t.Fatal("exec-server URL was not reported")
	}
	conn, _, err := websocket.Dial(context.Background(), serverURL, nil)
	if err != nil {
		t.Fatalf("Dial() error = %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	write := func(value any) {
		data, marshalErr := json.Marshal(value)
		if marshalErr != nil {
			t.Fatalf("Marshal() error = %v", marshalErr)
		}
		if writeErr := conn.Write(context.Background(), websocket.MessageText, data); writeErr != nil {
			t.Fatalf("Write() error = %v", writeErr)
		}
	}
	read := func() map[string]json.RawMessage {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, data, readErr := conn.Read(ctx)
		if readErr != nil {
			t.Fatalf("Read() error = %v", readErr)
		}
		var message map[string]json.RawMessage
		if unmarshalErr := json.Unmarshal(data, &message); unmarshalErr != nil {
			t.Fatalf("Unmarshal() error = %v", unmarshalErr)
		}
		return message
	}
	write(map[string]any{"id": 1, "method": MethodInitialize, "params": InitializeParams{ClientName: "http-stream-test"}})
	_ = read()
	write(map[string]any{"method": MethodInitialized, "params": map[string]any{}})
	write(map[string]any{"id": 2, "method": MethodHTTPRequest, "params": HTTPRequestParams{
		Method: "GET", URL: upstream.URL, RequestID: "http-stream", StreamResponse: true,
	}})
	responseMessage := read()
	if len(responseMessage["id"]) == 0 || len(responseMessage["result"]) == 0 || len(responseMessage["method"]) != 0 {
		t.Fatalf("first streamed message = %#v", responseMessage)
	}
	var response HTTPRequestResponse
	if err := json.Unmarshal(responseMessage["result"], &response); err != nil || response.Status != http.StatusOK || response.BodyBase64 != "" {
		t.Fatalf("stream response = %#v, %v", response, err)
	}
	var body strings.Builder
	lastSeq := uint64(0)
	for {
		message := read()
		var method string
		_ = json.Unmarshal(message["method"], &method)
		if method != MethodHTTPRequestBodyDelta {
			t.Fatalf("stream notification method = %q", method)
		}
		var delta HTTPRequestBodyDeltaNotification
		if err := json.Unmarshal(message["params"], &delta); err != nil {
			t.Fatalf("delta unmarshal error = %v", err)
		}
		if delta.RequestID != "http-stream" || delta.Seq != lastSeq+1 {
			t.Fatalf("delta = %#v after seq %d", delta, lastSeq)
		}
		lastSeq = delta.Seq
		data, _ := base64.StdEncoding.DecodeString(delta.DeltaBase64)
		body.Write(data)
		if delta.Done {
			if delta.Error != nil || body.String() != "alphabeta" {
				t.Fatalf("stream terminal delta = %#v body=%q", delta, body.String())
			}
			break
		}
	}
	cancelServer()
	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatalf("exec-server shutdown error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("exec-server did not stop")
	}
}

func TestHTTPBodyStreamRequestIDsAreConnectionScopedAndReusableAfterTerminalDeltaLikeRust(t *testing.T) {
	ctx := withHTTPBodyStreamRegistry(context.Background())
	release, err := reserveHTTPBodyStream(ctx, "same-id")
	if err != nil {
		t.Fatalf("reserveHTTPBodyStream() error = %v", err)
	}
	if _, err := reserveHTTPBodyStream(ctx, "same-id"); err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("duplicate reserve error = %v", err)
	}
	release()
	releaseAgain, err := reserveHTTPBodyStream(ctx, "same-id")
	if err != nil {
		t.Fatalf("reserve after release error = %v", err)
	}
	releaseAgain()
	otherConnection := withHTTPBodyStreamRegistry(context.Background())
	otherRelease, err := reserveHTTPBodyStream(otherConnection, "same-id")
	if err != nil {
		t.Fatalf("other connection reserve error = %v", err)
	}
	otherRelease()
}

func TestParseListenURLLikeRust(t *testing.T) {
	tests := []struct {
		name      string
		listenURL string
		want      ListenTransport
		wantErr   string
	}{
		{
			name:      "default",
			listenURL: DefaultListenURL,
			want:      ListenTransport{Kind: ListenKindWebSocket, Address: "127.0.0.1:0"},
		},
		{
			name:      "stdio",
			listenURL: "stdio",
			want:      ListenTransport{Kind: ListenKindStdio},
		},
		{
			name:      "stdio url",
			listenURL: "stdio://",
			want:      ListenTransport{Kind: ListenKindStdio},
		},
		{
			name:      "websocket",
			listenURL: "ws://127.0.0.1:1234",
			want:      ListenTransport{Kind: ListenKindWebSocket, Address: "127.0.0.1:1234"},
		},
		{
			name:      "hostname rejected",
			listenURL: "ws://localhost:1234",
			wantErr:   "invalid websocket --listen URL `ws://localhost:1234`; expected `ws://IP:PORT`",
		},
		{
			name:      "unsupported scheme",
			listenURL: "http://127.0.0.1:1234",
			wantErr:   "unsupported --listen URL `http://127.0.0.1:1234`; expected `ws://IP:PORT` or `stdio`",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseListenURL(tt.listenURL)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("ParseListenURL error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseListenURL returned error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("ParseListenURL = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestWebSocketTransportServesInitializeAndRejectsOrigin(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	urlCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- NewServer().ServeTransport(ctx, "ws://127.0.0.1:0", nil, &execServerURLChannelWriter{url: urlCh})
	}()
	listenURL := waitForExecServerListenURL(t, urlCh)

	client := &http.Client{Timeout: time.Second}
	readyURL := "http://" + strings.TrimPrefix(listenURL, "ws://") + "/readyz"
	response, err := client.Get(readyURL)
	if err != nil {
		t.Fatalf("GET /readyz error = %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("/readyz status = %d", response.StatusCode)
	}

	dialCtx, dialCancel := context.WithTimeout(context.Background(), time.Second)
	_, originResponse, err := websocket.Dial(dialCtx, listenURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"https://evil.example"}},
	})
	dialCancel()
	if err == nil {
		t.Fatal("websocket dial with Origin should fail")
	}
	if originResponse == nil || originResponse.StatusCode != http.StatusForbidden {
		t.Fatalf("origin response = %#v, err = %v", originResponse, err)
	}

	dialCtx, dialCancel = context.WithTimeout(context.Background(), time.Second)
	conn, _, err := websocket.Dial(dialCtx, listenURL, nil)
	dialCancel()
	if err != nil {
		t.Fatalf("websocket dial error = %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	rpcCtx, rpcCancel := context.WithTimeout(context.Background(), time.Second)
	defer rpcCancel()
	if err := conn.Write(rpcCtx, websocket.MessageText, []byte("not-json")); err != nil {
		t.Fatalf("write malformed JSON error = %v", err)
	}
	messageType, data, err := conn.Read(rpcCtx)
	if err != nil {
		t.Fatalf("read malformed JSON response error = %v", err)
	}
	if messageType != websocket.MessageText || !bytes.Contains(data, []byte(`"id":-1`)) || !bytes.Contains(data, []byte(`"code":-32600`)) || !bytes.Contains(data, []byte("failed to parse websocket JSON-RPC message from exec-server websocket")) {
		t.Fatalf("malformed JSON response = %s", data)
	}
	if err := conn.Write(rpcCtx, websocket.MessageText, []byte(`{"id":1,"method":"initialize","params":{"clientName":"ws-test"}}`)); err != nil {
		t.Fatalf("write initialize error = %v", err)
	}
	messageType, data, err = conn.Read(rpcCtx)
	if err != nil {
		t.Fatalf("read initialize response error = %v", err)
	}
	if messageType != websocket.MessageText {
		t.Fatalf("message type = %v", messageType)
	}
	if !bytes.Contains(data, []byte(`"id":1`)) || !bytes.Contains(data, []byte(`"sessionId"`)) {
		t.Fatalf("initialize response = %s", data)
	}
	if err := conn.Write(rpcCtx, websocket.MessageText, []byte(`{"id":2,"result":null}`)); err != nil {
		t.Fatalf("write unexpected client response error = %v", err)
	}
	if _, _, err := conn.Read(rpcCtx); err == nil {
		t.Fatal("websocket stayed open after unexpected client response")
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("ServeTransport returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ServeTransport did not stop after context cancellation")
	}
}

func waitForExecServerListenURL(t *testing.T, urlCh <-chan string) string {
	t.Helper()
	select {
	case line := <-urlCh:
		if strings.HasPrefix(line, "ws://") {
			return line
		}
		t.Fatalf("exec-server listen URL has unexpected value: %q", line)
	case <-time.After(time.Second):
		t.Fatal("exec-server listen URL was not written")
	}
	return ""
}

// TestEnvironmentConfigReadCapabilityMatchesDispatchLikeRust freezes the
// invariant that `environment/info` advertises only the requests the server can
// actually serve. Rust 646f7c0a91 defines `environmentConfigRead` as "whether
// this executor supports the `environmentConfig/read` request" and Rust's local
// environment sets the bit because its handler is registered
// (exec-server/src/server/registry.rs); Go's server follows the same rule, so a
// stub without a reader reports false and answers `environmentConfig/read` with
// an unavailable error, while the exec-server command installs
// execserver/hostconfig and advertises true.
func TestEnvironmentConfigReadCapabilityMatchesDispatchLikeRust(t *testing.T) {
	readRequest := `{"id":3,"method":"environmentConfig/read","params":{"cwd":"file:///tmp","configPaths":[["mcp_servers"]],"requirementsPaths":[["mcp_servers"]]}}` + "\n"
	prefix := `{"id":1,"method":"initialize","params":{"clientName":"test"}}` + "\n" +
		`{"method":"initialized","params":{}}` + "\n" +
		`{"id":2,"method":"environment/info","params":{}}` + "\n"

	// A bare stub has no reader: false, and the request is reported as
	// unavailable rather than silently answered.
	var stubStdout bytes.Buffer
	if err := NewServer().Serve(context.Background(), strings.NewReader(prefix+readRequest), &stubStdout); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	stubOutput := stubStdout.String()
	if strings.Contains(stubOutput, `"environmentConfigRead":true`) {
		t.Fatalf("bare stub advertises environmentConfigRead: %q", stubOutput)
	}
	if !strings.Contains(stubOutput, `"code":-32603`) || !strings.Contains(stubOutput, "executor-local config read is not available") {
		t.Fatalf("bare stub should report the read as unavailable: %q", stubOutput)
	}

	// With a reader installed the bit flips and the request is dispatched.
	server := NewServer()
	server.SetEnvironmentConfigReader(stubEnvironmentConfigReader{})
	var stdout bytes.Buffer
	if err := server.Serve(context.Background(), strings.NewReader(prefix+readRequest), &stdout); err != nil {
		t.Fatalf("Serve() error = %v", err)
	}
	output := stdout.String()
	if !strings.Contains(output, `"environmentConfigRead":true`) {
		t.Fatalf("environment/info should advertise environmentConfigRead with a reader: %q", output)
	}
	if !strings.Contains(output, `"source":"stub-layer"`) {
		t.Fatalf("environmentConfig/read should return the reader result: %q", output)
	}
}

type stubEnvironmentConfigReader struct{}

func (stubEnvironmentConfigReader) ReadEnvironmentConfig(params *EnvironmentConfigReadParams, preferMXC *bool) (*EnvironmentConfigReadResponse, error) {
	codexHome := "file:///tmp"
	return &EnvironmentConfigReadResponse{
		CodexHomeDir: codexHome,
		Config: EnvironmentConfigLayerStack{
			Layers: []EnvironmentConfigLayer{{Source: "stub-layer", BaseDir: codexHome, TOML: "[mcp_servers]\n"}},
		},
		Requirements: EnvironmentConfigLayerStack{},
	}, nil
}

// TestEnvironmentInfoRoundTripsPrependPathDirsLikeRust mirrors Rust #49360
// (`environment_info_preserves_executor_metadata`): executor-reported PATH
// directories ride the wire as `prependPathDirs`, parse back into the same
// list, and an empty list stays off the wire so legacy servers round-trip.
func TestEnvironmentInfoRoundTripsPrependPathDirsLikeRust(t *testing.T) {
	raw := []byte(`{"shell":{"name":"powershell","path":"powershell.exe"},` +
		`"executorVersion":"1.2.3-alpha.4",` +
		`"cwd":null,"userHomeDir":"file:///C:/Users/remote","platformOs":"windows",` +
		`"prependPathDirs":["file:///C:/tools/bin","file:///D:/tools/bin"],` +
		`"temporaryDirectories":["file:///C:/Temp"],"capabilities":{}}`)
	var info EnvironmentInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("Unmarshal EnvironmentInfo error = %v", err)
	}
	want := []string{"file:///C:/tools/bin", "file:///D:/tools/bin"}
	if len(info.PrependPathDirs) != len(want) {
		t.Fatalf("PrependPathDirs = %#v, want %#v", info.PrependPathDirs, want)
	}
	for i, dir := range want {
		if info.PrependPathDirs[i] != dir {
			t.Fatalf("PrependPathDirs[%d] = %q, want %q", i, info.PrependPathDirs[i], dir)
		}
	}
	encoded, err := json.Marshal(info)
	if err != nil {
		t.Fatalf("Marshal EnvironmentInfo error = %v", err)
	}
	// Rust keeps the field on the wire, in priority order, whenever it is set.
	if !strings.Contains(string(encoded), `"prependPathDirs":["file:///C:/tools/bin","file:///D:/tools/bin"]`) {
		t.Fatalf("marshaled environment info lost prependPathDirs: %s", encoded)
	}

	// Rust #49360: older servers omit the field, so it defaults to an empty list.
	var legacy EnvironmentInfo
	if err := json.Unmarshal([]byte(`{"shell":{"name":"zsh","path":"/bin/zsh"}}`), &legacy); err != nil {
		t.Fatalf("Unmarshal legacy EnvironmentInfo error = %v", err)
	}
	if legacy.PrependPathDirs != nil {
		t.Fatalf("legacy executor PrependPathDirs = %#v, want nil", legacy.PrependPathDirs)
	}
	empty, err := json.Marshal(EnvironmentInfo{Shell: ShellInfo{Name: "bash", Path: "/bin/bash"}})
	if err != nil {
		t.Fatalf("Marshal empty EnvironmentInfo error = %v", err)
	}
	if strings.Contains(string(empty), "prependPathDirs") {
		t.Fatalf("empty prependPathDirs should be omitted from the wire: %s", empty)
	}
}

// TestLocalEnvironmentInfoReportsPackagedPathDirLikeRust mirrors Rust #49360:
// the local executor populates `prependPathDirs` from the install's packaged
// `codex-path` directory (`InstallContext.package_layout.path_dir`), and
// reports none when this install has no package layout.
func TestLocalEnvironmentInfoReportsPackagedPathDirLikeRust(t *testing.T) {
	dir := t.TempDir()
	previous := installContextForEnvironmentInfo
	defer func() { installContextForEnvironmentInfo = previous }()
	installContextForEnvironmentInfo = func() *install.InstallContext {
		return &install.InstallContext{
			PackageLayout: &install.CodexPackageLayout{PathDir: &dir},
		}
	}

	info := localEnvironmentInfo()
	uri, err := utils.FromHostNativePath(dir)
	if err != nil {
		t.Fatalf("FromHostNativePath(%q) error = %v", dir, err)
	}
	if len(info.PrependPathDirs) != 1 || info.PrependPathDirs[0] != uri.String() {
		t.Fatalf("PrependPathDirs = %#v, want [%q]", info.PrependPathDirs, uri.String())
	}
	encoded, err := json.Marshal(info)
	if err != nil {
		t.Fatalf("Marshal EnvironmentInfo error = %v", err)
	}
	if !strings.Contains(string(encoded), `"prependPathDirs":["`+uri.String()+`"]`) {
		t.Fatalf("environment/info did not report the packaged codex-path dir: %s", encoded)
	}

	// An install without a package layout reports no directories at all.
	installContextForEnvironmentInfo = func() *install.InstallContext {
		return &install.InstallContext{}
	}
	empty := localEnvironmentInfo()
	if empty.PrependPathDirs != nil {
		t.Fatalf("PrependPathDirs = %#v, want nil without a package layout", empty.PrependPathDirs)
	}
	emptyWire, err := json.Marshal(empty)
	if err != nil {
		t.Fatalf("Marshal EnvironmentInfo error = %v", err)
	}
	if strings.Contains(string(emptyWire), "prependPathDirs") {
		t.Fatalf("environment/info should omit an empty prependPathDirs: %s", emptyWire)
	}
}

func TestSuccessfulSandboxProcessSkipsDenialInferenceLikeRust(t *testing.T) {
	state := &processState{
		id:          "successful-sandbox",
		nextSeq:     1,
		sandboxType: sandbox.SandboxTypeLinuxSeccomp,
	}
	state.cond = sync.NewCond(&state.mu)
	state.mu.Lock()
	state.appendLocked("stderr", []byte("bash: /workspace/locked: Permission denied"))
	state.mu.Unlock()
	exitCode := 0
	state.finishWithCode(nil, &exitCode)

	state.mu.Lock()
	response := state.readLocked(0, nil)
	state.mu.Unlock()
	if !response.Exited || response.SandboxDenied || response.ExitCode == nil || *response.ExitCode != 0 {
		t.Fatalf("successful sandbox response = %#v", response)
	}
}
