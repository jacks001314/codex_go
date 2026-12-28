package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/cli"
	"codex_go/config"
	codextea "codex_go/tui/tea"
)

func searchMCPBool(value bool) *bool { return &value }

// Mirrors Rust app-server-client#66907 apply_search_preference defaults and exceptions.
func TestApplySearchMCPPreferenceLikeRust(t *testing.T) {
	builtin := appserver.ThreadSourceUser
	feature := appserver.ThreadSource("temporary")
	emptyFeature := appserver.ThreadSource("")
	agentCreated := appserver.ThreadSourceAgentCreated
	emptyEnvs := []map[string]any{}
	nonEmptyEnvs := []map[string]any{{"environmentId": "local"}}

	start := applySearchMCPPreference(appserver.ThreadStartParams{}).(appserver.ThreadStartParams)
	if start.UseSearchMcp == nil || !*start.UseSearchMcp {
		t.Fatalf("thread/start default useSearchMcp = %#v, want true", start.UseSearchMcp)
	}
	explicitFalse := applySearchMCPPreference(appserver.ThreadStartParams{UseSearchMcp: searchMCPBool(false)}).(appserver.ThreadStartParams)
	if explicitFalse.UseSearchMcp == nil || *explicitFalse.UseSearchMcp {
		t.Fatalf("thread/start explicit false was overwritten: %#v", explicitFalse.UseSearchMcp)
	}

	resume := applySearchMCPPreference(&appserver.ThreadResumeParams{ThreadID: "t"}).(*appserver.ThreadResumeParams)
	if resume.UseSearchMcp == nil || !*resume.UseSearchMcp {
		t.Fatalf("thread/resume default useSearchMcp = %#v, want true", resume.UseSearchMcp)
	}
	explicitResumeTrue := applySearchMCPPreference(appserver.ThreadResumeParams{ThreadID: "t", UseSearchMcp: searchMCPBool(true)}).(appserver.ThreadResumeParams)
	if explicitResumeTrue.UseSearchMcp == nil || !*explicitResumeTrue.UseSearchMcp {
		t.Fatalf("thread/resume explicit true = %#v", explicitResumeTrue.UseSearchMcp)
	}

	fork := applySearchMCPPreference(appserver.ThreadForkParams{ThreadID: "t"}).(appserver.ThreadForkParams)
	if fork.UseSearchMcp == nil || !*fork.UseSearchMcp {
		t.Fatalf("thread/fork default useSearchMcp = %#v, want true", fork.UseSearchMcp)
	}
	predictionFork := applySearchMCPPreference(appserver.ThreadForkParams{
		ThreadID:                   "t",
		ExperimentalPredictionMode: true,
	}).(appserver.ThreadForkParams)
	if predictionFork.UseSearchMcp != nil {
		t.Fatalf("prediction fork useSearchMcp = %#v, want nil", predictionFork.UseSearchMcp)
	}
	explicitForkFalse := applySearchMCPPreference(appserver.ThreadForkParams{ThreadID: "t", UseSearchMcp: searchMCPBool(false)}).(appserver.ThreadForkParams)
	if explicitForkFalse.UseSearchMcp == nil || *explicitForkFalse.UseSearchMcp {
		t.Fatalf("thread/fork explicit false = %#v", explicitForkFalse.UseSearchMcp)
	}

	cases := []struct {
		name   string
		params appserver.ThreadStartParams
		want   bool
	}{
		{"feature source and empty environments skip", appserver.ThreadStartParams{ThreadSource: &feature, Environments: emptyEnvs}, false},
		{"empty feature source and empty environments skip", appserver.ThreadStartParams{ThreadSource: &emptyFeature, Environments: emptyEnvs}, false},
		{"agent-created feature and empty environments skip", appserver.ThreadStartParams{ThreadSource: &agentCreated, Environments: emptyEnvs}, false},
		{"builtin source with empty environments applies", appserver.ThreadStartParams{ThreadSource: &builtin, Environments: emptyEnvs}, true},
		{"nil environments applies", appserver.ThreadStartParams{ThreadSource: &feature, Environments: nil}, true},
		{"non-empty environments applies", appserver.ThreadStartParams{ThreadSource: &feature, Environments: nonEmptyEnvs}, true},
	}
	for _, tc := range cases {
		got := applySearchMCPPreference(tc.params).(appserver.ThreadStartParams)
		has := got.UseSearchMcp != nil && *got.UseSearchMcp
		if has != tc.want {
			t.Fatalf("%s: useSearchMcp=%#v, want injected=%v", tc.name, got.UseSearchMcp, tc.want)
		}
	}
	original := appserver.ThreadStartParams{CWD: "x"}
	_ = applySearchMCPPreference(original)
	if original.UseSearchMcp != nil {
		t.Fatal("value-form apply mutated its input")
	}
}

