package config

import (
	"fmt"
	"strings"

	"codex_go/sandbox"
)

// Managed requirement messages for legacy sandbox overrides (Rust #65735).
const (
	// LegacySandboxPolicyExceedsBuiltIn is returned when a legacy override asks
	// for more than a built-in permission profile expresses.
	LegacySandboxPolicyExceedsBuiltIn = "sandboxPolicy exceeds the built-in permissions. Select an allowed permission profile."
	// LegacySandboxPolicyWritableRootsExceeded is returned when an echoed or
	// expanded writable root falls outside the selected workspace.
	LegacySandboxPolicyWritableRootsExceeded = "sandboxPolicy.writableRoots exceeds the selected workspace roots"
	// LegacySandboxPolicyWritableRootsRequireEnvironment is returned when a
	// workspace-write override carries roots but no single environment was
	// selected.
	LegacySandboxPolicyWritableRootsRequireEnvironment = "sandboxPolicy.writableRoots requires one selected environment"
)

// LegacySandboxPolicyProfileID mirrors Rust's ConfigManager::legacy_profile_id
// (#65735): a legacy `sandboxPolicy` override is matched against the managed
// `allowed_permission_profiles` allow-list so a client cannot select permissions
// beyond it. The second result reports whether an allow-list is configured;
// without one every legacy policy stays unconstrained and the caller validates
// only its echoed writable roots. The caller validates those roots against its
// selected environment.
func (c *Config) LegacySandboxPolicyProfileID(policy *sandbox.SandboxPolicy) (string, bool, error) {
	if c == nil || c.Requirements == nil || c.Requirements.AllowedPermissionProfiles == nil || policy == nil {
		return "", false, nil
	}
	requirements := c.Requirements
	var profileID string
	var mode sandbox.SandboxMode
	switch policy.Kind {
	case sandbox.SandboxReadOnly:
		if policy.NetworkAccess {
			return "", true, fmt.Errorf("%s", LegacySandboxPolicyExceedsBuiltIn)
		}
		profileID, mode = sandbox.BuiltInPermissionProfileReadOnly, sandbox.SandboxReadOnly
	case sandbox.SandboxWorkspaceWrite, "":
		if policy.NetworkAccess {
			return "", true, fmt.Errorf("%s", LegacySandboxPolicyExceedsBuiltIn)
		}
		profileID, mode = sandbox.BuiltInPermissionProfileWorkspace, sandbox.SandboxWorkspaceWrite
	case sandbox.SandboxDangerFullAccess:
		profileID, mode = sandbox.BuiltInPermissionProfileDangerFullAccess, sandbox.SandboxDangerFullAccess
	default:
		return "", true, fmt.Errorf("%s", LegacySandboxPolicyExceedsBuiltIn)
	}
	if !permissionProfileAllowedByRequirements(requirements.AllowedPermissionProfiles, profileID) ||
		(len(requirements.AllowedSandboxModes) > 0 && !sandboxModeAllowed(requirements.AllowedSandboxModes, mode)) ||
		(mode == sandbox.SandboxDangerFullAccess && requirementsDenyReadConfigured(requirements.Permissions)) {
		return "", true, fmt.Errorf("managed requirements do not allow `%s`", profileID)
	}
	return profileID, true, nil
}

// requirementsDenyReadConfigured reports a non-empty managed
// `[permissions.filesystem] deny_read` rule set, which a full-access legacy
// override cannot honour.
func requirementsDenyReadConfigured(permissions map[string]any) bool {
	if permissions == nil {
		return false
	}
	filesystem, ok := permissions["filesystem"].(map[string]any)
	if !ok {
		return false
	}
	raw, ok := filesystem["deny_read"]
	if !ok {
		return false
	}
	switch value := raw.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(value) != ""
	case []string:
		return len(value) > 0
	case []any:
		return len(value) > 0
	case map[string]any:
		return len(value) > 0
	case map[string]string:
		return len(value) > 0
	default:
		return true
	}
}
