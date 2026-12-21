package rollout

import (
	"encoding/json"
	"testing"
	"time"

	"codex_go/session"
)

func imagePathSessionItem() session.Item {
	now := time.Date(2026, 12, 20, 1, 2, 3, 0, time.UTC)
	return session.Item{
		ID:        "view-1",
		Type:      "imageView",
		CreatedAt: now,
		Data: map[string]any{
			"path":          "file:///workspace/chart.png",
			"environmentId": "build",
		},
		Metadata: map[string]any{"turnId": "turn-1"},
	}
}

// TestImageViewKeepsEnvironmentIDThroughCoreAndPublicLikeRust mirrors Rust
// #69103: ImageViewItem.environment_id survives the core rollout shape, and the
// public projection turns it into an environment-qualified pathUri while
// keeping the image visible.
func TestImageViewKeepsEnvironmentIDThroughCoreAndPublicLikeRust(t *testing.T) {
	item := imagePathSessionItem()
	core, turnID, err := CoreTurnItemJSONFromSessionItem(&item)
	if err != nil {
		t.Fatalf("CoreTurnItemJSONFromSessionItem() error = %v", err)
	}
	if turnID != "turn-1" {
		t.Fatalf("turnID = %q, want turn-1", turnID)
	}
	var coreItem struct {
		Type          string `json:"type"`
		Path          string `json:"path"`
		EnvironmentID string `json:"environment_id"`
	}
	if err := json.Unmarshal(core, &coreItem); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if coreItem.Type != "ImageView" || coreItem.EnvironmentID != "build" {
		t.Fatalf("core item = %+v, want ImageView with environment build", coreItem)
	}
	public, itemID, itemType, err := PublicThreadItemJSONFromCore(core)
	if err != nil {
		t.Fatalf("PublicThreadItemJSONFromCore() error = %v", err)
	}
	if itemID != "view-1" || itemType != "imageView" {
		t.Fatalf("public item = (%q, %q)", itemID, itemType)
	}
	var payload struct {
		Path    string  `json:"path"`
		PathURI *string `json:"pathUri"`
	}
	if err := json.Unmarshal(public, &payload); err != nil {
		t.Fatalf("Unmarshal(public) error = %v", err)
	}
	if payload.Path != "/workspace/chart.png" {
		t.Fatalf("public path = %q", payload.Path)
	}
	if payload.PathURI == nil || *payload.PathURI != "env://build/workspace/chart.png" {
		t.Fatalf("public pathUri = %v", payload.PathURI)
	}
}

// TestImageViewWithoutOwnerKeepsPlainPathLikeRust mirrors Rust #69103: an older
// view_image item with no recorded environment keeps its plain path and no link.
func TestImageViewWithoutOwnerKeepsPlainPathLikeRust(t *testing.T) {
	core := json.RawMessage(`{"type":"ImageView","id":"view-2","path":"file:///workspace/old.png"}`)
	public, _, _, err := PublicThreadItemJSONFromCore(core)
	if err != nil {
		t.Fatalf("PublicThreadItemJSONFromCore() error = %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(public, &payload); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if payload["path"] != "/workspace/old.png" {
		t.Fatalf("path = %#v", payload["path"])
	}
	if uri, present := payload["pathUri"]; present && uri != nil {
		t.Fatalf("pathUri = %#v, want null", uri)
	}
}

// TestSavedImagePathURISurvivesCoreAndPublicLikeRust mirrors Rust #69103: the
// completed image-generation item carries the environment-qualified URI and the
// display-only spelling through the rollout core shape and the public payload.
func TestSavedImagePathURISurvivesCoreAndPublicLikeRust(t *testing.T) {
	item := imagePathSessionItem()
	item.Type = "imageGeneration"
	item.Data = map[string]any{
		"status":           "completed",
		"revisedPrompt":    "draw a chart",
		"savedPath":        `C:\work\a.png`,
		"savedPathUri":     "env://build/C:/work/a.png",
		"savedPathDisplay": `C:\work\a.png`,
	}
	core, _, err := CoreTurnItemJSONFromSessionItem(&item)
	if err != nil {
		t.Fatalf("CoreTurnItemJSONFromSessionItem() error = %v", err)
	}
	var coreItem struct {
		Kind      string `json:"kind"`
		SavedPath string `json:"saved_path"`
		SavedURI  string `json:"saved_path_uri"`
		Display   string `json:"saved_path_display"`
	}
	if err := json.Unmarshal(core, &coreItem); err != nil {
		t.Fatalf("Unmarshal(core) error = %v", err)
	}
	if coreItem.SavedURI != "env://build/C:/work/a.png" || coreItem.Display != `C:\work\a.png` {
		t.Fatalf("core item = %+v", coreItem)
	}
	public, _, _, err := PublicThreadItemJSONFromCore(core)
	if err != nil {
		t.Fatalf("PublicThreadItemJSONFromCore() error = %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(public, &payload); err != nil {
		t.Fatalf("Unmarshal(public) error = %v", err)
	}
	if payload["savedPathUri"] != "env://build/C:/work/a.png" {
		t.Fatalf("savedPathUri = %#v", payload["savedPathUri"])
	}
	if payload["savedPathDisplay"] != `C:\work\a.png` {
		t.Fatalf("savedPathDisplay = %#v", payload["savedPathDisplay"])
	}
}
