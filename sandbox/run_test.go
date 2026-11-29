package sandbox

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	json "github.com/goccy/go-json"
)

func TestBuildCommandRunPlanAllowsFullAccessProfile(t *testing.T) {
	plan, err := BuildCommandRunPlan(&CommandRunRequest{
		PermissionProfile: ":danger-full-access",
		Command:           []string{"echo", "hello"},
	})
	if err != nil {
		t.Fatalf("BuildCommandRunPlan() error = %v", err)
	}
	if plan.RequiresPlatformSandbox {
		t.Fatalf("RequiresPlatformSandbox = true, reason %q", plan.UnsupportedReason)
	}
	if plan.PermissionProfileID != ":danger-full-access" || plan.PermissionProfile == nil || !plan.PermissionProfile.Disabled {
		t.Fatalf("plan profile = %+v id %q", plan.PermissionProfile, plan.PermissionProfileID)
	}
}

func TestBuildCommandRunPlanRejectsSandboxedProfilesWithoutBackend(t *testing.T) {
	plan, err := BuildCommandRunPlan(&CommandRunRequest{
		PermissionProfile: ":workspace",
		Command:           []string{"go", "version"},
	})
	if err != nil {
		t.Fatalf("BuildCommandRunPlan() error = %v", err)
	}
	if runtime.GOOS == "linux" {
		if plan.RequiresPlatformSandbox || len(plan.Command) == 0 || plan.Command[0] != "codex-linux-sandbox" {
			t.Fatalf("linux plan = %+v", plan)
		}
		return
	}
	if runtime.GOOS == "windows" {
		if plan.RequiresPlatformSandbox || len(plan.Command) == 0 || plan.Command[0] != "go" {
			t.Fatalf("windows plan = %+v", plan)
		}
		return
	}
	if runtime.GOOS == "darwin" {
		// macOS enforces the profile through sandbox-exec, so the plan carries a
		// wrapped Seatbelt command instead of an unsupported reason.
		if plan.RequiresPlatformSandbox || plan.SandboxType != SandboxTypeMacosSeatbelt {
			t.Fatalf("darwin plan = %+v", plan)
		}
		if len(plan.Command) == 0 || plan.Command[0] != macOSSeatbeltExecutable {
			t.Fatalf("darwin command = %#v, want the Seatbelt launcher", plan.Command)
		}
		if plan.UnsupportedReason != "" {
			t.Fatalf("darwin unsupported reason = %q, want none", plan.UnsupportedReason)
		}
		return
	}
	if !plan.RequiresPlatformSandbox || !strings.Contains(plan.UnsupportedReason, `permission profile ":workspace"`) {
		t.Fatalf("plan = %+v", plan)
	}
	if err := plan.UnsupportedError(); !errors.Is(err, ErrPlatformSandboxUnsupported) {
		t.Fatalf("UnsupportedError() = %v, want ErrPlatformSandboxUnsupported", err)
	}
}

func TestBuildCommandRunPlanValidatesSandboxStateJSON(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
		want  string
	}{
		{name: "invalid JSON", state: "{", want: "sandbox state JSON is invalid"},
		{name: "missing profile", state: fmt.Sprintf(`{"sandbox_cwd":%q}`, t.TempDir()), want: "missing permission_profile"},
		{name: "missing cwd", state: `{"permission_profile":{"type":"disabled"}}`, want: "missing sandbox_cwd"},
		{name: "relative cwd", state: `{"permission_profile":{"type":"disabled"},"sandbox_cwd":"relative"}`, want: "sandbox state cwd is not native to this host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := BuildCommandRunPlan(&CommandRunRequest{
				SandboxStateJSON: tc.state,
				Command:          []string{"go", "version"},
			})
			if !errors.Is(err, ErrInvalidSandboxRunRequest) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("BuildCommandRunPlan() error = %v, want ErrInvalidSandboxRunRequest containing %q", err, tc.want)
			}
		})
	}
}

