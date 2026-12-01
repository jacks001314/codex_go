package appserver

import (
	"encoding/json"
	"strings"

	"codex_go/config"
	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/turn"
	"codex_go/utils"
)

// sandboxPermissionProfileJSON returns the canonical runtime JSON for a
// resolved thread profile without changing its identity.
func sandboxPermissionProfileJSON(resolution *config.SandboxPermissionProfileResolution) string {
	if resolution == nil {
		return ""
	}
	if raw := strings.TrimSpace(resolution.ProfileJSON); raw != "" {
		return raw
	}
	if resolution.Profile == nil {
		return ""
	}
	raw, err := sandbox.RuntimePermissionProfileJSON(*resolution.Profile)
	if err != nil {
		return ""
	}
	return raw
}

// persistedPermissionProfileFromRecord recovers the unnamed runtime profile
// stored by a thread-owned turn-context snapshot. The profile is fallback
// state: an explicit permission selection, a sandbox policy, or a
// sandbox_workspace_write override keeps the request authoritative (Rust
// #53419).
func persistedPermissionProfileFromRecord(record *session.Record, params *turn.TurnStartParams) *sandbox.PermissionProfile {
	if record == nil || params == nil {
		return nil
	}
	if params.PersistedPermissionProfile != nil {
		return params.PersistedPermissionProfile
	}
	if strings.TrimSpace(record.Metadata.ActivePermissionProfile) != "" ||
		params.Permissions != nil ||
		turnStartSandboxPolicyPresent(params.SandboxPolicy) ||
		hasExplicitPermissionConfigOverride(params.Config) {
		return nil
	}
	raw, ok := record.Metadata.Extra["permission_profile"]
	if !ok || raw == nil {
		return nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	profile, err := sandbox.ParseRuntimePermissionProfileJSON(string(encoded))
	if err != nil {
		return nil
	}
	// Rust #64829: a read-only profile with restricted network stays restorable
	// even when it carries materialized read grants, because its reads are
	// rebuilt from the current configuration instead of reused directly.
	if !persistedPermissionProfileIsPortable(encoded) && !permissionProfileIsReadOnlyRestricted(profile) {
		return nil
	}
	return profile
}

func applyPersistedPermissionProfileToTurnParams(record *session.Record, params *turn.TurnStartParams) {
	if params == nil || params.PersistedPermissionProfile != nil {
		return
	}
	params.PersistedPermissionProfile = persistedPermissionProfileFromRecord(record, params)
}

func hasExplicitPermissionConfigOverride(values map[string]any) bool {
	for key, value := range values {
		if value == nil {
			continue
		}
		key = strings.TrimSpace(key)
		switch {
		case strings.EqualFold(key, "permission_profile"),
			strings.EqualFold(key, "default_permissions"),
			strings.EqualFold(key, "sandbox_mode"):
			return true
		case strings.HasPrefix(key, "sandbox_workspace_write"):
			return true
		}
	}
	return false
}

func hasPermissionProfileConfigOverride(values map[string]any) bool {
	for key, value := range values {
		if value == nil {
			continue
		}
		key = strings.TrimSpace(key)
		if strings.EqualFold(key, "permission_profile") || strings.EqualFold(key, "default_permissions") {
			return true
		}
	}
	return false
}

// persistedPermissionProfileIsPortable rejects snapshots that describe an
// executor's enforcement boundary or materialized filesystem grants. Those
// grants may outlive the workspace they came from and are not thread defaults
// (Rust #53419). Managed deny-read entries are preserved by the caller.
func persistedPermissionProfileIsPortable(raw []byte) bool {
	var candidate struct {
		Type    string `json:"type"`
		FileSys *struct {
			Entries []struct {
				Path struct {
					Type string `json:"type"`
				} `json:"path"`
				Access string `json:"access"`
			} `json:"entries"`
		} `json:"file_system"`
	}
	if err := json.Unmarshal(raw, &candidate); err != nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(candidate.Type), "external") {
		return false
	}
	if candidate.FileSys == nil {
		return true
	}
	for _, entry := range candidate.FileSys.Entries {
		if !strings.EqualFold(strings.TrimSpace(entry.Access), string(sandbox.FileSystemAccessRead)) {
			continue
		}
		switch strings.TrimSpace(entry.Path.Type) {
		case "", "path", "glob_pattern":
			return false
		}
	}
	return true
}

