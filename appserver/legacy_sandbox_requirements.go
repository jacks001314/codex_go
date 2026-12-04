package appserver

import (
	"path/filepath"
	"strings"

	"codex_go/config"
	"codex_go/execserver"
	"codex_go/sandbox"
)

// enforceLegacySandboxPolicy mirrors Rust #65735's legacy override check: with a
// managed permission-profile allow-list configured, a `sandboxPolicy` override
// must name an allowed built-in profile, and workspace-write writable roots
// echoed by a client must stay inside the one selected environment's workspace.
// Echoed roots are dropped afterwards so they follow the environment instead of
// becoming absolute grants.
func enforceLegacySandboxPolicy(cfg *config.Config, policy *sandbox.SandboxPolicy, selections []map[string]any, cwd string) (*sandbox.SandboxPolicy, error) {
	if cfg == nil || policy == nil {
		return policy, nil
	}
	if _, constrained, err := cfg.LegacySandboxPolicyProfileID(policy); err != nil {
		return nil, jsonRPCInvalidRequest(err.Error())
	} else if !constrained {
		return policy, nil
	}
	if policy.Kind != sandbox.SandboxWorkspaceWrite && policy.Kind != "" {
		return policy, nil
	}
	if len(policy.WritableRoots) == 0 {
		return policy, nil
	}
	if len(selections) != 1 {
		return nil, jsonRPCInvalidRequest(config.LegacySandboxPolicyWritableRootsRequireEnvironment)
	}
	environmentID := selectionEnvironmentID(selections[0])
	roots := environmentWorkspaceRoots(selections[0], cwd)
	if !legacyWritableRootsWithin(policy.WritableRoots, roots, environmentID == execserver.LocalEnvironmentID, cwd) {
		return nil, jsonRPCInvalidRequest(config.LegacySandboxPolicyWritableRootsExceeded)
	}
	clone := *policy
	clone.Kind = sandbox.SandboxWorkspaceWrite
	clone.WritableRoots = nil
	return &clone, nil
}

// enforceThreadSettingsLegacySandboxPolicy validates a legacy settings update,
// which carries only a sandbox mode: the allow-list still decides whether the
// mode may be selected (Rust #65735's thread/settings/update path).
func enforceThreadSettingsLegacySandboxPolicy(cfg *config.Config, mode string) error {
	if cfg == nil || strings.TrimSpace(mode) == "" {
		return nil
	}
	policy, err := sandbox.SandboxPolicyFromMode(sandbox.SandboxMode(strings.TrimSpace(mode)))
	if err != nil {
		return jsonRPCInvalidRequest("invalid sandboxPolicy: " + err.Error())
	}
	if _, _, err := cfg.LegacySandboxPolicyProfileID(policy); err != nil {
		return jsonRPCInvalidRequest(err.Error())
	}
	return nil
}

// environmentWorkspaceRoots reads a selection's workspace roots, falling back to
// its cwd and then the turn's cwd.
func environmentWorkspaceRoots(selection map[string]any, fallback string) []string {
	roots := stringSliceFromAny(firstNonNil(selection["workspaceRoots"], selection["workspace_roots"]))
	trimmed := make([]string, 0, len(roots)+1)
	for _, root := range roots {
		if root = strings.TrimSpace(root); root != "" {
			trimmed = append(trimmed, root)
		}
	}
	if len(trimmed) > 0 {
		return trimmed
	}
	if cwd := strings.TrimSpace(firstNonEmpty(
		threadItemStringFromAnyMap(selection, "cwd"),
		threadItemStringFromAnyMap(selection, "CWD"),
	)); cwd != "" {
		return []string{cwd}
	}
	if fallback = strings.TrimSpace(fallback); fallback != "" {
		return []string{fallback}
	}
	return nil
}

// legacyWritableRootsWithin reports whether every echoed root names one of the
// environment's workspace roots. A local environment also accepts system alias
// spellings of the same directory, because a legacy response may expand
// /var to /private/var; a remote environment keeps the client's spelling.
func legacyWritableRootsWithin(echoed []string, roots []string, local bool, cwd string) bool {
	candidates := make([]string, 0, len(roots)*2)
	for _, root := range roots {
		normalized := legacyWritableRootSpelling(root, cwd)
		if normalized == "" {
			continue
		}
		candidates = append(candidates, normalized)
		if local {
			if aliased := legacyWritableRootAlias(normalized); aliased != "" && aliased != normalized {
				candidates = append(candidates, aliased)
			}
		}
	}
	for _, root := range echoed {
		normalized := legacyWritableRootSpelling(root, cwd)
		if normalized == "" {
			return false
		}
		matched := false
		for _, candidate := range candidates {
			if candidate == normalized {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func legacyWritableRootSpelling(root string, cwd string) string {
	root = strings.TrimSpace(root)
	if root == "" {
		return ""
	}
	if !filepath.IsAbs(root) {
		if strings.TrimSpace(cwd) == "" {
			return ""
		}
		root = filepath.Join(cwd, root)
	}
	return filepath.Clean(root)
}

func legacyWritableRootAlias(root string) string {
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return ""
	}
	return filepath.Clean(resolved)
}
