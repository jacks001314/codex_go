package app

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestReadRemoteProjectTrustDisplaysGitRootCasingLikeRust mirrors Rust #64777
// (`config_update_tests.rs`): a case-folded Git-root trust key stays the key a
// decision is saved under, while the prompt displays the root with its original
// casing when it is the current directory.
func TestReadRemoteProjectTrustDisplaysGitRootCasingLikeRust(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("case folding of project trust keys is Windows-specific")
	}
	root := filepath.Join(t.TempDir(), "Project")
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}
	server := &trustRoutingServer{def: map[string]any{"projects": map[string]any{}}}
	client := newTrustRoutingClient(t, server)
	read, err := readRemoteProjectTrust(context.Background(), client, root, remoteTrustHostLocal)
	if err != nil {
		t.Fatalf("readRemoteProjectTrust() error = %v", err)
	}
	if read.TrustTarget != root {
		t.Fatalf("trust target = %q, want the Git root casing %q", read.TrustTarget, root)
	}
	if want := strings.ToLower(root); read.TrustKey != want {
		t.Fatalf("trust key = %q, want the folded key %q", read.TrustKey, want)
	}
}

// TestReadRemoteProjectTrustKeepsDistinctGitTargetLikeRust pins the other half
// of #64777: a trust target that is not the current directory keeps its own
// spelling in both the prompt and the saved decision.
func TestReadRemoteProjectTrustKeepsDistinctGitTargetLikeRust(t *testing.T) {
	repo := newTrustRepo(t)
	cwd := filepath.Join(repo, "src")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	server := &trustRoutingServer{def: map[string]any{"projects": map[string]any{}}}
	client := newTrustRoutingClient(t, server)
	read, err := readRemoteProjectTrust(context.Background(), client, cwd, remoteTrustHostLocal)
	if err != nil {
		t.Fatalf("readRemoteProjectTrust() error = %v", err)
	}
	want := repo
	if runtime.GOOS == "windows" {
		want = strings.ToLower(repo)
	}
	if read.TrustTarget != want {
		t.Fatalf("trust target = %q, want the repository root %q", read.TrustTarget, want)
	}
	if read.TrustTarget != read.TrustKey {
		t.Fatalf("distinct target changed: display %q key %q", read.TrustTarget, read.TrustKey)
	}
}