func TestEncodeSearchMCPParamsLikeRust(t *testing.T) {
	disabled := &remoteAppServerTUIClient{preferSearchMcp: false}
	raw, err := encodeSearchMCPParams(disabled, appserver.ThreadResumeParams{ThreadID: "t"})
	if err != nil {
		t.Fatalf("encode disabled: %v", err)
	}
	if strings.Contains(string(raw), "useSearchMcp") {
		t.Fatalf("disabled client encoded useSearchMcp: %s", raw)
	}
	enabled := &remoteAppServerTUIClient{preferSearchMcp: true}
	raw, err = encodeSearchMCPParams(enabled, appserver.ThreadResumeParams{ThreadID: "t"})
	if err != nil {
		t.Fatalf("encode enabled: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode enabled: %v", err)
	}
	if decoded["useSearchMcp"] != true {
		t.Fatalf("enabled resume payload = %s, want useSearchMcp=true", raw)
	}
	raw, err = encodeSearchMCPParams(enabled, appserver.ThreadStartParams{UseSearchMcp: searchMCPBool(false)})
	if err != nil {
		t.Fatalf("encode explicit false: %v", err)
	}
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded["useSearchMcp"] != false {
		t.Fatalf("explicit false payload = %s (%v), want false", raw, err)
	}
}

// Mirrors Rust tui/update_versions.rs::search_mcp_requires_a_compatible_daemon.
func TestDaemonSupportsSearchMCPLikeRust(t *testing.T) {
	cases := []struct {
		client, server string
		want           bool
	}{
		{"0.9.0", "0.9.0", true},
		{"0.9.0", "0.10.0", true},
		{"0.10.0", "0.9.0", false},
		{"0.10.0", "0.10.0-alpha.1", false},
		{"0.10.0", "unknown", false},
		{"0.10.0", "", false},
		{"0.0.0", "0.0.0", true},
		{"0.0.0", "0.10.0", false},
		// semver::Version::parse rejects a v prefix, partial versions, whitespace,
		// and non-ASCII identifiers; x/mod/semver alone accepts the first form.
		{"v0.9.0", "0.10.0", false},
		{"0.9.0", "v0.10.0", false},
		{"V0.9.0", "0.10.0", false},
		{"0.9", "0.10.0", false},
		{"1", "1.0.0", false},
		{" 0.9.0", "0.10.0", false},
		{"0.9.0 ", "0.10.0", false},
		{"0.9.0", "0.10.0\n", false},
		{"0.09.0", "0.10.0", false},
		{"0.9.00", "0.10.0", false},
		{"0.9.0-alpha.01", "0.10.0", false},
		{"0.9.0-alpha..1", "0.10.0", false},
		{"0.9.0-", "0.10.0", false},
		{"0.9.0+", "0.10.0", false},
		{"0.9.0+meta..1", "0.10.0", false},
		{"0.9.0+meta+more", "0.10.0", false},
		{"0.9.0", "999999999999999999999999999999.0.0", false},
		// Numeric prerelease identifiers compare by number; build metadata is ignored.
		{"0.10.0-alpha.9", "0.10.0-alpha.10", true},
		{"0.10.0-alpha.10", "0.10.0-alpha.9", false},
		{"0.10.0", "0.10.0+build.01", true},
		{"0.10.0+build.01", "0.10.0", true},
		{"0.10.0-rc.1+001", "0.10.0-rc.1+009", true},
		{"0.10.0-rc.1", "0.10.0-rc.1.0", true},
		{"0.0.0+build", "0.0.0", true},
		{"0.0.0", "0.0.0+build", false},
	}
	for _, tc := range cases {
		if got := daemonSupportsSearchMCP(tc.client, tc.server); got != tc.want {
			t.Fatalf("daemonSupportsSearchMCP(%q, %q) = %v, want %v", tc.client, tc.server, got, tc.want)
		}
	}
}