func TestBuildCommandRunPlanAppliesSandboxStateReadableRootsAsReadOnly(t *testing.T) {
	readableRoot := filepath.Join(t.TempDir(), "docs")
	sandboxExe := filepath.Join(t.TempDir(), "custom-codex-linux-sandbox")
	cwd := t.TempDir()
	state := fmt.Sprintf(`{
		"permission_profile": {
			"type": "managed",
			"file_system": {
				"type": "restricted",
				"entries": [
					{"path": {"type": "special", "value": {"kind": "minimal"}}, "access": "read"}
				]
			},
			"network": "enabled"
		},
		"sandbox_cwd": %q,
		"codex_linux_sandbox_exe": %q,
		"use_legacy_landlock": true
	}`, cwd, sandboxExe)
	plan, err := BuildCommandRunPlan(&CommandRunRequest{
		SandboxStateJSON:     state,
		SandboxReadableRoots: []string{readableRoot},
		Command:              []string{"go", "version"},
	})
	if err != nil {
		t.Fatalf("BuildCommandRunPlan() error = %v", err)
	}
	access := permissionProfilePathAccess(t, plan.PermissionProfileJSON, readableRoot)
	if access != string(FileSystemAccessRead) {
		t.Fatalf("readable root was widened to write: %s", plan.PermissionProfileJSON)
	}
	if plan.CWD != filepath.Clean(cwd) {
		t.Fatalf("CWD = %q, want sandbox state cwd %q", plan.CWD, filepath.Clean(cwd))
	}
	if plan.CodexLinuxSandboxExe != filepath.Clean(sandboxExe) {
		t.Fatalf("CodexLinuxSandboxExe = %q, want %q", plan.CodexLinuxSandboxExe, filepath.Clean(sandboxExe))
	}
	if !plan.UseLegacyLandlock {
		t.Fatalf("UseLegacyLandlock = false, want sandbox state value true")
	}
	if runtime.GOOS == "linux" {
		if plan.RequiresPlatformSandbox || len(plan.Command) == 0 || plan.Command[0] != filepath.Clean(sandboxExe) {
			t.Fatalf("linux plan = %+v", plan)
		}
		if !containsSandboxArg(plan.Command, "--use-legacy-landlock") {
			t.Fatalf("linux command missing legacy landlock flag: %#v", plan.Command)
		}
		return
	}
	if runtime.GOOS == "windows" {
		if plan.RequiresPlatformSandbox || len(plan.Command) == 0 || plan.Command[0] != "go" {
			t.Fatalf("windows plan = %+v", plan)
		}
		return
	}
	if runtime.GOOS == "darwin" {
		// The Seatbelt launcher receives the readable roots as read-only policy
		// entries; the sandbox state CWD still decides the working directory.
		if plan.RequiresPlatformSandbox || plan.SandboxType != SandboxTypeMacosSeatbelt {
			t.Fatalf("darwin plan = %+v", plan)
		}
		if len(plan.Command) == 0 || plan.Command[0] != macOSSeatbeltExecutable {
			t.Fatalf("darwin command = %#v, want the Seatbelt launcher", plan.Command)
		}
		if plan.UnsupportedReason != "" {
			t.Fatalf("darwin unsupported reason = %q, want none", plan.UnsupportedReason)
		}
		return
	}
	if !plan.RequiresPlatformSandbox || !strings.Contains(plan.UnsupportedReason, "sandbox state") {
		t.Fatalf("non-linux plan = %+v", plan)
	}
}

func TestBuildCommandRunPlanUsesRequestLegacyLandlockWithoutSandboxState(t *testing.T) {
	profile := WorkspaceWritePermissionProfile()
	plan, err := BuildCommandRunPlan(&CommandRunRequest{
		ResolvedPermissionProfile:   &profile,
		ResolvedPermissionProfileID: "dev",
		UseLegacyLandlock:           true,
		Command:                     []string{"go", "version"},
		CWD:                         t.TempDir(),
	})
	if err != nil {
		t.Fatalf("BuildCommandRunPlan() error = %v", err)
	}
	if !plan.UseLegacyLandlock {
		t.Fatalf("UseLegacyLandlock = false, want request value true")
	}
	if runtime.GOOS == "linux" && !containsSandboxArg(plan.Command, "--use-legacy-landlock") {
		t.Fatalf("linux command missing legacy landlock flag: %#v", plan.Command)
	}
}

