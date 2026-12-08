package windowssandbox

import (
	"os"
	"path/filepath"
	"testing"

	coresandbox "codex_go/sandbox"
)

type launchReadFixture struct {
	request         *SandboxSetupRequest
	readRoots       []string
	profile         string
	workspace       string
	extraRead       string
	implicitDefault string
}

// newLaunchReadFixture builds one sandbox request over a private profile, a
// working directory and an explicitly requested extra read root.
func newLaunchReadFixture(t *testing.T, overrides SetupRootOverrides) launchReadFixture {
	t.Helper()
	tmp := t.TempDir()
	fixture := launchReadFixture{
		profile:         filepath.Join(tmp, "profile"),
		workspace:       filepath.Join(tmp, "workspace"),
		extraRead:       filepath.Join(tmp, "extra"),
		implicitDefault: filepath.Join(tmp, "implicit-default"),
	}
	for _, path := range []string{
		filepath.Join(fixture.profile, "Documents"),
		filepath.Join(fixture.profile, "Downloads"),
		fixture.workspace,
		fixture.extraRead,
		fixture.implicitDefault,
	} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s) error = %v", path, err)
		}
	}
	t.Setenv("USERPROFILE", fixture.profile)
	permissionProfile := coresandbox.ReadOnlyPermissionProfile()
	permissions, err := ResolvePermissions(&permissionProfile, nil)
	if err != nil {
		t.Fatalf("ResolvePermissions() error = %v", err)
	}
	fixture.request = &SandboxSetupRequest{Permissions: permissions, CommandCWD: fixture.workspace}
	readRoots, _ := BuildPayloadRoots(fixture.request, overrides)
	fixture.readRoots = append(readRoots, fixture.implicitDefault)
	return fixture
}

// Rust #66296: launch setup grants the working directory, the explicitly
// requested read roots and the eligible subdirectories of a requested user
// profile, while implicit default roots stay with the background helper.
func TestPartitionLaunchReadRootsGrantsWhatTheLaunchNeedsLikeRust(t *testing.T) {
	overrides := SetupRootOverrides{ReadRootsSet: true}
	tmp := t.TempDir()
	_ = tmp
	fixture := newLaunchReadFixture(t, SetupRootOverrides{ReadRootsSet: false})
	overrides = SetupRootOverrides{
		ReadRoots:    []string{fixture.profile, fixture.extraRead},
		ReadRootsSet: true,
	}
	readRoots, _ := BuildPayloadRoots(fixture.request, overrides)
	readRoots = append(readRoots, fixture.implicitDefault)

	launch, deferred := PartitionLaunchReadRoots(fixture.request, overrides, readRoots)
	for _, want := range []string{
		filepath.Join(fixture.profile, "Documents"),
		filepath.Join(fixture.profile, "Downloads"),
		fixture.extraRead,
	} {
		if !containsCanonical(launch, want) {
			t.Fatalf("launch roots = %#v, want %s", launch, want)
		}
		if containsCanonical(deferred, want) {
			t.Fatalf("deferred roots = %#v, want %s granted at launch", deferred, want)
		}
	}
	if !containsCanonical(deferred, fixture.implicitDefault) {
		t.Fatalf("deferred roots = %#v, want the implicit default root deferred", deferred)
	}
	if containsCanonical(launch, fixture.implicitDefault) {
		t.Fatalf("launch roots = %#v, want the implicit default root left to the helper", launch)
	}

	// The working directory a command starts in is a launch read on its own.
	cwdLaunch, cwdDeferred := PartitionLaunchReadRoots(fixture.request, SetupRootOverrides{}, fixture.readRoots)
	if !containsCanonical(cwdLaunch, fixture.workspace) {
		t.Fatalf("launch roots = %#v, want the working directory", cwdLaunch)
	}
	if containsCanonical(cwdDeferred, fixture.workspace) {
		t.Fatalf("deferred roots = %#v, want the working directory granted at launch", cwdDeferred)
	}
}

// The partition runs after exclusion so a denied root is granted by neither
// path (Rust #66296 partitions the already filtered payload roots).
func TestPartitionLaunchReadRootsKeepsExcludedRootsOffBothListsLikeRust(t *testing.T) {
	fixture := newLaunchReadFixture(t, SetupRootOverrides{})
	documents := filepath.Join(fixture.profile, "Documents")
	overrides := SetupRootOverrides{
		ReadRoots:     []string{fixture.profile},
		ReadRootsSet:  true,
		DenyReadPaths: []string{documents},
	}
	readRoots, _ := BuildPayloadRoots(fixture.request, overrides)

	launch, deferred := PartitionLaunchReadRoots(fixture.request, overrides, readRoots)
	if containsCanonical(launch, documents) || containsCanonical(deferred, documents) {
		t.Fatalf("excluded root reached a grant list: launch=%#v deferred=%#v", launch, deferred)
	}
	if !containsCanonical(launch, filepath.Join(fixture.profile, "Downloads")) {
		t.Fatalf("launch roots = %#v, want the remaining profile subdirectories", launch)
	}
}