// Mirrors Rust AppServerTarget::LocalDaemon: only an implicit local socket or
// verified default daemon socket uses the preference, and only when pinned true.
func TestIsLocalDaemonSearchMCPTargetLikeRust(t *testing.T) {
	home := privateTempHome(t)
	t.Setenv("CODEX_HOME", home)
	defaultSocket := defaultLocalDaemonSocketPath()
	prepareTestPrivateSocketDir(t, filepath.Dir(defaultSocket))
	assertVerifiedDefaultSocket(t, defaultSocket)

	truePref := &cli.RootOptions{PreferSearchMCP: searchMCPBool(true)}
	falsePref := &cli.RootOptions{PreferSearchMCP: searchMCPBool(false)}
	explicitDefault := &cli.RootOptions{Remote: "unix://", PreferSearchMCP: searchMCPBool(true)}
	explicitFalse := &cli.RootOptions{Remote: "unix://", PreferSearchMCP: searchMCPBool(false)}
	defaultEndpoint := appserverdaemon.NewUnixSocketEndpoint(defaultSocket)
	nonDefault := appserverdaemon.NewUnixSocketEndpoint(filepath.Join(home, "elsewhere.sock"))
	explicitNonDefault := &cli.RootOptions{Remote: "unix://" + filepath.Join(home, "elsewhere.sock"), PreferSearchMCP: searchMCPBool(true)}
	loopback := appserverdaemon.NewWebSocketEndpoint("ws://127.0.0.1:4500/rpc", nil)

	if isLocalDaemonSearchMCPTarget(truePref, nil) {
		t.Fatal("nil endpoint must not be a local daemon target")
	}
	if isLocalDaemonSearchMCPTarget(truePref, appserverdaemon.NewCloudEndpoint()) {
		t.Fatal("cloud must not be a local daemon target")
	}
	if isLocalDaemonSearchMCPTarget(truePref, loopback) {
		t.Fatal("loopback websocket must remain Remote")
	}
	if isLocalDaemonSearchMCPTarget(explicitNonDefault, nonDefault) {
		t.Fatal("explicit non-default unix socket must remain Remote")
	}
	if isLocalDaemonSearchMCPTarget(falsePref, defaultEndpoint) {
		t.Fatal("disabled preference must not enable local daemon target")
	}
	if !isLocalDaemonSearchMCPTarget(truePref, defaultEndpoint) {
		t.Fatal("implicit verified local daemon with preference enabled must be accepted")
	}
	if !isLocalDaemonSearchMCPTarget(explicitDefault, defaultEndpoint) {
		t.Fatal("explicit verified default daemon socket with preference enabled must be accepted")
	}
	if isLocalDaemonSearchMCPTarget(explicitFalse, defaultEndpoint) {
		t.Fatal("explicit default daemon socket with preference disabled must not be accepted")
	}
}

