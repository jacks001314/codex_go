package rollout

import (
	"encoding/json"
	"testing"

	"codex_go/session"
	"codex_go/utils"
)

// TestReconstructedFileChangeResolvesPathURIsFromRecordedCwdLikeRust mirrors
// Rust #69076 thread_history tests: a patch recorded with its environment
// working directory reconstructs environment-qualified file links.
func TestReconstructedFileChangeResolvesPathURIsFromRecordedCwdLikeRust(t *testing.T) {
	core := json.RawMessage(`{"type":"FileChange","id":"patch-call","changes":{"README.md":{"type":"add","content":"hello\n"}},"environment_cwd":{"environment_id":"build","path":"file:///work"},"status":"completed"}`)
	public, itemID, itemType, err := PublicThreadItemJSONFromCore(core)
	if err != nil {
		t.Fatalf("PublicThreadItemJSONFromCore() error = %v", err)
	}
	if itemID != "patch-call" || itemType != "fileChange" {
		t.Fatalf("item = (%q, %q)", itemID, itemType)
	}
	var item struct {
		Changes []struct {
			Path    string `json:"path"`
			PathURI string `json:"pathUri"`
			Kind    struct {
				Type string `json:"type"`
			} `json:"kind"`
		} `json:"changes"`
	}
	if err := json.Unmarshal(public, &item); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if len(item.Changes) != 1 {
		t.Fatalf("changes = %s", public)
	}
	if item.Changes[0].Path != "README.md" || item.Changes[0].PathURI != "env://build/work/README.md" {
		t.Fatalf("change = %#v", item.Changes[0])
	}
}

// TestReconstructedFileChangeWithoutCwdLeavesURIsUnsetLikeRust mirrors #69076:
// older records without environment_cwd keep their plain path and diff.
func TestReconstructedFileChangeWithoutCwdLeavesURIsUnsetLikeRust(t *testing.T) {
	core := json.RawMessage(`{"type":"FileChange","id":"patch-call","changes":{"README.md":{"type":"add","content":"hello\n"}},"status":"completed"}`)
	public, _, _, err := PublicThreadItemJSONFromCore(core)
	if err != nil {
		t.Fatalf("PublicThreadItemJSONFromCore() error = %v", err)
	}
	var item struct {
		Changes []map[string]any `json:"changes"`
	}
	if err := json.Unmarshal(public, &item); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if len(item.Changes) != 1 {
		t.Fatalf("changes = %s", public)
	}
	if uri, ok := item.Changes[0]["pathUri"]; ok && uri != nil {
		t.Fatalf("pathUri = %v, want unset", uri)
	}
}

// TestFileChangeSessionItemRoundTripKeepsEnvironmentCwdLikeRust mirrors Rust
// #69076: the registered working directory recorded on a live file-change item
// survives the rollout encoding and resolves rename destinations on replay.
func TestFileChangeSessionItemRoundTripKeepsEnvironmentCwdLikeRust(t *testing.T) {
	cwdURI, err := utils.Parse("file:///D:/repo")
	if err != nil {
		t.Fatal(err)
	}
	environmentCwd := utils.NewRegisteredPath("build", cwdURI)
	item := &session.Item{
		ID:   "patch-call",
		Type: "custom_tool_call",
		Name: "apply_patch",
		Data: map[string]any{
			"fileChange":     true,
			"status":         "completed",
			"environmentCwd": &environmentCwd,
			"changes": []map[string]any{{
				"path": "old.txt",
				"kind": map[string]any{"type": "update", "move_path": "//server/share/new.txt"},
				"diff": "@@\n-old\n+new\n",
			}},
		},
		Metadata: map[string]any{"turnId": "turn-1"},
	}
	core, _, err := CoreTurnItemJSONFromSessionItem(item)
	if err != nil {
		t.Fatalf("CoreTurnItemJSONFromSessionItem() error = %v", err)
	}
	var decoded struct {
		EnvironmentCwd *struct {
			EnvironmentID string `json:"environment_id"`
			Path          string `json:"path"`
		} `json:"environment_cwd"`
	}
	if err := json.Unmarshal(core, &decoded); err != nil {
		t.Fatalf("Unmarshal(core) error = %v", err)
	}
	if decoded.EnvironmentCwd == nil || decoded.EnvironmentCwd.EnvironmentID != "build" || decoded.EnvironmentCwd.Path != "file:///D:/repo" {
		t.Fatalf("core environment_cwd = %s", core)
	}
	public, _, _, err := PublicThreadItemJSONFromCore(core)
	if err != nil {
		t.Fatalf("PublicThreadItemJSONFromCore() error = %v", err)
	}
	var publicItem struct {
		Changes []struct {
			PathURI string `json:"pathUri"`
			Kind    struct {
				MovePathURI string `json:"movePathUri"`
			} `json:"kind"`
		} `json:"changes"`
	}
	if err := json.Unmarshal(public, &publicItem); err != nil {
		t.Fatalf("Unmarshal(public) error = %v", err)
	}
	if len(publicItem.Changes) != 1 || publicItem.Changes[0].PathURI != "env://build/D:/repo/old.txt" || publicItem.Changes[0].Kind.MovePathURI != "env://build//server/share/new.txt" {
		t.Fatalf("public changes = %s", public)
	}
}
