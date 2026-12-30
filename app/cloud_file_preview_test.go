package app

import (
	"errors"
	"strings"
	"testing"

	"codex_go/protocol"
	codextea "codex_go/tui/tea"
)

// Rust #70212 cloud_preview_tests: links use the original computer and most
// specific workspace root, and reject paths outside that workspace.
func TestResolveCloudPathUsesOriginalComputerAndSpecificRootLikeRust(t *testing.T) {
	cwd := "/workspace/project"
	environment := &protocol.MessageFileEnvironment{
		EnvironmentID:  "vm_A",
		CWD:            &cwd,
		WorkspaceRoots: []string{"/workspace", "/workspace/docs", "/other"},
	}
	resolved, err := resolveCloudPath("../docs/review guide.md", environment)
	if err != nil {
		t.Fatalf("resolveCloudPath() error = %v", err)
	}
	if resolved.URI != "file:///workspace/docs/review%20guide.md" || resolved.Root.RootURI != "file:///workspace/docs" {
		t.Fatalf("resolved = %#v root=%#v", resolved, resolved.Root)
	}
	for _, target := range []string{"../../private", "/workspace-other/file", "/workspace", "//host/share"} {
		if _, err := resolveCloudPath(target, environment); err == nil {
			t.Fatalf("target %q was accepted", target)
		}
	}
	environment.CWD = nil
	if _, err := resolveCloudPath("../docs/review guide.md", environment); err == nil {
		t.Fatal("relative link unexpectedly resolved without cwd")
	}
	absolute, err := resolveCloudPath("/workspace/docs/review guide.md", environment)
	if err != nil || absolute.URI != "file:///workspace/docs/review%20guide.md" {
		t.Fatalf("absolute without cwd = %#v, %v", absolute, err)
	}
	environment.WorkspaceRoots = []string{"/"}
	if _, err := resolveCloudPath("/workspace/docs/review guide.md", environment); err == nil {
		t.Fatal("root workspace / was accepted")
	}
	environment.WorkspaceRoots = nil
	if _, err := resolveCloudPath("/workspace/docs/review guide.md", environment); err == nil {
		t.Fatal("missing workspace roots accepted a Cloud path")
	}
	if _, err := resolveCloudPath("/workspace/a.md", nil); err == nil || !strings.Contains(err.Error(), "Cloud computer") {
		t.Fatalf("missing environment error = %v", err)
	}
}

func TestCloudSidebarDocumentHostReadsBoundedSnapshotAndPreservesErrors(t *testing.T) {
	cwd := "/workspace"
	environment := &protocol.MessageFileEnvironment{EnvironmentID: "vm_A", CWD: &cwd, WorkspaceRoots: []string{"/workspace"}}
	host := &sidebarDocumentHost{read: func(request codextea.SidebarDocumentRequest) *sidebarDocument {
		document := newSidebarDocument(request.SourceThreadID, request.Path, request.Link, request.Location)
		if request.FileEnvironment == nil {
			document.loaded("", errors.New("This link does not identify a Cloud computer."))
			return document
		}
		resolved, _ := resolveCloudPath(request.Path, request.FileEnvironment)
		document.path = resolved.URI
		document.cloudRoot = resolved.Root
		document.loadedBytes([]byte("# Guide\n"))
		return document
	}}
	view := host.open(codextea.SidebarDocumentRequest{SourceThreadID: "t", Path: "/workspace/guide.md", Link: -1, FileEnvironment: environment})
	if view.Err != "" || view.Path != "file:///workspace/guide.md" || !strings.Contains(view.CloudRoot, "vm_A") {
		t.Fatalf("view = %#v", view)
	}
	failed := host.open(codextea.SidebarDocumentRequest{SourceThreadID: "t", Path: "/workspace/guide.md", Link: -1})
	if !strings.Contains(failed.Err, "Cloud computer") {
		t.Fatalf("missing environment view = %#v", failed)
	}
}