func TestSearchMCPPreferencePinAndSettingsRestoreLikeRust(t *testing.T) {
	home := privateTempHome(t)
	t.Setenv("CODEX_HOME", home)
	if err := os.WriteFile(config.ConfigPath(home), []byte("[features]\nprefer_search_mcp = true\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	root := &cli.RootOptions{}
	pinInteractiveSearchMCPPreference(root)
	if root.PreferSearchMCP == nil || !*root.PreferSearchMCP {
		t.Fatalf("pinned preference = %#v, want true", root.PreferSearchMCP)
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte("[features]\nprefer_search_mcp = false\n"), 0o600); err != nil {
		t.Fatalf("rewrite config: %v", err)
	}
	if !effectiveSearchMCPPreference(root) {
		t.Fatal("config reload changed the launch-pinned preference")
	}
	settings := codextea.SettingsWriteResult{FeatureSettings: map[string]bool{"prefer_search_mcp": false}}
	restoreSearchMCPFeatureSettings(&settings, root)
	if !settings.FeatureSettings["prefer_search_mcp"] {
		t.Fatalf("settings restored feature map = %#v, want pinned true", settings.FeatureSettings)
	}
	settings = codextea.SettingsWriteResult{FeatureSettings: map[string]bool{"prefer_search_mcp": true}}
	restoreSearchMCPFeatureSettings(&settings, &cli.RootOptions{PreferSearchMCP: searchMCPBool(false)})
	if _, present := settings.FeatureSettings["prefer_search_mcp"]; present {
		t.Fatalf("settings with pinned false = %#v, want prefer_search_mcp omitted", settings.FeatureSettings)
	}
}

func TestSessionSearchMCPPreferenceRootMergesSubcommandLikeRust(t *testing.T) {
	home := privateTempHome(t)
	t.Setenv("CODEX_HOME", home)
	oldCWD, newCWD := t.TempDir(), t.TempDir()
	if err := os.WriteFile(config.ConfigPath(home), []byte("[profiles.dev]\n"), 0o600); err != nil {
		t.Fatalf("write profiles: %v", err)
	}
	if err := os.WriteFile(config.ProfileConfigPath(home, "personal"), []byte(""), 0o600); err != nil {
		t.Fatalf("write personal profile: %v", err)
	}
	root := &cli.RootOptions{
		Remote:          "ws://old.example/rpc",
		RemoteAuthEnv:   "OLD_TOKEN",
		EnableFeatures:  []string{"multi_agent"},
		DisableFeatures: []string{"web_search_request"},
		ConfigOverrides: []string{"features.multi_agent=true"},
		Shared:          cli.SharedOptions{Profile: "work", CWD: oldCWD},
	}
	opts := &cli.SessionOptions{
		Remote:          "unix:///tmp/socket.sock",
		RemoteAuthEnv:   "NEW_TOKEN",
		ConfigOverrides: []string{"features.prefer_search_mcp=true"},
		Shared:          cli.SharedOptions{Profile: "personal", CWD: newCWD},
	}
	merged := sessionSearchMCPPreferenceRoot(root, opts)
	if merged.Remote != opts.Remote || merged.RemoteAuthEnv != opts.RemoteAuthEnv {
		t.Fatalf("merged remote = %q/%q, want %q/%q", merged.Remote, merged.RemoteAuthEnv, opts.Remote, opts.RemoteAuthEnv)
	}
	if merged.Shared.Profile != "personal" || merged.Shared.CWD != newCWD {
		t.Fatalf("merged shared = %+v, want subcommand profile/cwd", merged.Shared)
	}
	if len(merged.ConfigOverrides) != 2 || len(merged.EnableFeatures) != 1 || len(merged.DisableFeatures) != 1 {
		t.Fatalf("merged overrides = %#v enable=%#v disable=%#v", merged.ConfigOverrides, merged.EnableFeatures, merged.DisableFeatures)
	}
	if merged.PreferSearchMCP == nil || !*merged.PreferSearchMCP {
		t.Fatalf("merged preference = %#v, want pinned true from subcommand", merged.PreferSearchMCP)
	}
}

func TestOpenRemoteExecClientDoesNotEnableSearchMCPPreferenceLikeRust(t *testing.T) {
	client := &remoteAppServerTUIClient{}
	if client.preferSearchMcpCandidate {
		t.Fatal("exec --remote client must not arm the TUI Search MCP preference")
	}
}

func TestDaemonCompatibilityIgnoresSearchMCPPreferenceLikeRust(t *testing.T) {
	root := &cli.RootOptions{
		EnableFeatures:  []string{"prefer_search_mcp"},
		ConfigOverrides: []string{"features.prefer_search_mcp=true"},
	}
	if got := daemonCompatibilityRequestedFeatures(root); len(got) != 0 {
		t.Fatalf("daemon compatibility requested features = %#v, want prefer_search_mcp excluded", got)
	}
	if reason := daemonStartupExclusion(root, false); reason != "" {
		t.Fatalf("daemon startup exclusion = %q, want preference to remain replayable", reason)
	}
	if !daemonAllowedFeatureKeys["prefer_search_mcp"] {
		t.Fatal("prefer_search_mcp should be an allowed daemon launch feature")
	}
}

func TestForwardedSearchOverridesOmitPreferSearchMCPLikeRust(t *testing.T) {
	home := privateTempHome(t)
	t.Setenv("CODEX_HOME", home)
	for _, value := range []string{"true", "false"} {
		root := &cli.RootOptions{ConfigOverrides: []string{
			"features.prefer_search_mcp=" + value,
			"features.multi_agent=true",
		}}
		values, err := remoteConfigValues(root, cli.SharedOptions{})
		if err != nil {
			t.Fatalf("remoteConfigValues(%s): %v", value, err)
		}
		forwarded, _ := values["features"].(map[string]any)
		if _, present := forwarded["prefer_search_mcp"]; present {
			t.Fatalf("prefer_search_mcp=%s was forwarded in features: %#v", value, forwarded)
		}
		if forwarded["multi_agent"] != true {
			t.Fatalf("multi_agent missing from forwarded features: %#v", forwarded)
		}
	}
}

func TestRemoteSettingsNoEditsRestoresPinnedSearchMCPPreferenceLikeRust(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		conn, err := websocket.Accept(w, request, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		for {
			req, err := remoteTUITestReadRequest(ctx, conn)
			if err != nil {
				return
			}
			switch req.Method {
			case string(appserver.MethodInitialize):
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
			case string(appserver.MethodConfigRead):
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{
					"config": map[string]any{"features": map[string]any{"prefer_search_mcp": false}},
				}})
			case string(appserver.MethodConfigRequirementsRead):
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
			default:
				remoteTUITestWrite(ctx, conn, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "unexpected method"}})
			}
		}
	}))
	defer server.Close()
	endpoint := appserverdaemon.NewWebSocketEndpoint("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	root := &cli.RootOptions{PreferSearchMCP: searchMCPBool(true)}
	result, err := interactiveRemoteSettingsWriteHandler(ctx, endpoint, root)(nil)
	if err != nil {
		t.Fatalf("settings handler without edits: %v", err)
	}
	if !result.FeatureSettings["prefer_search_mcp"] {
		t.Fatalf("settings without edits feature map = %#v, want pinned true", result.FeatureSettings)
	}
}