func TestBuildCommandRunPlanUsesRequestLinuxSandboxHelper(t *testing.T) {
	helper := filepath.Join(t.TempDir(), "codex-linux-sandbox")
	profile := WorkspaceWritePermissionProfile()
	plan, err := BuildCommandRunPlan(&CommandRunRequest{
		ResolvedPermissionProfile:   &profile,
		ResolvedPermissionProfileID: "dev",
		CodexLinuxSandboxExe:        helper,
		Command:                     []string{"go", "version"},
		CWD:                         t.TempDir(),
	})
	if err != nil {
		t.Fatalf("BuildCommandRunPlan() error = %v", err)
	}
	if plan.CodexLinuxSandboxExe != filepath.Clean(helper) {
		t.Fatalf("CodexLinuxSandboxExe = %q, want %q", plan.CodexLinuxSandboxExe, filepath.Clean(helper))
	}
	if runtime.GOOS == "linux" && (len(plan.Command) == 0 || plan.Command[0] != filepath.Clean(helper)) {
		t.Fatalf("linux command = %#v, want helper %q", plan.Command, filepath.Clean(helper))
	}
}

func TestBuildCommandRunPlanCanonicalProfileWinsOverStaleJSONLikeRust(t *testing.T) {
	canonical := `{"type":"managed","file_system":{"type":"restricted","entries":[{"path":{"type":"special","value":{"kind":"root"}},"access":"read"},{"path":{"type":"glob_pattern","pattern":"**/*.env"},"access":"deny"}]},"network":"enabled"}`
	profile, err := ParseRuntimePermissionProfileJSON(canonical)
	if err != nil {
		t.Fatalf("ParseRuntimePermissionProfileJSON() error = %v", err)
	}
	plan, err := BuildCommandRunPlan(&CommandRunRequest{
		ResolvedPermissionProfile:     profile,
		ResolvedPermissionProfileID:   "canonical",
		ResolvedPermissionProfileJSON: `{"type":"disabled"}`,
		Command:                       []string{"go", "version"},
		CWD:                           t.TempDir(),
	})
	if err != nil {
		t.Fatalf("BuildCommandRunPlan() error = %v", err)
	}
	if !strings.Contains(plan.PermissionProfileJSON, `"access":"deny"`) || !strings.Contains(plan.PermissionProfileJSON, `"network":"enabled"`) || strings.Contains(plan.PermissionProfileJSON, `"type":"disabled"`) {
		t.Fatalf("plan used stale derived JSON: %s", plan.PermissionProfileJSON)
	}
	if plan.PermissionProfile == nil || !plan.PermissionProfile.HasDenyReadEntries() || !plan.PermissionProfile.AllowsNetwork() {
		t.Fatalf("plan profile = %#v", plan.PermissionProfile)
	}
}

func TestRuntimePermissionProfileJSONUsesRustTaggedPathShapes(t *testing.T) {
	readOnly, err := RuntimePermissionProfileJSON(ReadOnlyPermissionProfile())
	if err != nil {
		t.Fatalf("RuntimePermissionProfileJSON(read-only) error = %v", err)
	}
	wantReadOnly := `{"type":"managed","file_system":{"type":"restricted","entries":[{"path":{"type":"special","value":{"kind":"root"}},"access":"read"}]},"network":"restricted"}`
	if readOnly != wantReadOnly {
		t.Fatalf("read-only profile = %s, want %s", readOnly, wantReadOnly)
	}

	profile, err := ParseRuntimePermissionProfileJSON(`{"type":"managed","file_system":{"type":"restricted","entries":[{"path":{"type":"special","value":{"kind":"root"}},"access":"read"},{"path":{"type":"glob_pattern","pattern":"**/*.env"},"access":"deny"}]},"network":"restricted"}`)
	if err != nil {
		t.Fatalf("ParseRuntimePermissionProfileJSON() error = %v", err)
	}
	encoded, err := RuntimePermissionProfileJSON(*profile)
	if err != nil {
		t.Fatalf("RuntimePermissionProfileJSON() error = %v", err)
	}
	if strings.Contains(encoded, `"path":""`) || strings.Contains(encoded, `"pattern":""`) || strings.Contains(encoded, `"subpath":null`) {
		t.Fatalf("tagged path leaked inactive variant fields: %s", encoded)
	}
}

