package exec

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/auth"
	"codex_go/cli"
	"codex_go/config"
)

// Mirrors Rust #65604 `exec_requires_a_login_for_inference_but_not_for_a_promptless_fork`:
// a signed-out run against the built-in provider fails before the session starts,
// while a promptless fork only performs the session lookup.
func TestExecRequiresLoginForInferenceButNotPromptlessForkLikeRust(t *testing.T) {
	clearExecAuthEnv(t)
	home := t.TempDir()
	runner := NewLocalRunner(home)
	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{Exec: cli.ExecOptions{
		Prompt:           "hello",
		SkipGitRepoCheck: true,
		IgnoreUserConfig: true,
		JSON:             true,
	}}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("Run() error = nil, want the signed-out rejection")
	}
	if !strings.Contains(err.Error(), "Run `codex login` or set CODEX_API_KEY") {
		t.Fatalf("Run() error = %q, want the login hint", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want no events before the rejection", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	_, err = runner.Run(Request{Exec: cli.ExecOptions{
		Subcommand:       "fork",
		Fork:             cli.ExecForkOptions{SessionID: "missing"},
		SkipGitRepoCheck: true,
		IgnoreUserConfig: true,
		JSON:             true,
	}}, strings.NewReader(""), &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "Session not found: missing") {
		t.Fatalf("promptless fork error = %v, want the session lookup", err)
	}
	if strings.Contains(err.Error(), "CODEX_API_KEY") {
		t.Fatalf("promptless fork error = %q, want no login rejection", err)
	}
}

// Mirrors Rust #65604's conditions: only the built-in provider on its default
// endpoint without any workload identity selection needs the login preflight.
func TestExecNeedsOpenAILoginMatrixLikeRust(t *testing.T) {
	clearExecAuthEnv(t)
	cases := []struct {
		name        string
		providerID  string
		values      map[string]any
		resolvedAPI string
		want        bool
	}{
		{name: "signed out", providerID: "openai", want: true},
		{name: "api key", providerID: "openai", resolvedAPI: "sk-test"},
		{name: "overridden endpoint", providerID: "openai", values: map[string]any{"openai_base_url": "https://example.test/v1"}},
		{name: "other provider", providerID: "ollama"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			cfg := mustExecConfig(t, testCase.values)
			var resolved *auth.ResolvedAuth
			if testCase.resolvedAPI != "" {
				resolved = &auth.ResolvedAuth{Auth: auth.FromAPIKey(testCase.resolvedAPI), Source: auth.OpenAIAPIKeyEnv}
			}
			if got := execNeedsOpenAILogin(cfg, testCase.providerID, resolved); got != testCase.want {
				t.Fatalf("execNeedsOpenAILogin() = %t, want %t", got, testCase.want)
			}
		})
	}
}

// Mirrors Rust #65604's worktree coverage: a rejected run does not leave the
// checkout it allocated behind.
func TestExecRejectedLoginRunRemovesWorktreeCheckoutLikeRust(t *testing.T) {
	clearExecAuthEnv(t)
	repo := newWorktreeTestRepo(t)
	home := t.TempDir()
	var stdout, stderr bytes.Buffer
	_, err := NewLocalRunner(home).Run(Request{Exec: cli.ExecOptions{
		Prompt: "hello",
		Shared: cli.SharedOptions{CWD: repo, Worktree: true},
	}}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("Run() error = nil, want the signed-out rejection")
	}
	if !strings.Contains(err.Error(), "Not logged in") {
		t.Fatalf("Run() error = %q, want the login rejection", err)
	}
	entries, listErr := os.ReadDir(filepath.Join(home, "worktrees"))
	if listErr == nil && len(entries) != 0 {
		t.Fatalf("rejected run retained worktrees: %v", entries)
	}
}

func clearExecAuthEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN"} {
		t.Setenv(key, "")
	}
}

func mustExecConfig(t *testing.T, values map[string]any) *config.Config {
	t.Helper()
	cfg := &config.Config{Values: map[string]any{}}
	for key, value := range values {
		cfg.Values[key] = value
	}
	return cfg
}
