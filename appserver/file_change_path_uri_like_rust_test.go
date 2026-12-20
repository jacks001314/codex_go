package appserver

import (
	"encoding/json"
	"strings"
	"testing"

	"codex_go/applypatch"
	"codex_go/tool"
	"codex_go/utils"
)

// TestStreamedRenameUsesExecutorsPathConventionLikeRust mirrors Rust #69076
// event_mapping::streamed_rename_uses_the_executors_path_convention: a streamed
// patch preview resolves the changed path and the rename destination with the
// conventions of the executor's registered working directory.
func TestStreamedRenameUsesExecutorsPathConventionLikeRust(t *testing.T) {
	for _, tc := range []struct {
		cwd         string
		wantPathURI string
		wantMoveURI string
	}{
		{"file:///D:/repo", "env://build/D:/repo/old.txt", "env://build//server/share/new.txt"},
		{"file:///workspace", "env://build/workspace/old.txt", "env://build/server/share/new.txt"},
	} {
		t.Run(tc.cwd, func(t *testing.T) {
			cwdURI, err := utils.Parse(tc.cwd)
			if err != nil {
				t.Fatalf("Parse(%s) error = %v", tc.cwd, err)
			}
			environmentCwd := utils.NewRegisteredPath("build", cwdURI)
			action, err := applypatch.Parse("*** Begin Patch\n*** Update File: old.txt\n*** Move to: //server/share/new.txt\n@@\n-old\n+new\n*** End Patch")
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			changes := applyPatchActionFileChangeMapsForCWD(action, "", &environmentCwd)
			payload, err := json.Marshal(&FileChangePatchUpdatedNotification{
				ThreadID: "thread",
				TurnID:   "turn",
				ItemID:   "patch",
				Changes:  fileChangeMapsAny(changes),
			})
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			var decoded struct {
				Changes []struct {
					Path    string `json:"path"`
					PathURI string `json:"pathUri"`
					Kind    struct {
						Type        string `json:"type"`
						MovePathURI string `json:"movePathUri"`
					} `json:"kind"`
				} `json:"changes"`
			}
			if err := json.Unmarshal(payload, &decoded); err != nil {
				t.Fatalf("Unmarshal() error = %v", err)
			}
			if len(decoded.Changes) != 1 {
				t.Fatalf("changes = %s", payload)
			}
			change := decoded.Changes[0]
			if change.Path != "old.txt" || change.PathURI != tc.wantPathURI {
				t.Fatalf("path = %q uri = %q, want %q", change.Path, change.PathURI, tc.wantPathURI)
			}
			if change.Kind.Type != "update" || change.Kind.MovePathURI != tc.wantMoveURI {
				t.Fatalf("kind = %#v, want movePathUri %q", change.Kind, tc.wantMoveURI)
			}
		})
	}
}

// TestStreamedPatchLeavesDirectorySpellingsUnlinkedLikeRust mirrors Rust
// #69076: a directory spelling never becomes a link to a file.
func TestStreamedPatchLeavesDirectorySpellingsUnlinkedLikeRust(t *testing.T) {
	cwdURI, err := utils.Parse("file:///workspace")
	if err != nil {
		t.Fatal(err)
	}
	environmentCwd := utils.NewRegisteredPath("build", cwdURI)
	for _, path := range []string{"dir/"} {
		patch := "*** Begin Patch\n*** Update File: " + path + "\n@@\n-old\n+new\n*** End Patch"
		action, err := applypatch.Parse(patch)
		if err != nil {
			t.Fatalf("%s: Parse() error = %v", path, err)
		}
		changes := applyPatchActionFileChangeMapsForCWD(action, "", &environmentCwd)
		if len(changes) != 1 {
			t.Fatalf("%s: changes = %#v", path, changes)
		}
		if _, ok := changes[0]["pathUri"]; ok {
			t.Fatalf("%s: directory spelling should not become a link: %#v", path, changes[0])
		}
	}
}

// TestQualifyApplyPatchChangeMapsRejectsDirectorySpellingsLikeRust mirrors Rust
// #69076 RegisteredPath::resolve_uri: a path whose last segment is empty, `.`
// or `..` never becomes a file link.
func TestQualifyApplyPatchChangeMapsRejectsDirectorySpellingsLikeRust(t *testing.T) {
	cwdURI, err := utils.Parse("file:///workspace")
	if err != nil {
		t.Fatal(err)
	}
	environmentCwd := utils.NewRegisteredPath("build", cwdURI)
	for _, path := range []string{"dir/", ".", "..", "nested/."} {
		action := &applypatch.Action{Hunks: []applypatch.Change{{Path: path}}}
		changes := []map[string]any{{
			"path": path,
			"kind": map[string]any{"type": "update"},
			"diff": "",
		}}
		qualified := tool.QualifyApplyPatchChangeMaps(changes, action, &environmentCwd)
		if _, ok := qualified[0]["pathUri"]; ok {
			t.Fatalf("%s: directory spelling should not become a link: %#v", path, qualified[0])
		}
	}
	fileAction := &applypatch.Action{Hunks: []applypatch.Change{{Path: "src/main.go"}}}
	fileChanges := []map[string]any{{
		"path": "src/main.go",
		"kind": map[string]any{"type": "update"},
		"diff": "",
	}}
	qualified := tool.QualifyApplyPatchChangeMaps(fileChanges, fileAction, &environmentCwd)
	uri, ok := qualified[0]["pathUri"].(*utils.EnvironmentPathURI)
	if !ok || uri.String() != "env://build/workspace/src/main.go" {
		t.Fatalf("file pathUri = %#v", qualified[0]["pathUri"])
	}
}

// TestStreamedPatchKeepsFilenameAndDiffForUnsafeTargetsLikeRust mirrors Rust
// #69076: an unsafe target keeps its filename and diff without a link.
func TestStreamedPatchKeepsFilenameAndDiffForUnsafeTargetsLikeRust(t *testing.T) {
	cwdURI, err := utils.Parse("file:///C:/work")
	if err != nil {
		t.Fatal(err)
	}
	environmentCwd := utils.NewRegisteredPath("build", cwdURI)
	action, err := applypatch.Parse("*** Begin Patch\n*** Update File: log:notes\n@@\n-old\n+new\n*** End Patch")
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	changes := applyPatchActionFileChangeMapsForCWD(action, "", &environmentCwd)
	if len(changes) != 1 || changes[0]["path"] != "log:notes" || !strings.Contains(changes[0]["diff"].(string), "+new") {
		t.Fatalf("changes = %#v", changes)
	}
	if _, ok := changes[0]["pathUri"]; ok {
		t.Fatalf("unsafe target should stay unlinked: %#v", changes[0])
	}
}