func TestPermissionProfileAdditionalGrantsPreserveCanonicalEntriesLikeRust(t *testing.T) {
	canonical := `{"type":"managed","file_system":{"type":"restricted","entries":[{"path":{"type":"special","value":{"kind":"root"}},"access":"read"},{"path":{"type":"glob_pattern","pattern":"**/*.env"},"access":"deny"}]},"network":"restricted"}`
	profile, err := ParseRuntimePermissionProfileJSON(canonical)
	if err != nil {
		t.Fatalf("ParseRuntimePermissionProfileJSON() error = %v", err)
	}
	writeRoot := filepath.Join(t.TempDir(), "generated")
	networkEnabled := true
	effective, err := PermissionProfileWithAdditionalPermissions(profile, &AdditionalPermissionProfile{
		Network: &networkEnabled, FileSystem: []string{writeRoot},
	})
	if err != nil {
		t.Fatalf("PermissionProfileWithAdditionalPermissions() error = %v", err)
	}
	raw, err := RuntimePermissionProfileJSON(*effective)
	if err != nil {
		t.Fatalf("RuntimePermissionProfileJSON() error = %v", err)
	}
	if !strings.Contains(raw, `"kind":"root"`) || !strings.Contains(raw, `"access":"deny"`) || !strings.Contains(raw, `"network":"enabled"`) {
		t.Fatalf("canonical entries were lost: %s", raw)
	}
	if access := permissionProfilePathAccess(t, raw, cleanRunPath(writeRoot)); access != string(FileSystemAccessWrite) {
		t.Fatalf("write root access = %q in %s", access, raw)
	}
}

// TestPermissionProfileReadOnlyGrantReachesTheProfileLikeRust mirrors Rust's
// read/write split in `merge_permission_profiles`: a read-only grant (the
// credential-broker shell snapshot, #48073) must reach the command's profile as
// a read entry instead of being dropped, and an unrestricted profile stays
// unrestricted rather than being narrowed to a restricted one.
func TestPermissionProfileReadOnlyGrantReachesTheProfileLikeRust(t *testing.T) {
	readonly := ReadOnlyPermissionProfile()
	snapshot := filepath.Join(t.TempDir(), "shell-snapshot.sh")
	effective, err := PermissionProfileWithAdditionalPermissions(&readonly, &AdditionalPermissionProfile{
		ReadFileSystem: []string{snapshot},
	})
	if err != nil {
		t.Fatalf("PermissionProfileWithAdditionalPermissions() error = %v", err)
	}
	raw, err := RuntimePermissionProfileJSON(*effective)
	if err != nil {
		t.Fatalf("RuntimePermissionProfileJSON() error = %v", err)
	}
	if access := permissionProfilePathAccess(t, raw, cleanRunPath(snapshot)); access != string(FileSystemAccessRead) {
		t.Fatalf("read-only grant access = %q in %s", access, raw)
	}

	// A danger-full-access profile already reads every path, so the grant must
	// not turn it into a restricted profile.
	fullAccess := FullAccessPermissionProfile()
	effective, err = PermissionProfileWithAdditionalPermissions(&fullAccess, &AdditionalPermissionProfile{
		ReadFileSystem: []string{snapshot},
	})
	if err != nil {
		t.Fatalf("PermissionProfileWithAdditionalPermissions() error = %v", err)
	}
	if !effective.Disabled && !effective.LegacySandboxPolicy().HasFullDiskReadAccess() {
		raw, _ := RuntimePermissionProfileJSON(*effective)
		t.Fatalf("unrestricted profile was narrowed by a read-only grant: %s", raw)
	}
}

