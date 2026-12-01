package appserver

import (
	"fmt"
	"path/filepath"
	"testing"

	"codex_go/config"
	"codex_go/sandbox"
)

// Rust #64829 (core/src/config/config_tests.rs
// `persisted_read_only_respects_read_allowlist_and_drops_default_proxy`): a
// saved read-only profile whose materialized read grants cannot be reused is
// rebuilt from the current configuration - writes stay disabled, network stays
// restricted, deny entries from both policies survive, and deny-glob scan
// depths merge by taking the larger bound or staying unbounded.
func TestPersistedReadOnlyProfileRebuildsReadsFromCurrentConfigurationLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name              string
		materialized      bool
		savedGlobDepth    *int
		configured        map[string]any
		configuredGlob    bool
		expectedGlobDepth *int
	}{
		{name: "canonical"},
		{name: "materialized", materialized: true},
		{name: "saved glob depth wins", materialized: true, savedGlobDepth: intPointer(8), configured: map[string]any{"glob_scan_max_depth": int64(2)}, configuredGlob: true, expectedGlobDepth: intPointer(8)},
		{name: "configured glob depth wins", materialized: true, savedGlobDepth: intPointer(2), configured: map[string]any{"glob_scan_max_depth": int64(8)}, configuredGlob: true, expectedGlobDepth: intPointer(8)},
		{name: "saved globs stay unbounded", materialized: true, configured: map[string]any{"glob_scan_max_depth": int64(2)}, configuredGlob: true},
		{name: "configured globs stay unbounded", materialized: true, savedGlobDepth: intPointer(8), configuredGlob: true},
		{name: "saved depth survives absent configured globs", materialized: true, savedGlobDepth: intPointer(8), expectedGlobDepth: intPointer(8)},
		{name: "ignore depth without configured globs", materialized: true, savedGlobDepth: intPointer(8), configured: map[string]any{"glob_scan_max_depth": int64(2)}, expectedGlobDepth: intPointer(8)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			codexHome := t.TempDir()
			private := filepath.Join(cwd, "private")

			fileSystem := map[string]any{":workspace_roots": "write"}
			if tc.configuredGlob {
				fileSystem[filepath.Join(cwd, "**", "*.key")] = "deny"
			}
			for key, value := range tc.configured {
				fileSystem[key] = value
			}
			cfg := &config.Config{Values: map[string]any{
				"default_permissions": "dev",
				"permissions": map[string]any{
					"dev": map[string]any{
						"filesystem": fileSystem,
						"network":    map[string]any{"enabled": true},
					},
				},
			}}

			saved := sandbox.ReadOnlyPermissionProfile()
			if tc.materialized {
				savedJSON := fmt.Sprintf(`{"type":"managed","network":"restricted","file_system":{"type":"restricted","entries":[`+
					`{"path":{"type":"path","path":%q},"access":"read"},`+
					`{"path":{"type":"path","path":%q},"access":"deny"},`+
					`{"path":{"type":"glob_pattern","pattern":%q},"access":"deny"}]}}`,
					codexHome, private, filepath.Join(cwd, "**", ".env"))
				if tc.savedGlobDepth != nil {
					savedJSON = fmt.Sprintf(`{"type":"managed","network":"restricted","file_system":{"type":"restricted","glob_scan_max_depth":%d,"entries":[`+
						`{"path":{"type":"path","path":%q},"access":"read"},`+
						`{"path":{"type":"path","path":%q},"access":"deny"},`+
						`{"path":{"type":"glob_pattern","pattern":%q},"access":"deny"}]}}`,
						*tc.savedGlobDepth, codexHome, private, filepath.Join(cwd, "**", ".env"))
				}
				parsed, err := sandbox.ParseRuntimePermissionProfileJSON(savedJSON)
				if err != nil {
					t.Fatalf("ParseRuntimePermissionProfileJSON() error = %v", err)
				}
				saved = *parsed
			}

			resolution, ok := restoredPermissionProfileResolution(cfg, cwd, nil, &saved)
			if !ok {
				t.Fatal("saved read-only profile was not restored")
			}
			profile := resolution.Profile
			if profile == nil || profile.SandboxPolicy == nil || profile.SandboxPolicy.Kind != sandbox.SandboxReadOnly {
				t.Fatalf("restored profile = %#v, want read-only", profile)
			}
			if profile.AllowsNetwork() {
				t.Fatal("restored profile allows network access")
			}
			for _, entry := range profile.RuntimeFileSystemEntries() {
				if entry.Access == sandbox.FileSystemAccessWrite {
					t.Fatalf("restored profile kept a write grant: %#v", entry)
				}
			}
			if tc.materialized {
				if !profile.DeniesReadPath(private) {
					t.Fatal("saved path denial was dropped")
				}
				if !profile.DeniesReadPath(filepath.Join(cwd, "a", "b", "c", ".env")) {
					t.Fatal("saved deny glob was dropped")
				}
				if tc.configuredGlob && !profile.DeniesReadPath(filepath.Join(cwd, "a", "b", "c", "prod.key")) {
					t.Fatal("configured deny glob was dropped")
				}
				for _, entry := range profile.RuntimeFileSystemEntries() {
					if entry.Path.Type == "path" && entry.Path.Path == codexHome {
						t.Fatalf("saved materialized read grant survived: %#v", entry)
					}
				}
			}
			depth := sandbox.RuntimeGlobScanMaxDepth(*profile)
			switch {
			case tc.expectedGlobDepth == nil && depth != nil:
				t.Fatalf("glob scan depth = %d, want unbounded", *depth)
			case tc.expectedGlobDepth != nil && (depth == nil || *depth != *tc.expectedGlobDepth):
				t.Fatalf("glob scan depth = %#v, want %d", depth, *tc.expectedGlobDepth)
			}
		})
	}
}

// Rust #64829 (app-server thread_resume.rs `repeated resume under scoped
// writable default`): two consecutive cold resumes must keep the saved
// read-only restriction instead of falling back to the writable default.
func TestRepeatedColdResumeKeepsSavedReadOnlyUnderScopedDefaultLikeRust(t *testing.T) {
	cwd := t.TempDir()
	cfg := &config.Config{Values: map[string]any{
		"default_permissions": "scoped",
		"permissions": map[string]any{
			"scoped": map[string]any{
				"filesystem": map[string]any{":minimal": "read", ":workspace_roots": "write"},
			},
		},
	}}
	savedJSON := fmt.Sprintf(`{"type":"managed","network":"restricted","file_system":{"type":"restricted","entries":[`+
		`{"path":{"type":"path","path":%q},"access":"read"}]}}`, cwd)
	saved, err := sandbox.ParseRuntimePermissionProfileJSON(savedJSON)
	if err != nil {
		t.Fatalf("ParseRuntimePermissionProfileJSON() error = %v", err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		resolution, ok := restoredPermissionProfileResolution(cfg, cwd, nil, saved)
		if !ok {
			t.Fatalf("resume %d did not restore the saved read-only profile", attempt+1)
		}
		if resolution.Profile == nil || resolution.Profile.SandboxPolicy == nil ||
			resolution.Profile.SandboxPolicy.Kind != sandbox.SandboxReadOnly {
			t.Fatalf("resume %d profile = %#v, want read-only", attempt+1, resolution.Profile)
		}
		reparsed, err := sandbox.ParseRuntimePermissionProfileJSON(resolution.ProfileJSON)
		if err != nil {
			t.Fatalf("resume %d ParseRuntimePermissionProfileJSON() error = %v", attempt+1, err)
		}
		saved = reparsed
	}
}

