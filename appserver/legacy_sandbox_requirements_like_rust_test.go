package appserver

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/config"
	"codex_go/execserver"
	"codex_go/sandbox"
)

// legacySandboxRequirements builds a managed allow-list config, mirroring the
// shape Rust #65735 reads from `ConfigRequirementsToml`.
func legacySandboxRequirements(profiles map[string]bool, modes ...sandbox.SandboxMode) *config.Config {
	return &config.Config{Requirements: &config.ConfigRequirements{
		AllowedPermissionProfiles: profiles,
		AllowedSandboxModes:       modes,
	}}
}

// TestLegacySandboxPolicyRequiresAnAllowedBuiltInProfileLikeRust covers the
// revoked half of Rust #65735: without an allow-list entry the legacy override
// is rejected, and an override asking for more than the built-in profile
// expresses never resolves.
func TestLegacySandboxPolicyRequiresAnAllowedBuiltInProfileLikeRust(t *testing.T) {
	workspaceWrite := &sandbox.SandboxPolicy{Kind: sandbox.SandboxWorkspaceWrite}
	readOnlyNetwork := &sandbox.SandboxPolicy{Kind: sandbox.SandboxReadOnly, NetworkAccess: true}

	// No allow-list: every legacy policy stays unconstrained.
	if policy, err := enforceLegacySandboxPolicy(&config.Config{}, workspaceWrite, nil, "/tmp"); err != nil || policy != workspaceWrite {
		t.Fatalf("unenforced policy = %#v, %v", policy, err)
	}

	if _, err := enforceLegacySandboxPolicy(legacySandboxRequirements(map[string]bool{"read-only": true}), workspaceWrite, nil, "/tmp"); err == nil ||
		!strings.Contains(err.Error(), "managed requirements do not allow `workspace`") {
		t.Fatalf("revoked profile error = %v", err)
	}

	if _, err := enforceLegacySandboxPolicy(legacySandboxRequirements(map[string]bool{"workspace": true}), readOnlyNetwork, nil, "/tmp"); err == nil ||
		!strings.Contains(err.Error(), config.LegacySandboxPolicyExceedsBuiltIn) {
		t.Fatalf("expanded policy error = %v", err)
	}

	if _, err := enforceLegacySandboxPolicy(
		legacySandboxRequirements(map[string]bool{"danger-full-access": true}, sandbox.SandboxReadOnly, sandbox.SandboxWorkspaceWrite),
		&sandbox.SandboxPolicy{Kind: sandbox.SandboxDangerFullAccess}, nil, "/tmp",
	); err == nil || !strings.Contains(err.Error(), "managed requirements do not allow `danger-full-access`") {
		t.Fatalf("sandbox-mode denial error = %v", err)
	}
}

// TestLegacySandboxPolicyAcceptsEchoedWorkspaceRootsLikeRust covers the accepted
// half of Rust #65735: roots echoed from the one selected environment pass and
// are dropped so they follow the environment instead of becoming grants.
func TestLegacySandboxPolicyAcceptsEchoedWorkspaceRootsLikeRust(t *testing.T) {
	workspace := t.TempDir()
	other := t.TempDir()
	cfg := legacySandboxRequirements(map[string]bool{"workspace": true})
	policy := &sandbox.SandboxPolicy{Kind: sandbox.SandboxWorkspaceWrite, WritableRoots: []string{workspace}}
	localSelection := []map[string]any{{
		"environmentId":  execserver.LocalEnvironmentID,
		"workspaceRoots": []any{workspace},
	}}

	enforced, err := enforceLegacySandboxPolicy(cfg, policy, localSelection, workspace)
	if err != nil {
		t.Fatalf("enforceLegacySandboxPolicy() error = %v", err)
	}
	if enforced == nil || len(enforced.WritableRoots) != 0 {
		t.Fatalf("echoed roots survived: %#v", enforced)
	}
	if len(policy.WritableRoots) != 1 {
		t.Fatal("the caller's policy was mutated")
	}

	// A root outside the selected environment is rejected.
	if _, err := enforceLegacySandboxPolicy(cfg,
		&sandbox.SandboxPolicy{Kind: sandbox.SandboxWorkspaceWrite, WritableRoots: []string{other}},
		localSelection, workspace,
	); err == nil || !strings.Contains(err.Error(), config.LegacySandboxPolicyWritableRootsExceeded) {
		t.Fatalf("outside-root error = %v", err)
	}

	// Echoed roots need exactly one selected environment.
	if _, err := enforceLegacySandboxPolicy(cfg,
		&sandbox.SandboxPolicy{Kind: sandbox.SandboxWorkspaceWrite, WritableRoots: []string{workspace}},
		append(localSelection, map[string]any{"environmentId": "remote"}), workspace,
	); err == nil || !strings.Contains(err.Error(), config.LegacySandboxPolicyWritableRootsRequireEnvironment) {
		t.Fatalf("multi-environment error = %v", err)
	}

	// A remote selection keeps the client's spelling: the same directory spelled
	// through another alias is not accepted there.
	remoteSelection := []map[string]any{{
		"environmentId":  "remote",
		"workspaceRoots": []any{filepath.Join(workspace, ".")},
	}}
	if _, err := enforceLegacySandboxPolicy(cfg,
		&sandbox.SandboxPolicy{Kind: sandbox.SandboxWorkspaceWrite, WritableRoots: []string{workspace + string(filepath.Separator)}},
		remoteSelection, workspace,
	); err != nil {
		t.Fatalf("remote spelling error = %v", err)
	}
}