func TestWindowsPermissionProfilesIgnoreSymbolicSlashTmpLikeRust(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific symbolic slash_tmp semantics")
	}
	cwd := t.TempDir()
	slashTmpOnly := `{"type":"managed","file_system":{"type":"restricted","entries":[{"path":{"type":"special","value":{"kind":"root"}},"access":"read"},{"path":{"type":"special","value":{"kind":"slash_tmp"}},"access":"write"}]},"network":"restricted"}`
	profile, err := ParseRuntimePermissionProfileJSON(slashTmpOnly)
	if err != nil {
		t.Fatalf("ParseRuntimePermissionProfileJSON() error = %v", err)
	}
	if profile.SandboxPolicy.Kind != SandboxReadOnly || profile.SandboxPolicy.HasFullDiskWriteAccess() {
		t.Fatalf("symbolic slash_tmp write profile = %#v", profile)
	}
	if roots := profile.SandboxPolicy.GetWritableRootsWithCWD(cwd); len(roots) != 0 {
		t.Fatalf("symbolic slash_tmp produced Windows writable roots: %#v", roots)
	}
	canonical, err := RuntimePermissionProfileJSON(*profile)
	if err != nil || !strings.Contains(canonical, `"kind":"slash_tmp"`) {
		t.Fatalf("canonical profile = %q, error = %v", canonical, err)
	}

	for _, access := range []string{"read", "deny"} {
		raw := fmt.Sprintf(`{"type":"managed","file_system":{"type":"restricted","entries":[{"path":{"type":"special","value":{"kind":"root"}},"access":"write"},{"path":{"type":"special","value":{"kind":"slash_tmp"}},"access":%q}]},"network":"restricted"}`, access)
		rootProfile, parseErr := ParseRuntimePermissionProfileJSON(raw)
		if parseErr != nil {
			t.Fatalf("ParseRuntimePermissionProfileJSON(%s) error = %v", access, parseErr)
		}
		if !rootProfile.SandboxPolicy.HasFullDiskWriteAccess() || !rootProfile.SandboxPolicy.HasFullDiskReadAccess() || rootProfile.HasDenyReadEntries() {
			t.Fatalf("root write + slash_tmp %s profile = %#v", access, rootProfile)
		}
		wire, wireErr := parseRustPermissionProfileWireJSON([]byte(raw))
		if wireErr != nil || !wire.canReadPathWithCWD(filepath.Join(cwd, "file.txt"), cwd) {
			t.Fatalf("root write + slash_tmp %s access check failed: wire=%#v error=%v", access, wire, wireErr)
		}
	}

	literalSlashTmp := `{"type":"managed","file_system":{"type":"restricted","entries":[{"path":{"type":"special","value":{"kind":"root"}},"access":"read"},{"path":{"type":"path","path":"/tmp"},"access":"write"}]},"network":"restricted"}`
	literalProfile, err := ParseRuntimePermissionProfileJSON(literalSlashTmp)
	if err != nil {
		t.Fatalf("ParseRuntimePermissionProfileJSON(literal /tmp) error = %v", err)
	}
	if literalProfile.SandboxPolicy.Kind != SandboxWorkspaceWrite || len(literalProfile.SandboxPolicy.WritableRoots) != 1 || literalProfile.SandboxPolicy.WritableRoots[0] != "/tmp" {
		t.Fatalf("literal /tmp profile = %#v", literalProfile)
	}

	legacy := WorkspaceWritePermissionProfile()
	legacyRaw, err := RuntimePermissionProfileJSON(legacy)
	if err != nil {
		t.Fatalf("RuntimePermissionProfileJSON(legacy workspace) error = %v", err)
	}
	roundTrip, err := ParseRuntimePermissionProfileJSON(legacyRaw)
	if err != nil {
		t.Fatalf("ParseRuntimePermissionProfileJSON(legacy workspace) error = %v", err)
	}
	if roundTrip.SandboxPolicy.Kind != SandboxWorkspaceWrite || roundTrip.SandboxPolicy.ExcludeSlashTmp || roundTrip.SandboxPolicy.ExcludeTmpdirEnvVar || len(roundTrip.SandboxPolicy.WritableRoots) != 0 {
		t.Fatalf("legacy workspace round-trip profile = %#v", roundTrip)
	}
	wantRoots := legacy.SandboxPolicy.GetWritableRootsWithCWD(cwd)
	gotRoots := roundTrip.SandboxPolicy.GetWritableRootsWithCWD(cwd)
	if fmt.Sprint(gotRoots) != fmt.Sprint(wantRoots) {
		t.Fatalf("legacy workspace roots = %#v, want %#v", gotRoots, wantRoots)
	}
}

