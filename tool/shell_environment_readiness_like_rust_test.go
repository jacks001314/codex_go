package tool

import (
	"context"
	"testing"
)

// TestResolveUnifiedExecEnvironmentMessagesLikeRust covers Rust #65434's
// `TurnEnvironmentSnapshot::resolve_env` for the shell family: the sole selected
// environment is the default, a multi-environment turn has no default, an id the
// turn did not select is unknown, and a selected environment without a usable
// executor is reported as unavailable.
func TestResolveUnifiedExecEnvironmentMessagesLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name    string
		check   *UnifiedExecEnvironmentCheck
		request string
		want    string
	}{
		{
			name:    "sole selection, unready default",
			check:   &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{"remote"}},
			request: "",
			want:    "Selected environment `remote` is unavailable.",
		},
		{
			name:    "sole selection, targeted but starting",
			check:   &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{"remote"}},
			request: "remote",
			want:    "Selected environment `remote` is unavailable.",
		},
		{
			name:    "unselected id",
			check:   &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{"remote"}},
			request: "other",
			want:    "unknown turn environment id `other`",
		},
		{
			name:    "several selections have no default",
			check:   &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{"local", "remote"}, ReadyEnvironmentCount: 2},
			request: "",
			want:    "environment_id is required when multiple environments are selected.",
		},
		{
			name:    "several selections, targeted but starting",
			check:   &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{"local", "remote"}, ReadyEnvironmentCount: 1},
			request: "remote",
			want:    "Selected environment `remote` is unavailable.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := NewShellExecutor(&ShellExecutorOptions{EnvironmentCheck: tc.check})
			environment, err := executor.resolveUnifiedExecEnvironment(tc.request)
			if environment != nil {
				t.Fatalf("resolve(%q) environment = %#v, want nil", tc.request, environment)
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("resolve(%q) error = %v, want %q", tc.request, err, tc.want)
			}
		})
	}
}

// TestResolveUnifiedExecEnvironmentFallsBackToImplicitLocalLikeRust keeps the
// implicit local executor usable: the turn resolves one usable environment and
// no executor record, which is Go's spelling of Rust's selected local
// environment.
func TestResolveUnifiedExecEnvironmentFallsBackToImplicitLocalLikeRust(t *testing.T) {
	check := &UnifiedExecEnvironmentCheck{ReadyEnvironmentCount: 1}
	executor := NewShellExecutor(&ShellExecutorOptions{EnvironmentCheck: check})
	for _, request := range []string{"", "local"} {
		environment, err := executor.resolveUnifiedExecEnvironment(request)
		if err != nil || environment != nil {
			t.Fatalf("resolve(%q) = %#v, %v; want the implicit local environment", request, environment, err)
		}
	}
	if _, err := executor.resolveUnifiedExecEnvironment("remote"); err == nil || err.Error() != "unknown turn environment id `remote`" {
		t.Fatalf("resolve(remote) error = %v, want unknown turn environment id", err)
	}
}

// TestWriteStdinTerminalEnvironmentLikeRust covers Rust #65434's
// `terminal_session_for_input`: a turn with at most one selection resolves its
// default before the session is written, and the running session's environment
// has to be one of the turn's selections.
func TestWriteStdinTerminalEnvironmentLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name        string
		check       *UnifiedExecEnvironmentCheck
		environment string
		want        string
	}{
		{
			name:        "single unready selection fails the default",
			check:       &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{"remote"}},
			environment: "remote",
			want:        "Selected environment `remote` is unavailable.",
		},
		{
			name:        "selected ready terminal resolves",
			check:       &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{"local", "remote"}, ReadyEnvironmentCount: 2},
			environment: "remote",
		},
		{
			name:        "unselected terminal is unknown",
			check:       &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{"local", "remote"}, ReadyEnvironmentCount: 2},
			environment: "other",
			want:        "unknown turn environment id `other`",
		},
		{
			name:  "implicit local terminal resolves",
			check: &UnifiedExecEnvironmentCheck{ReadyEnvironmentCount: 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.check.validateTerminalEnvironment(tc.environment)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("validateTerminalEnvironment(%q) error = %v, want nil", tc.environment, err)
				}
				return
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("validateTerminalEnvironment(%q) error = %v, want %q", tc.environment, err, tc.want)
			}
		})
	}
}

// TestShellExecutorWithoutReadinessFactsKeepsLegacyResolutionLikeRust pins the
// pre-#50962 behavior hosts without a readiness source keep: no configured
// environment runs on the implicit local executor.
func TestShellExecutorWithoutReadinessFactsKeepsLegacyResolutionLikeRust(t *testing.T) {
	executor := NewShellExecutor(&ShellExecutorOptions{})
	environment, err := executor.resolveUnifiedExecEnvironment("")
	if err != nil || environment != nil {
		t.Fatalf("resolve(\"\") = %#v, %v with no readiness facts", environment, err)
	}
	if _, err := executor.resolveUnifiedExecEnvironment("remote"); err == nil {
		t.Fatalf("resolve(remote) should be unknown without readiness facts")
	}
}

// TestShellExecutorRefusesLocalFallbackWithoutUsableEnvironmentLikeRust covers
// the execution half of Rust #65434: when the host reports that the turn's
// environment is not usable yet, a command fails with that environment instead
// of silently running on this process. A usable environment still runs the
// command.
func TestShellExecutorRefusesLocalFallbackWithoutUsableEnvironmentLikeRust(t *testing.T) {
	runner := &fakeShellRunner{result: &ShellResult{ExitCode: 0}}
	executor := NewShellExecutor(&ShellExecutorOptions{
		Runner: runner,
		EnvironmentCheck: &UnifiedExecEnvironmentCheck{
			SelectedEnvironmentIDs: []string{"remote"},
		},
	})
	output, err := executor.Execute(context.Background(), &Invocation{
		Payload: Payload{Kind: PayloadFunction, Arguments: `{"cmd":"echo hi"}`},
	})
	if want := "Selected environment `remote` is unavailable."; output != nil || err == nil || err.Error() != want {
		t.Fatalf("Execute() = %#v, %v; want %q", output, err, want)
	}
	if runner.request != nil {
		t.Fatalf("command ran locally despite no usable environment: %#v", runner.request)
	}

	executor = NewShellExecutor(&ShellExecutorOptions{
		Runner:                  runner,
		UnifiedExecEnvironments: []UnifiedExecEnvironment{{ID: "remote", CWD: "/workspace", ExecServerURL: "ws://127.0.0.1:1"}},
		EnvironmentCheck: &UnifiedExecEnvironmentCheck{
			SelectedEnvironmentIDs: []string{"remote"},
			ReadyEnvironmentCount:  1,
		},
	})
	if _, err := executor.Execute(context.Background(), &Invocation{
		Payload: Payload{Kind: PayloadFunction, Arguments: `{"cmd":"echo hi"}`},
	}); err != nil {
		t.Fatalf("Execute() with a usable environment error = %v", err)
	}
}