// TestThreadSettingsLegacySandboxPolicyHonorsTheAllowListLikeRust keeps a
// thread settings update from selecting a mode the managed allow-list revoked.
func TestThreadSettingsLegacySandboxPolicyHonorsTheAllowListLikeRust(t *testing.T) {
	cfg := legacySandboxRequirements(map[string]bool{"read-only": true})
	if err := enforceThreadSettingsLegacySandboxPolicy(cfg, string(sandbox.SandboxReadOnly)); err != nil {
		t.Fatalf("allowed mode error = %v", err)
	}
	if err := enforceThreadSettingsLegacySandboxPolicy(cfg, string(sandbox.SandboxWorkspaceWrite)); err == nil ||
		!strings.Contains(err.Error(), "managed requirements do not allow `workspace`") {
		t.Fatalf("revoked mode error = %v", err)
	}
}

// TestCommandExecRejectsLegacyPolicyOutsideTheAllowListLikeRust covers Rust
// #65735's command/exec path.
func TestCommandExecRejectsLegacyPolicyOutsideTheAllowListLikeRust(t *testing.T) {
	service := NewCommandExecService()
	cwd := t.TempDir()
	policy := &sandbox.SandboxPolicy{Kind: sandbox.SandboxWorkspaceWrite}
	requirements := &config.ConfigRequirements{AllowedPermissionProfiles: map[string]bool{"read-only": true}}
	_, err := service.ExecuteWithOptions(context.Background(), &CommandExecParams{
		Command:       commandExecTestOutputCommand("ok", ""),
		SandboxPolicy: policy,
	}, cwd, nil, &CommandExecOptions{PermissionRequirements: requirements})
	if err == nil || !strings.Contains(err.Error(), "managed requirements do not allow `workspace`") {
		t.Fatalf("command/exec legacy policy error = %v", err)
	}
}

// TestCommandExecLegacyWritableRootsStayInTheWorkspaceLikeRust covers Rust
// #65735's command/exec half: a managed workspace-write override may only echo
// the selected environment's workspace roots, and the check runs before the
// policy is enforced.
func TestCommandExecLegacyWritableRootsStayInTheWorkspaceLikeRust(t *testing.T) {
	workspace := t.TempDir()
	other := t.TempDir()
	options := &CommandExecOptions{
		PermissionRequirements: &config.ConfigRequirements{AllowedPermissionProfiles: map[string]bool{"workspace": true}},
		WorkspaceRoots:         []string{workspace},
	}
	inside := &CommandExecParams{SandboxPolicy: &sandbox.SandboxPolicy{
		Kind:          sandbox.SandboxWorkspaceWrite,
		WritableRoots: []string{workspace},
	}}
	if _, err := resolveCommandExecSandbox(inside, workspace, nil, options); err != nil {
		t.Fatalf("in-workspace root error = %v", err)
	}

	outside := &CommandExecParams{SandboxPolicy: &sandbox.SandboxPolicy{
		Kind:          sandbox.SandboxWorkspaceWrite,
		WritableRoots: []string{other},
	}}
	if _, err := resolveCommandExecSandbox(outside, workspace, nil, options); err == nil ||
		!strings.Contains(err.Error(), config.LegacySandboxPolicyWritableRootsExceeded) {
		t.Fatalf("outside-workspace root error = %v", err)
	}

	// Without an allow-list the echoed roots stay unconstrained.
	if _, err := resolveCommandExecSandbox(outside, workspace, nil, &CommandExecOptions{WorkspaceRoots: []string{workspace}}); err != nil {
		t.Fatalf("unmanaged outside root error = %v", err)
	}
}
