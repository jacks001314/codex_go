package config

import (
	"path/filepath"
	"strings"
	"testing"

	"codex_go/sandbox"
)

// TestLegacySandboxPolicyProfileIDLikeRust mirrors Rust #65735's
// ConfigManager::legacy_profile_id: the managed allow-list decides which
// built-in profile a legacy `sandboxPolicy` override may select, and an
// override that asks for more than its built-in profile expresses is refused.
func TestLegacySandboxPolicyProfileIDLikeRust(t *testing.T) {
	allowList := func(profiles map[string]bool) *Config {
		return &Config{Requirements: &ConfigRequirements{AllowedPermissionProfiles: profiles}}
	}

	if id, constrained, err := (&Config{}).LegacySandboxPolicyProfileID(&sandbox.SandboxPolicy{Kind: sandbox.SandboxWorkspaceWrite}); id != "" || constrained || err != nil {
		t.Fatalf("no requirements = %q, %v, %v", id, constrained, err)
	}

	id, constrained, err := allowList(map[string]bool{"workspace": true}).
		LegacySandboxPolicyProfileID(&sandbox.SandboxPolicy{Kind: sandbox.SandboxWorkspaceWrite})
	if err != nil || !constrained || id != sandbox.BuiltInPermissionProfileWorkspace {
		t.Fatalf("allowed workspace = %q, %v, %v", id, constrained, err)
	}

	if _, constrained, err := allowList(map[string]bool{"read-only": true}).
		LegacySandboxPolicyProfileID(&sandbox.SandboxPolicy{Kind: sandbox.SandboxWorkspaceWrite}); !constrained ||
		err == nil || !strings.Contains(err.Error(), "managed requirements do not allow `workspace`") {
		t.Fatalf("revoked workspace = %v, %v", constrained, err)
	}

	if _, _, err := allowList(map[string]bool{"read-only": true}).
		LegacySandboxPolicyProfileID(&sandbox.SandboxPolicy{Kind: sandbox.SandboxReadOnly, NetworkAccess: true}); err == nil ||
		err.Error() != LegacySandboxPolicyExceedsBuiltIn {
		t.Fatalf("network expansion error = %v", err)
	}

	if _, _, err := allowList(map[string]bool{"workspace": true}).
		LegacySandboxPolicyProfileID(&sandbox.SandboxPolicy{Kind: sandbox.SandboxModeExternalSandbox}); err == nil ||
		err.Error() != LegacySandboxPolicyExceedsBuiltIn {
		t.Fatalf("external sandbox error = %v", err)
	}

	denyRead := &Config{Requirements: &ConfigRequirements{
		AllowedPermissionProfiles: map[string]bool{"danger-full-access": true},
		Permissions: map[string]any{"filesystem": map[string]any{
			"deny_read": []any{"/etc"},
		}},
	}}
	if _, _, err := denyRead.LegacySandboxPolicyProfileID(&sandbox.SandboxPolicy{Kind: sandbox.SandboxDangerFullAccess}); err == nil ||
		!strings.Contains(err.Error(), "managed requirements do not allow `danger-full-access`") {
		t.Fatalf("deny_read error = %v", err)
	}
}

// TestLegacyWorkspaceWritePolicyKeepsTempAccessOnFlagsLikeRust covers Rust
// #65735's projection rule: implicit temporary-directory access stays on the
// policy flags, so a selected workspace that happens to live under the temp
// directory is not rewritten into (or mistaken for) a temp grant.
func TestLegacyWorkspaceWritePolicyKeepsTempAccessOnFlagsLikeRust(t *testing.T) {
	profile := sandbox.WorkspaceWritePermissionProfile()
	policy := profile.LegacySandboxPolicy()
	if policy == nil || policy.Kind != sandbox.SandboxWorkspaceWrite {
		t.Fatalf("legacy policy = %#v", policy)
	}
	if policy.ExcludeSlashTmp || policy.ExcludeTmpdirEnvVar {
		t.Fatalf("temp access is not expressed by the flags: %#v", policy)
	}
	for _, root := range policy.WritableRoots {
		if base := strings.ToLower(filepath.Base(strings.TrimSpace(root))); base == "tmp" {
			t.Fatalf("temp directory leaked into writable roots: %#v", policy.WritableRoots)
		}
	}
}
