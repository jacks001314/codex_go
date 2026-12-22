package runtimeutil

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestUpdateDisplayRootsKeepsFirstRootLikeRust pins Rust #61820
// `TurnDiffTracker::update_environment_display_roots`: a steer cannot change
// the root an already published relative path refers to, while a newly added
// environment re-renders the cached diff with its id prefix.
func TestUpdateDisplayRootsKeepsFirstRootLikeRust(t *testing.T) {
	firstRoot := t.TempDir()
	secondRoot := t.TempDir()
	path := filepath.Join(firstRoot, "file.txt")
	change := FileChange{Kind: ChangeUpdate, Path: path, OldContent: "one\n", NewContent: "two\n"}

	tracker := NewDiffTracker()
	tracker.UpdateDisplayRoots(map[string]string{"local": firstRoot})
	tracker.Track("local", []FileChange{change}, true)
	if diff := tracker.UnifiedDiff(); diff == nil || !strings.Contains(*diff, "a/file.txt") {
		t.Fatalf("first root diff = %v", diff)
	}

	// A later steer that reports a different root for the same environment must
	// not move the path that was already published.
	tracker.UpdateDisplayRoots(map[string]string{"local": secondRoot})
	tracker.Track("local", []FileChange{change}, true)
	if diff := tracker.UnifiedDiff(); diff == nil || !strings.Contains(*diff, "a/file.txt") {
		t.Fatalf("second root rewrote the published path: %v", diff)
	}

	// Adding an environment adds an id prefix to every header, so the cached
	// diff has to be rebuilt even before the next change arrives.
	tracker.UpdateDisplayRoots(map[string]string{"remote": secondRoot})
	diff := tracker.UnifiedDiff()
	if diff == nil || !strings.Contains(*diff, "a/local/file.txt") || !strings.Contains(*diff, "b/local/file.txt") {
		t.Fatalf("new environment did not refresh headers: %v", diff)
	}
}

// TestEnvironmentCountPrefixesFirstDiffLikeRust pins Rust #69666
// `TurnDiffTracker::update_environment_count`: the environment count, not the
// number of roots already known, decides when diff headers gain an environment
// id prefix, so a multi-environment turn prefixes its very first diff. The
// prefix is sticky: going back to one environment keeps it, and an invalidated
// tracker neither asks for roots nor prefixes anything.
func TestEnvironmentCountPrefixesFirstDiffLikeRust(t *testing.T) {
	root := t.TempDir()
	tracker := NewDiffTracker()
	tracker.UpdateEnvironmentCount(2)
	if !tracker.NeedsDisplayRoot("remote") {
		t.Fatalf("NeedsDisplayRoot(remote) = false on a fresh tracker")
	}
	tracker.UpdateDisplayRoots(map[string]string{"local": root})

	path := filepath.Join(root, "shared.txt")
	add := FileChange{Kind: ChangeAdd, Path: path, NewContent: "content\n"}
	tracker.Track("local", []FileChange{add}, true)
	diff := tracker.UnifiedDiff()
	if diff == nil || !strings.Contains(*diff, "diff --git a/local/shared.txt b/local/shared.txt") {
		t.Fatalf("first diff of a multi-environment turn = %v", diff)
	}

	// The prefix is remembered even when the resolved environment count drops
	// back to one.
	tracker.UpdateEnvironmentCount(1)
	if diff := tracker.UnifiedDiff(); diff == nil || !strings.Contains(*diff, "a/local/shared.txt") {
		t.Fatalf("prefix dropped with the environment count: %v", diff)
	}

	// A remote environment joins with its own root and is prefixed too.
	remoteRoot := t.TempDir()
	tracker.UpdateDisplayRoots(map[string]string{"remote": remoteRoot})
	tracker.Track("remote", []FileChange{{Kind: ChangeAdd, Path: filepath.Join(remoteRoot, "shared.txt"), NewContent: "content\n"}}, true)
	diff = tracker.UnifiedDiff()
	if diff == nil || !strings.Contains(*diff, "a/remote/shared.txt") || !strings.Contains(*diff, "a/local/shared.txt") {
		t.Fatalf("multi-environment diff = %v", diff)
	}

	// An invalidated tracker needs no root and reports no diff, no matter what
	// environment count it is told about.
	tracker.Invalidate()
	tracker.UpdateEnvironmentCount(2)
	if tracker.NeedsDisplayRoot("remote") {
		t.Fatalf("NeedDisplayRoot = true after invalidation")
	}
	tracker.Track("remote", []FileChange{{Kind: ChangeAdd, Path: filepath.Join(remoteRoot, "late.txt"), NewContent: "late\n"}}, true)
	if tracker.UnifiedDiff() != nil {
		t.Fatalf("invalidated tracker published a diff: %v", *tracker.UnifiedDiff())
	}
}
