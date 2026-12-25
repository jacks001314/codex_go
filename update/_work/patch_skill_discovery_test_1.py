import pathlib

path = pathlib.Path("appserver/skill_discovery_bounds_like_rust_test.go")
path.write_text('''package appserver

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stallingSkillFileSystem wraps HostSkillFileSystem and stalls exactly the
// operations named in blocked, mirroring Rust #70175/#70337 RecordingFileSystem
// blocked_read_file / blocked_metadata / blocked_canonicalize.
type stallingSkillFileSystem struct {
	blockedRead      map[string]bool
	blockedStat      map[string]bool
	blockedCanonical map[string]bool
	blockedDir       map[string]bool
}

func newStallingSkillFileSystem() *stallingSkillFileSystem {
	return &stallingSkillFileSystem{
		blockedRead:      map[string]bool{},
		blockedStat:      map[string]bool{},
		blockedCanonical: map[string]bool{},
		blockedDir:       map[string]bool{},
	}
}

func (s *stallingSkillFileSystem) Key() string { return "stalling" }

func (s *stallingSkillFileSystem) ReadFile(path string) ([]byte, error) {
	if s.blockedRead[filepath.Clean(path)] {
		select {}
	}
	return os.ReadFile(path)
}

func (s *stallingSkillFileSystem) ReadDir(path string) ([]os.DirEntry, error) {
	if s.blockedDir[filepath.Clean(path)] {
		select {}
	}
	return os.ReadDir(path)
}

func (s *stallingSkillFileSystem) Stat(path string) (os.FileInfo, error) {
	if s.blockedStat[filepath.Clean(path)] {
		select {}
	}
	return os.Stat(path)
}

func (s *stallingSkillFileSystem) EvalSymlinks(path string) (string, error) {
	if s.blockedCanonical[filepath.Clean(path)] {
		select {}
	}
	return filepath.EvalSymlinks(path)
}

func (s *stallingSkillFileSystem) WatchSupported() bool { return false }

// shortenSkillDiscoveryTimeout keeps the stalled-operation tests fast.
func shortenSkillDiscoveryTimeout(t *testing.T) {
	t.Helper()
	previous := skillDiscoveryTimeout
	skillDiscoveryTimeout = 150 * time.Millisecond
	t.Cleanup(func() { skillDiscoveryTimeout = previous })
}

func writeDiscoverySkill(t *testing.T, dir string, name string, description string) string {
	t.Helper()
	skillDir := filepath.Join(dir, name)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", skillDir, err)
	}
	path := filepath.Join(skillDir, SkillFilename)
	body := "---\nname: " + name + "\ndescription: " + description + "\n---\nbody\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", path, err)
	}
	return path
}

// Rust #70175: a stalled SKILL.md read skips that skill with a reported error
// while the healthy sibling still loads.
func TestStalledSkillReadSkipsOnlyThatSkillLikeRust(t *testing.T) {
	shortenSkillDiscoveryTimeout(t)
	root := t.TempDir()
	stalled := writeDiscoverySkill(t, root, "stalled", "Stalled")
	healthy := writeDiscoverySkill(t, root, "healthy", "Healthy")

	access := newStallingSkillFileSystem()
	access.blockedRead[filepath.Clean(stalled)] = true

	entries, skillErrors, err := discover(SkillsRoot{Path: root, Scope: "user"}, access)
	if err != nil {
		t.Fatalf("discover() error = %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "healthy" {
		t.Fatalf("entries = %#v, want only the healthy skill", entries)
	}
	if len(skillErrors) != 1 || filepath.Clean(skillErrors[0].Path) != filepath.Clean(stalled) ||
		!strings.Contains(skillErrors[0].Message, "failed to read file: timed out") {
		t.Fatalf("skill errors = %#v, want a timed-out read error for the stalled skill", skillErrors)
	}
	if filepath.Clean(string(entries[0].Path)) != filepath.Clean(healthy) {
		t.Fatalf("healthy skill path = %q, want %q", entries[0].Path, healthy)
	}
}

// Rust #70175/#70337: a stalled metadata probe must not expose a skill whose
// policy never loaded.
func TestStalledMetadataProbeSkipsSkillLikeRust(t *testing.T) {
	shortenSkillDiscoveryTimeout(t)
	root := t.TempDir()
	skillPath := writeDiscoverySkill(t, root, "private", "Private")
	agentsDir := filepath.Join(filepath.Dir(skillPath), SkillMetadataDir)
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", agentsDir, err)
	}
	writeDiscoverySkill(t, root, "healthy", "Healthy")

	access := newStallingSkillFileSystem()
	access.blockedStat[filepath.Clean(filepath.Join(agentsDir, SkillMetadataFilename))] = true

	entries, skillErrors, err := discover(SkillsRoot{Path: root, Scope: "user"}, access)
	if err != nil {
		t.Fatalf("discover() error = %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "healthy" {
		t.Fatalf("entries = %#v, want only the healthy skill", entries)
	}
	if len(skillErrors) != 1 || !strings.Contains(skillErrors[0].Message, "timed out reading "+SkillMetadataFilename) {
		t.Fatalf("skill errors = %#v, want a metadata timeout error", skillErrors)
	}
}

// Rust #70175: a stalled metadata read must not expose a skill without its policy.
func TestStalledMetadataReadSkipsSkillLikeRust(t *testing.T) {
	shortenSkillDiscoveryTimeout(t)
	root := t.TempDir()
	skillPath := writeDiscoverySkill(t, root, "private", "Private")
	agentsDir := filepath.Join(filepath.Dir(skillPath), SkillMetadataDir)
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", agentsDir, err)
	}
	metadataPath := filepath.Join(agentsDir, SkillMetadataFilename)
	if err := os.WriteFile(metadataPath, []byte("policy:\\n  allow_implicit_invocation: false\\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(openai.yaml) error = %v", err)
	}

	access := newStallingSkillFileSystem()
	access.blockedRead[filepath.Clean(metadataPath)] = true

	entries, skillErrors, err := discover(SkillsRoot{Path: root, Scope: "user"}, access)
	if err != nil {
		t.Fatalf("discover() error = %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %#v, want the restricted skill skipped", entries)
	}
	if len(skillErrors) != 1 || !strings.Contains(skillErrors[0].Message, "timed out reading "+SkillMetadataFilename) {
		t.Fatalf("skill errors = %#v, want a metadata timeout error", skillErrors)
	}
}

// Rust #70175: a stalled root walk warns and skips the whole root.
func TestStalledRootWalkWarnsAndSkipsRootLikeRust(t *testing.T) {
	shortenSkillDiscoveryTimeout(t)
	root := t.TempDir()
	writeDiscoverySkill(t, root, "healthy", "Healthy")

	access := newStallingSkillFileSystem()
	access.blockedDir[filepath.Clean(root)] = true

	entries, skillErrors, err := discover(SkillsRoot{Path: root, Scope: "user"}, access)
	if err != nil {
		t.Fatalf("discover() error = %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %#v, want the stalled root skipped", entries)
	}
	if len(skillErrors) != 1 || !strings.Contains(skillErrors[0].Message, "failed to walk skills root") || !strings.Contains(skillErrors[0].Message, "timed out") {
		t.Fatalf("skill errors = %#v, want a walk timeout warning", skillErrors)
	}
}

// Rust #70337: a stalled root canonicalization skips the root with an error
// instead of scanning through an unresolved symlink.
func TestStalledRootCanonicalizationSkipsRootLikeRust(t *testing.T) {
	shortenSkillDiscoveryTimeout(t)
	root := t.TempDir()
	writeDiscoverySkill(t, root, "healthy", "Healthy")

	access := newStallingSkillFileSystem()
	access.blockedCanonical[filepath.Clean(root)] = true

	entries, skillErrors, outcome, err := discoverSkillRoot(SkillsRoot{Path: root, Scope: "user"}, access)
	if err != nil {
		t.Fatalf("discoverSkillRoot() error = %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %#v, want the root skipped", entries)
	}
	if !outcome.timedOut {
		t.Fatal("outcome.timedOut = false, want true")
	}
	if len(skillErrors) != 1 || skillErrors[0].Message != "timed out resolving skill root" {
		t.Fatalf("skill errors = %#v, want a root resolution timeout", skillErrors)
	}
	// The system root timeout must still be reported, unlike per-skill errors.
	if got := skillParseErrorInfo(root, "system", "x"); got != nil {
		t.Fatalf("skillParseErrorInfo(system) = %#v, want nil", got)
	}
}

// Rust #70337: a stalled per-skill canonicalization is a reported error, never
// a silent fallback to the unresolved path.
func TestStalledSkillCanonicalizationReportsErrorLikeRust(t *testing.T) {
	shortenSkillDiscoveryTimeout(t)
	root := t.TempDir()
	stalled := writeDiscoverySkill(t, root, "stalled", "Stalled")
	writeDiscoverySkill(t, root, "healthy", "Healthy")

	access := newStallingSkillFileSystem()
	access.blockedCanonical[filepath.Clean(stalled)] = true

	entries, skillErrors, err := discover(SkillsRoot{Path: root, Scope: "user"}, access)
	if err != nil {
		t.Fatalf("discover() error = %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "healthy" {
		t.Fatalf("entries = %#v, want only the healthy skill", entries)
	}
	if len(skillErrors) != 1 || !strings.Contains(skillErrors[0].Message, "timed out resolving skill path") {
		t.Fatalf("skill errors = %#v, want a path resolution timeout", skillErrors)
	}
}

// Rust #70337: a stalled plugin manifest lookup must not expose an unqualified
// skill; it resolves through the plugin root's manifest namespace.
func TestStalledPluginRootCanonicalizationSkipsRootLikeRust(t *testing.T) {
	shortenSkillDiscoveryTimeout(t)
	pluginRoot := t.TempDir()
	skillsRoot := filepath.Join(pluginRoot, "skills")
	writeDiscoverySkill(t, skillsRoot, "healthy", "Healthy")

	access := newStallingSkillFileSystem()
	access.blockedCanonical[filepath.Clean(pluginRoot)] = true

	entries, skillErrors, err := discover(SkillsRoot{Path: skillsRoot, Scope: "plugin", PluginID: "demo@test", PluginRoot: pluginRoot, AgentPlugin: true}, access)
	if err != nil {
		t.Fatalf("discover() error = %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %#v, want the agent plugin root skipped", entries)
	}
	if len(skillErrors) != 1 || skillErrors[0].Message != "timed out resolving skill root" {
		t.Fatalf("skill errors = %#v, want a plugin root timeout", skillErrors)
	}
}

// Rust #70337: bundled system skill opt-outs still apply when the system root
// timed out, even for a path opt-out naming the canonical spelling.
func TestBundledSkillOptOutSurvivesSystemRootTimeoutLikeRust(t *testing.T) {
	systemRoot := filepath.Join(t.TempDir(), ".system")
	relative := filepath.Join("review-agent", SkillFilename)
	legacyPath := filepath.Join(systemRoot, relative)
	canonicalPath := filepath.Join(t.TempDir(), "canonical", relative)

	hosted := SkillsListEntry{
		Name:           "review-agent:review-agent",
		Path:           LegacyAppPathString(canonicalPath),
		Scope:          "system",
		Enabled:        true,
		PluginID:       "review-agent@openai-curated-remote",
		RemotePluginID: reviewAgentHostedRemotePluginID,
	}

	t.Run("name opt-out", func(t *testing.T) {
		entries := dedupBundledAndHostedSkills(
			[]SkillsListEntry{hosted},
			[]ConfigEntry{{Name: "review-agent", Enabled: false}},
			systemRoot,
			true,
		)
		if len(entries) != 0 {
			t.Fatalf("entries = %#v, want the hosted copy suppressed", entries)
		}
	})

	t.Run("expected path opt-out", func(t *testing.T) {
		entries := dedupBundledAndHostedSkills(
			[]SkillsListEntry{hosted},
			[]ConfigEntry{{Path: legacyPath, Enabled: false}},
			systemRoot,
			true,
		)
		if len(entries) != 0 {
			t.Fatalf("entries = %#v, want the hosted copy suppressed", entries)
		}
	})

	t.Run("canonical path opt-out after timeout", func(t *testing.T) {
		entries := dedupBundledAndHostedSkills(
			[]SkillsListEntry{hosted},
			[]ConfigEntry{{Path: canonicalPath, Enabled: false}},
			systemRoot,
			true,
		)
		if len(entries) != 0 {
			t.Fatalf("entries = %#v, want the hosted copy suppressed", entries)
		}
	})

	t.Run("no opt-out keeps hosted copy", func(t *testing.T) {
		entries := dedupBundledAndHostedSkills([]SkillsListEntry{hosted}, nil, systemRoot, true)
		if len(entries) != 1 || entries[0].Name != "review-agent:review-agent" {
			t.Fatalf("entries = %#v, want the hosted copy kept", entries)
		}
	})
}

// Rust #70175: a timed-out system root still exposes the system root path and
// timeout flag on the listing so the merge can honor opt-outs.
func TestSkillsListReportsSystemRootTimeoutLikeRust(t *testing.T) {
	shortenSkillDiscoveryTimeout(t)
	systemRoot := filepath.Join(t.TempDir(), ".system")
	if err := os.MkdirAll(filepath.Join(systemRoot, "review-agent"), 0o755); err != nil {
		t.Fatalf("MkdirAll(systemRoot) error = %v", err)
	}
	writeDiscoverySkill(t, systemRoot, "review-agent", "Bundled")

	access := newStallingSkillFileSystem()
	access.blockedCanonical[filepath.Clean(systemRoot)] = true
	service := NewSkillsServiceWithOptions(&SkillsServiceOptions{
		RootSpecs:  []SkillsRoot{{Path: systemRoot, Scope: "system"}},
		FileSystem: access,
	})
	defer service.Close()

	response, err := service.List(&SkillsListParams{ForceReload: true})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if !response.SystemRootTimedOut {
		t.Fatalf("SystemRootTimedOut = false, want true (errors = %#v)", response.Errors)
	}
	if filepath.Clean(response.SystemRoot) != filepath.Clean(systemRoot) {
		t.Fatalf("SystemRoot = %q, want %q", response.SystemRoot, systemRoot)
	}
	if len(response.Errors) != 1 || response.Errors[0].Message != "timed out resolving skill root" {
		t.Fatalf("errors = %#v, want a root resolution timeout", response.Errors)
	}
}

// Rust #70175: a stalled unrelated sibling root does not block the rest of the listing.
func TestSkillsListStalledSkillDoesNotHideSiblingsLikeRust(t *testing.T) {
	shortenSkillDiscoveryTimeout(t)
	root := t.TempDir()
	stalled := writeDiscoverySkill(t, root, "stalled", "Stalled")
	writeDiscoverySkill(t, root, "healthy", "Healthy")

	access := newStallingSkillFileSystem()
	access.blockedRead[filepath.Clean(stalled)] = true
	service := NewSkillsServiceWithOptions(&SkillsServiceOptions{
		RootSpecs:  []SkillsRoot{{Path: root, Scope: "user"}},
		FileSystem: access,
	})
	defer service.Close()

	response, err := service.List(&SkillsListParams{ForceReload: true})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(response.Skills) != 1 || response.Skills[0].Name != "healthy" {
		t.Fatalf("skills = %#v, want the healthy skill", response.Skills)
	}
	if len(response.Errors) != 1 || !strings.Contains(response.Errors[0].Message, "timed out") {
		t.Fatalf("errors = %#v, want the stalled skill reported", response.Errors)
	}
}

// TestSkillConfigDisablesPathFollowsRuleOrderLikeRust pins the rule evaluation
// the bundled-skill fallback relies on: later rules win and path rules use the
// canonical path identity.
func TestSkillConfigDisablesPathFollowsRuleOrderLikeRust(t *testing.T) {
	path := filepath.Join(t.TempDir(), "review-agent", SkillFilename)
	if skillConfigDisablesPath(nil, "review-agent", path) {
		t.Fatal("no rules must not disable the skill")
	}
	disable := ConfigEntry{Path: path, Enabled: false}
	if !skillConfigDisablesPath([]ConfigEntry{disable}, "review-agent", path) {
		t.Fatal("a disabled path rule must disable the skill")
	}
	if skillConfigDisablesPath([]ConfigEntry{disable, {Path: path, Enabled: true}}, "review-agent", path) {
		t.Fatal("a later enabled path rule must re-enable the skill")
	}
	if !skillConfigDisablesPath([]ConfigEntry{{Name: "review-agent", Enabled: false}}, "review-agent", path) {
		t.Fatal("a disabled name rule must disable the skill")
	}
	if skillConfigDisablesPath([]ConfigEntry{{Name: "review-agent", Enabled: false}, {Name: "review-agent", Enabled: true}}, "review-agent", path) {
		t.Fatal("a later enabled name rule must re-enable the skill")
	}
	var err error
	_, err = discover(SkillsRoot{Path: filepath.Join(t.TempDir(), "missing")}, HostSkillFileSystem{})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("discover(missing) error = %v, want no error", err)
	}
}
''', encoding="utf-8", newline="\n")
print("test file written")
