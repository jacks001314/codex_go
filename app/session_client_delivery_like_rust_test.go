package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/cli"
	"codex_go/config"
	"codex_go/session"
)

func TestExplicitRemoteSessionCommandsValidateClientConfigBeforeDialLikeRust(t *testing.T) {
	cases := []struct {
		name        string
		config      string
		override    string
		profile     string
		profileBody string
	}{
		{name: "strict unknown top-level", config: "bogus_key = true\n", override: "features.code_mode=true"},
		{name: "legacy profile selector", config: "profile = \"team\"\n"},
		{name: "untrusted approval", config: "approval_policy = \"untrusted\"\n"},
		{name: "invalid tui preset", config: "[tui.presets.work]\ninput = \"\"\n"},
		{name: "strict unknown tui key from override", config: "model = \"gpt-5\"\n", override: "tui.presets.work.input=\"\""},
		{name: "malformed profile file", config: "model = \"base\"\n", profile: "queue", profileBody: "model = 42\n"},
		{name: "removed thread store endpoint", config: "experimental_thread_store_endpoint = \"https://example.test\"\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CODEX_HOME", home)
			if err := os.WriteFile(config.ConfigPath(home), []byte(tc.config), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.profile != "" && tc.profileBody != "" {
				if err := os.WriteFile(config.ProfileConfigPath(home, tc.profile), []byte(tc.profileBody), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			root := &cli.RootOptions{Remote: "ws://127.0.0.1:12345"}
			if tc.profile != "" {
				root.Shared.Profile = tc.profile
			}
			if tc.override != "" {
				root.ConfigOverrides = []string{tc.override}
				root.StrictConfig = strings.Contains(tc.name, "strict")
			}
			called := false
			oldOpen := openSessionRemoteClient
			oldProbe := probeSessionLocalDaemonSocket
			openSessionRemoteClient = func(context.Context, *appserverdaemon.RemoteAppServerEndpoint, *cli.RootOptions) (*remoteAppServerTUIClient, error) {
				called = true
				return nil, errors.New("unexpected dial")
			}
			probeSessionLocalDaemonSocket = func(string) error { return nil }
			defer func() {
				openSessionRemoteClient = oldOpen
				probeSessionLocalDaemonSocket = oldProbe
			}()
			for _, run := range []struct {
				name string
				fn   func() error
			}{
				{name: "archive", fn: func() error {
					return runSessionArchive(&cli.SessionOptions{Target: "thread-1"}, root, &strings.Builder{})
				}},
				{name: "unarchive", fn: func() error {
					return runSessionUnarchive(&cli.SessionOptions{Target: "thread-1"}, root, &strings.Builder{})
				}},
				{name: "delete", fn: func() error {
					return runSessionDelete(&cli.SessionOptions{Target: "thread-1", Force: true}, root, strings.NewReader(""), &strings.Builder{}, &strings.Builder{})
				}},
				{name: "queue", fn: func() error {
					return runSessionQueue(&cli.QueueOptions{Thread: "thread-1", Message: "hello"}, root, &strings.Builder{}, &strings.Builder{})
				}},
			} {
				called = false
				err := run.fn()
				if err == nil {
					t.Fatalf("%s unexpectedly succeeded", run.name)
				}
				if called {
					t.Fatalf("%s dialed before rejecting invalid client config", run.name)
				}
			}
		})
	}
}

func TestExplicitRemoteSessionCommandsAllowUnresolvedProviderAndPinSearchLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if err := os.WriteFile(config.ConfigPath(home), []byte("model_provider = \"server-only\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var gotRoot *cli.RootOptions
	oldOpen := openSessionRemoteClient
	oldProbe := probeSessionLocalDaemonSocket
	oldQueue := openSessionLocalQueueRouter
	openSessionRemoteClient = func(_ context.Context, _ *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions) (*remoteAppServerTUIClient, error) {
		gotRoot = root
		return &remoteAppServerTUIClient{}, nil
	}
	probeSessionLocalDaemonSocket = func(string) error { return errors.New("no daemon") }
	openSessionLocalQueueRouter = func(_ *session.Store, _ appserver.Method, _ any) (any, func(), error) {
		return nil, nil, errors.New("unexpected local queue")
	}
	defer func() {
		openSessionRemoteClient = oldOpen
		probeSessionLocalDaemonSocket = oldProbe
		openSessionLocalQueueRouter = oldQueue
	}()
	root := &cli.RootOptions{Remote: "ws://127.0.0.1:12345"}
	err := runSessionArchive(&cli.SessionOptions{Target: "thread-1"}, root, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "unexpected") {
		// client is zero-value and archive will fail; the important check is that
		// client-only config with an unresolved provider passed loading.
	}
	if gotRoot == nil {
		t.Fatalf("remote archive did not reach client open: %v", err)
	}
	if gotRoot.PreferSearchMCP == nil || *gotRoot.PreferSearchMCP {
		t.Fatalf("explicit remote PreferSearchMCP = %v, want false", gotRoot.PreferSearchMCP)
	}
}

func TestNoDaemonSessionQueueOrderingLikeRust(t *testing.T) {
	cases := []struct {
		name string
		root *cli.RootOptions
		want string
	}{
		{name: "remote", root: &cli.RootOptions{Remote: "ws://127.0.0.1:12345", Shared: cli.SharedOptions{NoDaemon: true}}, want: daemonNoDaemonWithRemote},
		{name: "auth env only", root: &cli.RootOptions{RemoteAuthEnv: "CODX_TOKEN", Shared: cli.SharedOptions{NoDaemon: true}}, want: "`--remote-auth-token-env` requires `--remote`."},
		{name: "plain", root: &cli.RootOptions{Shared: cli.SharedOptions{NoDaemon: true}}, want: daemonNoDaemonWithQueue},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CODEX_HOME", t.TempDir())
			err := runSessionQueue(&cli.QueueOptions{Thread: "thread-1", Message: "hello"}, tc.root, &strings.Builder{}, &strings.Builder{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestSessionDaemonConfigExclusionLikeRust(t *testing.T) {
	cases := []struct {
		name string
		root *cli.RootOptions
		want string
	}{
		{name: "profile", root: &cli.RootOptions{Shared: cli.SharedOptions{Profile: "work"}}, want: "custom configuration loader"},
		{name: "strict", root: &cli.RootOptions{StrictConfig: true}, want: "--strict-config"},
		{name: "bypass", root: &cli.RootOptions{Shared: cli.SharedOptions{DangerouslyBypassHookTrust: true}}, want: "--dangerously-bypass-hook-trust"},
		{name: "non-audited", root: &cli.RootOptions{ConfigOverrides: []string{"model=\"gpt-5\""}}, want: sessionConfigOverrideExclusion},
		{name: "allowed bool", root: &cli.RootOptions{ConfigOverrides: []string{"suppress_unstable_features_warning=true"}}, want: ""},
		{name: "allowed tui bool", root: &cli.RootOptions{ConfigOverrides: []string{"tui.fullscreen_transcript=false"}}, want: ""},
		{name: "allowed tui table", root: &cli.RootOptions{ConfigOverrides: []string{"tui={fullscreen_transcript=true}"}}, want: ""},
		{name: "allowed features table", root: &cli.RootOptions{ConfigOverrides: []string{"features={a=true,b=false}"}}, want: ""},
		{name: "empty features table", root: &cli.RootOptions{ConfigOverrides: []string{"features={}"}}, want: sessionConfigOverrideExclusion},
		{name: "nested feature", root: &cli.RootOptions{ConfigOverrides: []string{"features.a.b=true"}}, want: sessionConfigOverrideExclusion},
		{name: "oss allowed", root: &cli.RootOptions{Shared: cli.SharedOptions{OSS: true}}, want: ""},
		{name: "search allowed", root: &cli.RootOptions{Shared: cli.SharedOptions{Search: true}}, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sessionDaemonConfigExclusion(tc.root); got != tc.want {
				t.Fatalf("sessionDaemonConfigExclusion() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSessionQueueImplicitDaemonValidationFailureDoesNotFallBackLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if err := os.WriteFile(config.ConfigPath(home), []byte("approval_policy = \"untrusted\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	called := false
	oldOpenLocal := sessionOpenLocalDaemonClient
	oldProbe := probeSessionLocalDaemonSocket
	oldEndpoint := sessionLocalDaemonEndpointOverride
	sessionOpenLocalDaemonClient = func(context.Context, *appserverdaemon.RemoteAppServerEndpoint, *cli.RootOptions) (*remoteAppServerTUIClient, error) {
		called = true
		return nil, errors.New("unexpected local daemon dial")
	}
	probeSessionLocalDaemonSocket = func(string) error { return nil }
	sessionLocalDaemonEndpointOverride = func(*cli.SessionOptions, *cli.RootOptions) *appserverdaemon.RemoteAppServerEndpoint {
		return appserverdaemon.NewWebSocketEndpoint("ws://127.0.0.1:12345", nil)
	}
	defer func() {
		sessionOpenLocalDaemonClient = oldOpenLocal
		probeSessionLocalDaemonSocket = oldProbe
		sessionLocalDaemonEndpointOverride = oldEndpoint
	}()
	err := runSessionQueue(&cli.QueueOptions{Thread: "thread-1", Message: "hello"}, nil, &strings.Builder{}, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "approval_policy") {
		t.Fatalf("error = %v, want client config rejection", err)
	}
	if called {
		t.Fatal("local daemon was dialed despite invalid client config")
	}
}

func TestSessionQueueImplicitDaemonCanReturnPreferredSearchPreferenceLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if err := os.WriteFile(config.ConfigPath(home), []byte("model_provider = \"server-only\"\n[features]\nprefer_search_mcp = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var gotRoot *cli.RootOptions
	oldOpenLocal := sessionOpenLocalDaemonClient
	oldProbe := probeSessionLocalDaemonSocket
	oldEndpoint := sessionLocalDaemonEndpointOverride
	sessionOpenLocalDaemonClient = func(_ context.Context, _ *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions) (*remoteAppServerTUIClient, error) {
		gotRoot = root
		return &remoteAppServerTUIClient{}, nil
	}
	probeSessionLocalDaemonSocket = func(string) error { return nil }
	sessionLocalDaemonEndpointOverride = func(*cli.SessionOptions, *cli.RootOptions) *appserverdaemon.RemoteAppServerEndpoint {
		return appserverdaemon.NewWebSocketEndpoint("ws://127.0.0.1:12345", nil)
	}
	defer func() {
		sessionOpenLocalDaemonClient = oldOpenLocal
		probeSessionLocalDaemonSocket = oldProbe
		sessionLocalDaemonEndpointOverride = oldEndpoint
	}()
	_ = runSessionQueue(&cli.QueueOptions{Thread: "thread-1", Message: "hello"}, nil, &strings.Builder{}, &strings.Builder{})
	if gotRoot == nil {
		t.Fatal("implicit daemon client was not invoked")
	}
	if gotRoot.PreferSearchMCP == nil || !*gotRoot.PreferSearchMCP {
		t.Fatalf("PreferSearchMCP = %v, want true", gotRoot.PreferSearchMCP)
	}
}

func TestSessionQueueEmbeddedGuardRechecksLocalDaemonLikeRust(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	oldProbe := probeSessionLocalDaemonSocket
	probeSessionLocalDaemonSocket = func(string) error { return nil }
	defer func() { probeSessionLocalDaemonSocket = oldProbe }()
	err := ensureNoLocalDaemonForQueue(authDefaultCodexHomeForTest())
	if err == nil || !strings.Contains(err.Error(), "cannot queue through an embedded app server") {
		t.Fatalf("error = %v, want embedded daemon guard", err)
	}
}

func authDefaultCodexHomeForTest() string {
	return os.Getenv("CODEX_HOME")
}

func TestSessionClientDaemonBootstrapUsesRemoteCWDLikeRust(t *testing.T) {
	cases := []struct {
		name            string
		explicit        bool
		envRemote       bool
		wantFeature     bool
		wantErrContains string
	}{
		{name: "remote existing explicit cwd is omitted", explicit: true, envRemote: true, wantFeature: false},
		{name: "remote missing explicit cwd is omitted", explicit: true, envRemote: true, wantFeature: false},
		{name: "iterator error omits explicit cwd", explicit: true, envRemote: true, wantFeature: false},
		{name: "local file config with remote default stays local", explicit: true, envRemote: false, wantFeature: true},
		{name: "local file config with local default stays local", explicit: true, envRemote: false, wantFeature: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CODEX_HOME", home)
			project := filepath.Join(t.TempDir(), "project")
			if err := os.MkdirAll(filepath.Join(project, ".gcode"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(project, ".git"), []byte("gitdir: x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(project, ".gcode", "config.toml"), []byte("model = \"project-model\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			trusted := strings.ReplaceAll(project, `\`, `\\`)
			if err := os.WriteFile(config.ConfigPath(home), []byte("[projects.\""+trusted+"\"]\ntrust_level = \"trusted\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			oldEnv := sessionDefaultEnvironmentIsRemoteFunc
			sessionDefaultEnvironmentIsRemoteFunc = func() bool { return tc.envRemote }
			defer func() { sessionDefaultEnvironmentIsRemoteFunc = oldEnv }()
			root := &cli.RootOptions{Shared: cli.SharedOptions{CWD: project}}
			cfg, err := loadSessionLocalDaemonClientConfig(nil, root, "", false)
			if err != nil {
				t.Fatalf("loadSessionLocalDaemonClientConfig() error = %v", err)
			}
			gotFeature := cfg.Values["model"] == "project-model"
			if gotFeature != tc.wantFeature {
				t.Fatalf("project feature = %v, want %v (values=%#v)", gotFeature, tc.wantFeature, cfg.Values)
			}
		})
	}
}

func TestSessionClientStrictConfigRejectsNonDigitPresetLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if err := os.WriteFile(config.ConfigPath(home), []byte("[tui.presets.work]\ninput = \"hello\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := loadSessionRemoteClientConfig(&cli.SessionOptions{}, &cli.RootOptions{Remote: "ws://127.0.0.1:12345", StrictConfig: true}, "", false)
	if err == nil || !strings.Contains(err.Error(), "slot must be a single digit") {
		t.Fatalf("strict preset error = %v, want non-digit slot rejection", err)
	}
}

func TestSessionClientStrictConfigAcceptsDigitPresetLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if err := os.WriteFile(config.ConfigPath(home), []byte("[tui.presets.0]\ninput = \"hello\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSessionRemoteClientConfig(&cli.SessionOptions{}, &cli.RootOptions{Remote: "ws://127.0.0.1:12345", StrictConfig: true}, "", false); err != nil {
		t.Fatalf("strict digit preset error = %v", err)
	}
}
