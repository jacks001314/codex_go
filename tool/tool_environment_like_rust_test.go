package tool

import (
	"testing"

	"codex_go/execserver"
)

// resolvedEnvironmentIDs is the ready-subset provider a test turn offers: only
// the ids it lists have a usable executor.
type resolvedEnvironmentIDs []string

func (r resolvedEnvironmentIDs) FileSystemFor(environmentID string) (EnvironmentFileSystem, bool) {
	for _, id := range r {
		if id == environmentID && environmentID != "" {
			return nil, true
		}
	}
	return nil, false
}

// Rust #65434 (`TurnEnvironmentSnapshot::resolve_env`, and the From impl for
// `ResolveEnvError` in tools/handlers/mod.rs) resolves an environment-backed
// call by identity first: the sole selected environment is the default, a turn
// with several selections has no default, an id the turn did not select is
// unknown, and a selected environment without a usable executor is unavailable.
func TestResolveToolEnvironmentLikeRust(t *testing.T) {
	local := execserver.LocalEnvironmentID

	cases := []struct {
		name          string
		check         *UnifiedExecEnvironmentCheck
		ready         resolvedEnvironmentIDs
		environmentID string
		wantID        string
		wantErr       string
	}{
		{
			name:          "no_readiness_keeps_the_selector",
			check:         nil,
			environmentID: "remote",
			wantID:        "remote",
		},
		{
			name:   "sole_selection_is_the_default",
			check:  &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{"remote"}, ReadyEnvironmentCount: 1},
			ready:  resolvedEnvironmentIDs{"remote"},
			wantID: "remote",
		},
		{
			name:   "implicit_local_is_the_default",
			check:  &UnifiedExecEnvironmentCheck{ReadyEnvironmentCount: 1},
			wantID: "",
		},
		{
			name:   "explicit_local_selection_is_the_default",
			check:  &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{local}, ReadyEnvironmentCount: 1},
			wantID: local,
		},
		{
			name:    "several_selections_have_no_default",
			check:   &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{local, "remote"}, ReadyEnvironmentCount: 2},
			ready:   resolvedEnvironmentIDs{"remote"},
			wantErr: "environment_id is required when multiple environments are selected.",
		},
		{
			name:          "targeted_ready_selection_resolves",
			check:         &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{local, "remote"}, ReadyEnvironmentCount: 2},
			ready:         resolvedEnvironmentIDs{"remote"},
			environmentID: "remote",
			wantID:        "remote",
		},
		{
			name:          "targeted_local_selection_resolves",
			check:         &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{local, "remote"}, ReadyEnvironmentCount: 2},
			ready:         resolvedEnvironmentIDs{"remote"},
			environmentID: local,
			wantID:        local,
		},
		{
			name:    "unready_default_is_unavailable",
			check:   &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{"remote"}},
			wantErr: "Selected environment `remote` is unavailable.",
		},
		{
			name:          "unready_target_is_unavailable",
			check:         &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{local, "remote"}, ReadyEnvironmentCount: 1},
			ready:         resolvedEnvironmentIDs{},
			environmentID: "remote",
			wantErr:       "Selected environment `remote` is unavailable.",
		},
		{
			name:          "unselected_remote_is_unknown",
			check:         &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{local, "remote"}, ReadyEnvironmentCount: 2},
			ready:         resolvedEnvironmentIDs{"remote", "other"},
			environmentID: "other",
			wantErr:       "unknown turn environment id `other`",
		},
		{
			name:          "unready_local_target_is_unavailable",
			check:         &UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{local, "remote"}},
			environmentID: local,
			wantErr:       "Selected environment `local` is unavailable.",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var provider EnvironmentFileSystemProvider
			if testCase.ready != nil {
				provider = testCase.ready
			}
			gotID, err := resolveToolEnvironmentID(testCase.check, provider, testCase.environmentID)
			if testCase.wantErr == "" {
				if err != nil {
					t.Fatalf("resolveToolEnvironmentID() error = %v, want nil", err)
				}
			} else if err == nil || err.Error() != testCase.wantErr {
				t.Fatalf("resolveToolEnvironmentID() error = %v, want %q", err, testCase.wantErr)
			}
			if gotID != testCase.wantID {
				t.Fatalf("resolveToolEnvironmentID() id = %q, want %q", gotID, testCase.wantID)
			}
		})
	}
}

// TestApplyPatchEnvironmentErrorLikeRust pins Rust #65434's apply_patch-specific
// wording: the multi-environment rejection tells the model which header line to
// add, while every other resolution failure keeps the shared message.
func TestApplyPatchEnvironmentErrorLikeRust(t *testing.T) {
	if got := applyPatchEnvironmentError(ErrToolEnvironmentTargetRequired); got != ToolEnvironmentTargetRequiredPatchError {
		t.Fatalf("target-required message = %q, want %q", got, ToolEnvironmentTargetRequiredPatchError)
	}
	unavailable := ToolEnvironmentUnavailableError("remote")
	if got := applyPatchEnvironmentError(unavailable); got != "Selected environment `remote` is unavailable." {
		t.Fatalf("unavailable message = %q", got)
	}
}
