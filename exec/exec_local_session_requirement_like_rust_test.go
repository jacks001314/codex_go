package exec

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/cli"
	"codex_go/config"
)

// Mirrors Rust #65609 `allow_local_false_rejects_session_startup`: a device whose
// managed requirements set `allow_local = false` refuses to start a session, and
// `codex exec` reports that rejection before the turn runs.
func TestExecAllowLocalFalseRejectsSessionStartupLikeRust(t *testing.T) {
	clearExecAuthEnv(t)
	t.Setenv("CODEX_API_KEY", "sk-test")
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "requirements.toml"), []byte("allow_local = false\n"), 0o600); err != nil {
		t.Fatalf("write requirements.toml: %v", err)
	}
	runner := NewLocalRunner(home)
	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{Exec: cli.ExecOptions{
		Prompt:           "hello",
		SkipGitRepoCheck: true,
		IgnoreUserConfig: true,
		JSON:             true,
	}}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("Run() error = nil, want the local session rejection")
	}
	if !strings.Contains(err.Error(), execLocalSessionNotAllowedMessage) {
		t.Fatalf("Run() error = %q, want %q", err, execLocalSessionNotAllowedMessage)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want no events before the rejection", stdout.String())
	}
}

// The requirement is per device: an omitted `allow_local` keeps sessions
// available, and only an explicit false rejects them.
func TestExecLocalSessionAllowedMatrixLikeRust(t *testing.T) {
	cases := []struct {
		name         string
		requirements *config.ConfigRequirements
		wantError    bool
	}{
		{name: "no requirements", requirements: nil},
		{name: "unrelated requirements", requirements: &config.ConfigRequirements{}},
		{name: "explicit true", requirements: &config.ConfigRequirements{AllowLocal: boolPointer(true)}},
		{name: "explicit false", requirements: &config.ConfigRequirements{AllowLocal: boolPointer(false)}, wantError: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			err := validateExecLocalSessionAllowed(&config.Config{Values: map[string]any{}, Requirements: testCase.requirements})
			if !testCase.wantError {
				if err != nil {
					t.Fatalf("validateExecLocalSessionAllowed() error = %v, want nil", err)
				}
				return
			}
			if err == nil || err.Error() != execLocalSessionNotAllowedMessage {
				t.Fatalf("validateExecLocalSessionAllowed() error = %v, want %q", err, execLocalSessionNotAllowedMessage)
			}
		})
	}
}