func TestBuildCommandRunPlanAllowsNetworkForProxy(t *testing.T) {
	profile := WorkspaceWritePermissionProfile()
	plan, err := BuildCommandRunPlan(&CommandRunRequest{
		ResolvedPermissionProfile:   &profile,
		ResolvedPermissionProfileID: "dev",
		UseLegacyLandlock:           true,
		AllowNetworkForProxy:        true,
		Command:                     []string{"go", "version"},
		CWD:                         t.TempDir(),
	})
	if err != nil {
		t.Fatalf("BuildCommandRunPlan() error = %v", err)
	}
	if !plan.AllowNetworkForProxy {
		t.Fatalf("AllowNetworkForProxy = false, want true")
	}
	if runtime.GOOS == "linux" {
		if !containsSandboxArg(plan.Command, "--allow-network-for-proxy") {
			t.Fatalf("linux command missing managed proxy flag: %#v", plan.Command)
		}
		if containsSandboxArg(plan.Command, "--use-legacy-landlock") {
			t.Fatalf("linux command should not combine legacy landlock with managed proxy routing: %#v", plan.Command)
		}
	}
}

func TestBuildCommandRunPlanSandboxStateLegacyLandlockOverridesRequest(t *testing.T) {
	plan, err := BuildCommandRunPlan(&CommandRunRequest{
		// camelCase is the authoritative wire spelling (Rust codex_mcp::SandboxState).
		SandboxStateJSON:  fmt.Sprintf(`{"permissionProfile":{"type":"disabled"},"sandboxCwd":%q}`, t.TempDir()),
		UseLegacyLandlock: true,
		Command:           []string{"go", "version"},
	})
	if err != nil {
		t.Fatalf("BuildCommandRunPlan() error = %v", err)
	}
	if plan.UseLegacyLandlock {
		t.Fatalf("UseLegacyLandlock = true, want sandbox state default false")
	}
}

func TestBuildCommandRunPlanSkipsSandboxStateReadableRootWithExistingEffectiveAccess(t *testing.T) {
	cwd := t.TempDir()
	stateData, err := json.Marshal(map[string]any{
		"permission_profile": map[string]any{
			"type": "managed",
			"file_system": map[string]any{
				"type": "restricted",
				"entries": []any{
					map[string]any{
						"path": map[string]any{
							"type": "special",
							"value": map[string]any{
								"kind": "project_roots",
							},
						},
						"access": string(FileSystemAccessRead),
					},
				},
			},
			"network": string(NetworkRestricted),
		},
		"sandbox_cwd": cwd,
	})
	if err != nil {
		t.Fatalf("Marshal sandbox state error = %v", err)
	}
	plan, err := BuildCommandRunPlan(&CommandRunRequest{
		SandboxStateJSON:     string(stateData),
		SandboxReadableRoots: []string{cwd},
		Command:              []string{"go", "version"},
	})
	if err != nil {
		t.Fatalf("BuildCommandRunPlan() error = %v", err)
	}
	if count := permissionProfilePathEntryCount(t, plan.PermissionProfileJSON, cleanRunPath(cwd)); count != 0 {
		t.Fatalf("readable root already covered by project_roots was appended %d time(s): %s", count, plan.PermissionProfileJSON)
	}
}

func permissionProfilePathAccess(t *testing.T, raw string, path string) string {
	t.Helper()
	var wire struct {
		FileSystem struct {
			Entries []struct {
				Path struct {
					Type string `json:"type"`
					Path string `json:"path"`
				} `json:"path"`
				Access string `json:"access"`
			} `json:"entries"`
		} `json:"file_system"`
	}
	if err := json.Unmarshal([]byte(raw), &wire); err != nil {
		t.Fatalf("Unmarshal permission profile JSON error = %v", err)
	}
	for _, entry := range wire.FileSystem.Entries {
		if entry.Path.Type == "path" && entry.Path.Path == path {
			return entry.Access
		}
	}
	t.Fatalf("path %q not found in permission profile JSON %s", path, raw)
	return ""
}

