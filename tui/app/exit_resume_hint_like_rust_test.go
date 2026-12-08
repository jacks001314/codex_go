package app

import (
	"os"
	"path/filepath"
	"testing"
)

// Rust #66316: after an embedded shutdown a parent-owned sub-agent has to be
// reopened through its root session, so the exit hint must name the root and its
// latest name instead of the sub-agent the user was viewing.
func TestExitResumeTargetPrefersRootSessionForParentOwnedSubAgentLikeRust(t *testing.T) {
	rootName := "my-thread"
	renamedRoot := "renamed-root"
	parentOwned := map[string]bool{"child-1": true, "root-1": false}
	isParentOwned := func(threadID string) bool { return parentOwned[threadID] }
	rollout := func(t *testing.T, name string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		return path
	}

	t.Run("direct_child_hint_keeps_displayed_thread", func(t *testing.T) {
		displayedRollout := rollout(t, "child.jsonl")
		threadID, hint := ExitResumeTarget(ExitResumeInput{
			DisplayedThreadID:    "child-1",
			DisplayedThreadName:  &rootName,
			DisplayedRolloutPath: displayedRollout,
			PrimaryThreadID:      "root-1",
			ParentOwned:          isParentOwned,
		})
		if threadID != "child-1" {
			t.Fatalf("thread id = %q, want child-1", threadID)
		}
		if hint == nil || hint.ThreadID != "child-1" {
			t.Fatalf("hint = %#v, want the displayed thread", hint)
		}
		if hint.ThreadName == nil || *hint.ThreadName != rootName {
			t.Fatalf("hint name = %v, want %q", hint.ThreadName, rootName)
		}
	})

	t.Run("embedded_parent_owned_uses_renamed_root", func(t *testing.T) {
		rootRollout := rollout(t, "root.jsonl")
		childRollout := rollout(t, "child.jsonl")
		threadID, hint := ExitResumeTarget(ExitResumeInput{
			Embedded:             true,
			DisplayedThreadID:    "child-1",
			DisplayedThreadName:  &rootName,
			DisplayedRolloutPath: childRollout,
			PrimaryThreadID:      "root-1",
			StoreSession: &ExitSessionSnapshot{
				ThreadID:    "root-1",
				ThreadName:  &renamedRoot,
				RolloutPath: rootRollout,
			},
			PrimarySessionConfigured: &ExitSessionSnapshot{
				ThreadID:    "root-1",
				ThreadName:  &rootName,
				RolloutPath: rootRollout,
			},
			ParentOwned: isParentOwned,
		})
		if threadID != "root-1" {
			t.Fatalf("thread id = %q, want root-1", threadID)
		}
		if hint == nil || hint.ThreadID != "root-1" {
			t.Fatalf("hint = %#v, want the root session", hint)
		}
		if hint.ThreadName == nil || *hint.ThreadName != renamedRoot {
			t.Fatalf("hint name = %v, want the store's latest name %q", hint.ThreadName, renamedRoot)
		}
	})

	t.Run("embedded_parent_owned_without_root_session_omits_hint", func(t *testing.T) {
		childRollout := rollout(t, "child.jsonl")
		threadID, hint := ExitResumeTarget(ExitResumeInput{
			Embedded:             true,
			DisplayedThreadID:    "child-1",
			DisplayedThreadName:  &rootName,
			DisplayedRolloutPath: childRollout,
			PrimaryThreadID:      "root-1",
			// A directly resumed V2 child: the only known session is itself
			// parent-owned, so there is no root to resume.
			PrimarySessionConfigured: &ExitSessionSnapshot{
				ThreadID:    "child-1",
				ThreadName:  &rootName,
				RolloutPath: childRollout,
			},
			ParentOwned: isParentOwned,
		})
		if threadID != "root-1" {
			t.Fatalf("thread id = %q, want root-1", threadID)
		}
		if hint != nil {
			t.Fatalf("hint = %#v, want none", hint)
		}
	})
}

// The hint also needs a persisted rollout: Rust's `rollout_path_is_resumable`
// rejects a missing, empty, or non-file path.
func TestExitResumeTargetRequiresPersistedRolloutLikeRust(t *testing.T) {
	name := "thread"
	cases := map[string]func(t *testing.T) string{
		"missing": func(t *testing.T) string { return filepath.Join(t.TempDir(), "absent.jsonl") },
		"empty": func(t *testing.T) string {
			path := filepath.Join(t.TempDir(), "empty.jsonl")
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			return path
		},
		"directory": func(t *testing.T) string { return t.TempDir() },
	}
	for caseName, rolloutPath := range cases {
		t.Run(caseName, func(t *testing.T) {
			threadID, hint := ExitResumeTarget(ExitResumeInput{
				DisplayedThreadID:    "thread-1",
				DisplayedThreadName:  &name,
				DisplayedRolloutPath: rolloutPath(t),
				ParentOwned:          func(string) bool { return false },
			})
			if threadID != "thread-1" {
				t.Fatalf("thread id = %q, want thread-1", threadID)
			}
			if hint != nil {
				t.Fatalf("hint = %#v, want none", hint)
			}
		})
	}
}
