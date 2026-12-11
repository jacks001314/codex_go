package memories

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Rust #66686: a replacement ref can redirect a tree to its ancestor during the
// baseline walk, so the baseline repository is read with
// `core.useReplaceRefs=false` and the diff keeps comparing working files with
// the recorded baseline.
func TestWorkspaceDiffIgnoresReplacementRefsLikeRust(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not available")
	}
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "memories")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, MemoryFilename), []byte("original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PrepareWorkspace(ctx, root); err != nil {
		t.Fatal(err)
	}
	if err := ResetWorkspaceBaseline(ctx, root); err != nil {
		t.Fatal(err)
	}
	// Replacing the tree with a blob makes following the ref fail without
	// creating a cycle.
	replace := exec.Command("git", "replace", "-f", "HEAD^{tree}", "HEAD:"+MemoryFilename)
	replace.Dir = root
	if output, err := replace.CombinedOutput(); err != nil {
		t.Skipf("git replace is unavailable here: %v: %s", err, output)
	}

	diff, err := WorkspaceDiff(ctx, root)
	if err != nil {
		t.Fatalf("WorkspaceDiff with a replacement ref: %v", err)
	}
	if diff.HasChanges() {
		t.Fatalf("changes = %#v, want none for an unchanged workspace", diff.Changes)
	}

	if err := os.WriteFile(filepath.Join(root, MemoryFilename), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	diff, err = WorkspaceDiff(ctx, root)
	if err != nil {
		t.Fatalf("WorkspaceDiff after an edit: %v", err)
	}
	if len(diff.Changes) != 1 || diff.Changes[0].Path != MemoryFilename || diff.Changes[0].Status != GitBaselineModified {
		t.Fatalf("changes = %#v, want the modified memory file", diff.Changes)
	}
}