func permissionProfilePathEntryCount(t *testing.T, raw string, path string) int {
	t.Helper()
	var wire struct {
		FileSystem struct {
			Entries []struct {
				Path struct {
					Type string `json:"type"`
					Path string `json:"path"`
				} `json:"path"`
			} `json:"entries"`
		} `json:"file_system"`
	}
	if err := json.Unmarshal([]byte(raw), &wire); err != nil {
		t.Fatalf("Unmarshal permission profile JSON error = %v", err)
	}
	count := 0
	for _, entry := range wire.FileSystem.Entries {
		if entry.Path.Type == "path" && cleanRunPath(entry.Path.Path) == path {
			count++
		}
	}
	return count
}

func TestBuildCommandRunPlanRejectsDisabledSandboxStateNetworkOverride(t *testing.T) {
	_, err := BuildCommandRunPlan(&CommandRunRequest{
		// camelCase is the authoritative wire spelling (Rust codex_mcp::SandboxState).
		SandboxStateJSON:      fmt.Sprintf(`{"permissionProfile":{"type":"disabled"},"sandboxCwd":%q}`, t.TempDir()),
		SandboxDisableNetwork: true,
		Command:               []string{"go", "version"},
	})
	if !errors.Is(err, ErrInvalidSandboxRunRequest) || !strings.Contains(err.Error(), "cannot be applied to a disabled permission profile") {
		t.Fatalf("BuildCommandRunPlan() error = %v", err)
	}
}

func TestResolvePermissionProfileAliases(t *testing.T) {
	for _, id := range []string{"danger-full-access", ":danger-full-access", "full-access"} {
		profile, normalized, err := ResolvePermissionProfile(id)
		if err != nil {
			t.Fatalf("ResolvePermissionProfile(%q) error = %v", id, err)
		}
		if normalized != id || profile == nil || !profile.Disabled {
			t.Fatalf("ResolvePermissionProfile(%q) = %+v %q", id, profile, normalized)
		}
	}
}