// permissionProfileIsReadOnlyRestricted reports whether the saved profile
// denies writes and network access. Such a profile can be rebuilt as read-only
// from the current configuration when its materialized reads are not reusable
// (Rust #64829).
func permissionProfileIsReadOnlyRestricted(profile *sandbox.PermissionProfile) bool {
	if profile == nil || profile.Disabled {
		return false
	}
	if profile.LegacySandboxPolicy().Kind != sandbox.SandboxReadOnly {
		return false
	}
	return !profile.AllowsNetwork()
}

// restoredPermissionProfileResolution materializes a saved unnamed profile for
// the current turn. A read-only profile keeps writes disabled and network
// restricted while its read grants come from the current configuration, so
// repeated cold resumes cannot fall back to a writable default (Rust #64829).
// The effective managed deny-read entries are always applied so restoring a
// saved profile cannot weaken current policy (Rust #53419).
func restoredPermissionProfileResolution(cfg *config.Config, cwd string, workspaceRoots []string, saved *sandbox.PermissionProfile) (*config.SandboxPermissionProfileResolution, bool) {
	if cfg == nil || saved == nil {
		return nil, false
	}
	readOnlyRestricted := permissionProfileIsReadOnlyRestricted(saved)
	if !readOnlyRestricted && !cfg.PermissionProfileSatisfiesRequirements(saved) {
		return nil, false
	}
	if readOnlyRestricted && !cfg.SavedReadOnlyPermissionProfileAllowed() {
		return nil, false
	}
	var restored sandbox.PermissionProfile
	if readOnlyRestricted {
		// A configuration that does not materialize a default still restores the
		// saved read-only restriction; only its read grants fall back to the
		// canonical read-only profile, as Rust's default `permission_profile`.
		configured, _ := cfg.ResolveSandboxPermissionProfileWithWorkspaceRoots("", cwd, workspaceRoots)
		defaultProfile := sandbox.ReadOnlyPermissionProfile()
		configuredProfile := &defaultProfile
		if configured != nil && configured.Profile != nil {
			configuredProfile = configured.Profile
		}
		readOnly := configuredProfile.IntersectWithReadOnly()
		if readOnly == nil {
			return nil, false
		}
		merged, err := sandbox.PreserveDeniedReads(*readOnly, *saved)
		if err != nil {
			return nil, false
		}
		merged, err = sandbox.PreserveDeniedReads(*merged, *configuredProfile)
		if err != nil {
			return nil, false
		}
		merged, err = sandbox.WithRuntimeGlobScanMaxDepth(*merged, sandbox.MergeRuntimeGlobScanMaxDepth(*saved, *configuredProfile))
		if err != nil {
			return nil, false
		}
		restored = *merged
	} else {
		restored = *saved
		restored.DeniedReadEntries = append([]sandbox.FileSystemSandboxEntry(nil), saved.DeniedReadEntries...)
	}
	if cfg.Requirements != nil {
		denials, err := config.FilesystemDenyReadEntriesFromPermissions(cfg.Requirements.Permissions, utils.NativePathConvention())
		if err != nil {
			return nil, false
		}
		if len(denials) > 0 {
			// Updating only DeniedReadEntries leaves canonical runtimeJSON stale.
			// Merge into the representation the sandbox launcher actually uses.
			required := sandbox.ReadOnlyPermissionProfile()
			required.DeniedReadEntries = denials
			merged, err := sandbox.PreserveDeniedReads(restored, required)
			if err != nil {
				return nil, false
			}
			// Keep the legacy deny projection for disabled/external profiles,
			// whose wire enforcement intentionally has no filesystem section.
			merged.DeniedReadEntries = config.AppendFilesystemDenyReadEntries(restored.DeniedReadEntries, denials)
			restored = *merged
		}
	}
	raw, err := sandbox.RuntimePermissionProfileJSON(restored)
	if err != nil {
		return nil, false
	}
	return &config.SandboxPermissionProfileResolution{Profile: &restored, ProfileJSON: raw}, true
}