func TestLinuxSandboxHelperReportsPlatformState(t *testing.T) {
	var stderr strings.Builder
	code := RunLinuxSandboxHelper(nil, nil, &stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	message := stderr.String()
	if runtime.GOOS == "linux" {
		if !strings.Contains(message, "No command specified") && !strings.Contains(message, "no command specified") {
			t.Fatalf("stderr = %q", message)
		}
		return
	}
	if !strings.Contains(message, "only supported on Linux") {
		t.Fatalf("stderr = %q", message)
	}
}

func containsSandboxArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

// managedNetworkArgWindow reports whether args carries the exact
// `--managed-network <json>` window the helper CLI expects.
func managedNetworkArgWindow(args []string, context string) bool {
	for i := 0; i+2 <= len(args); i++ {
		if args[i] == "--managed-network" && args[i+1] == context {
			return true
		}
	}
	return false
}

// TestBuildCommandRunPlanForwardsManagedNetworkContext pins the L-4 plumbing:
// a managed-network context reaches the Linux helper argv, and an absent
// context leaves the argv byte-identical to the legacy builder.
func TestBuildCommandRunPlanForwardsManagedNetworkContext(t *testing.T) {
	context := `{"loopbackPorts":[3128],"allowLocalBinding":false,"allowUnixSockets":[],"dangerouslyAllowAllUnixSockets":true}`
	profile := WorkspaceWritePermissionProfile()
	cwd := t.TempDir()
	legacy, err := BuildCommandRunPlan(&CommandRunRequest{
		ResolvedPermissionProfile:   &profile,
		ResolvedPermissionProfileID: "dev",
		UseLegacyLandlock:           true,
		AllowNetworkForProxy:        true,
		Command:                     []string{"go", "version"},
		CWD:                         cwd,
	})
	if err != nil {
		t.Fatalf("BuildCommandRunPlan() error = %v", err)
	}
	plan, err := BuildCommandRunPlan(&CommandRunRequest{
		ResolvedPermissionProfile:   &profile,
		ResolvedPermissionProfileID: "dev",
		UseLegacyLandlock:           true,
		AllowNetworkForProxy:        false,
		ManagedNetworkJSON:          context,
		Command:                     []string{"go", "version"},
		CWD:                         cwd,
	})
	if err != nil {
		t.Fatalf("BuildCommandRunPlan() error = %v", err)
	}
	if plan.ManagedNetworkJSON != context {
		t.Fatalf("ManagedNetworkJSON = %q, want %q", plan.ManagedNetworkJSON, context)
	}
	if runtime.GOOS != "linux" {
		return
	}
	// A context alone is proxy-mode evidence, exactly like the Rust helper
	// (`allow_network_for_proxy = managed_network.is_some()`).
	if !containsSandboxArg(plan.Command, "--allow-network-for-proxy") {
		t.Fatalf("linux command missing managed proxy flag: %#v", plan.Command)
	}
	if !managedNetworkArgWindow(plan.Command, context) {
		t.Fatalf("linux command missing managed network context: %#v", plan.Command)
	}
	// The legacy backend must stay out of the managed proxy path.
	if containsSandboxArg(plan.Command, "--use-legacy-landlock") {
		t.Fatalf("linux command should not combine legacy landlock with managed proxy routing: %#v", plan.Command)
	}
	// No context => no --managed-network, and the legacy argvs still agree.
	if managedNetworkArgWindow(legacy.Command, context) {
		t.Fatalf("legacy plan unexpectedly carried a managed network context: %#v", legacy.Command)
	}
	if got := legacy.ManagedNetworkJSON; got != "" {
		t.Fatalf("ManagedNetworkJSON = %q, want empty", got)
	}
}

// TestCreateLinuxSandboxCommandArgsManagedNetworkEmptyIsUnchanged pins the
// zero-change requirement on the exported Linux builder itself.
func TestCreateLinuxSandboxCommandArgsManagedNetworkEmptyIsUnchanged(t *testing.T) {
	profileJSON := RuntimePermissionProfileJSONForTest(t)
	cwd := t.TempDir()
	legacy, err := CreateLinuxSandboxCommandArgsForPermissionProfileJSONWithSandboxExe("/usr/bin/helper", []string{"echo", "hi"}, cwd, profileJSON, cwd, true, false)
	if err != nil {
		t.Fatalf("legacy builder error = %v", err)
	}
	same, err := CreateLinuxSandboxCommandArgsForPermissionProfileJSONWithSandboxExeAndManagedNetwork("/usr/bin/helper", []string{"echo", "hi"}, cwd, profileJSON, cwd, true, false, "")
	if err != nil {
		t.Fatalf("managed-network builder error = %v", err)
	}
	if fmt.Sprint(legacy) != fmt.Sprint(same) {
		t.Fatalf("argv changed without a managed network context:\nlegacy=%#v\nnew=%#v", legacy, same)
	}
	context := `{"dangerouslyAllowAllUnixSockets":true}`
	granted, err := CreateLinuxSandboxCommandArgsForPermissionProfileJSONWithSandboxExeAndManagedNetwork("/usr/bin/helper", []string{"echo", "hi"}, cwd, profileJSON, cwd, true, true, context)
	if err != nil {
		t.Fatalf("managed-network builder error = %v", err)
	}
	if !managedNetworkArgWindow(granted, context) {
		t.Fatalf("argv missing the managed network context: %#v", granted)
	}
	if !containsSandboxArg(granted, "--allow-network-for-proxy") {
		t.Fatalf("argv missing the managed proxy flag: %#v", granted)
	}
}

// RuntimePermissionProfileJSONForTest returns a runtime permission profile JSON
// for argv-shape tests.
func RuntimePermissionProfileJSONForTest(t *testing.T) string {
	t.Helper()
	profileJSON, err := RuntimePermissionProfileJSON(WorkspaceWritePermissionProfile())
	if err != nil {
		t.Fatalf("RuntimePermissionProfileJSON() error = %v", err)
	}
	return profileJSON
}
