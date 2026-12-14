package tea

import (
	"strings"
	"testing"

	codextui "codex_go/tui"
)

// sideContextHintModel builds a saved side chat. The side workspace feature is
// off, so Ctrl+C stops and leaves instead of archiving (Rust #67979).
func sideContextHintModel(t *testing.T, ownedScreen bool, storage SideChatStorage) *Model {
	t.Helper()
	state := codextui.NewState(&codextui.Options{Model: "gpt-5"})
	model := NewModel(state, Options{Width: 100, Height: 24})
	model.ownedScreen = ownedScreen
	model.featureSettings = map[string]bool{sideWorkspaceFeatureKey: false}
	model.activeSide = &activeSideConversation{
		ParentThreadID: "thread-parent",
		SideThreadID:   "thread-side",
		Storage:        storage,
		ShowingSide:    true,
		ParentStatus:   "idle",
	}
	return model
}

// Rust #67979: a saved side chat rendered into scrollback labels Ctrl+C as
// "stop & leave" and drops the " thread" suffix.
func TestSavedInlineSideChatAdvertisesStopAndLeaveLikeRust(t *testing.T) {
	model := sideContextHintModel(t, false, SideChatStorageAttached)
	label := model.sideContextLabel()
	if !strings.Contains(label, "from main \u00b7") || strings.Contains(label, "from main thread") {
		t.Fatalf("inline saved side label = %q, want the shortened parent label", label)
	}
	if !strings.HasSuffix(label, " to stop & leave") {
		t.Fatalf("inline saved side label = %q, want the stop & leave action", label)
	}
	if visible := model.visibleSideContextLabel(); visible != label {
		t.Fatalf("visible label with an empty composer = %q, want %q", visible, label)
	}

	// A draft goes to Ctrl+C instead, so the stop hint hides but the cycle hint stays.
	typeText(t, model, "draft")
	visible := model.visibleSideContextLabel()
	if strings.Contains(visible, " to stop & leave") {
		t.Fatalf("visible label with a draft = %q, want the stop hint hidden", visible)
	}
	if !strings.HasSuffix(visible, " to switch") {
		t.Fatalf("visible label with a draft = %q, want the cycle hint kept", visible)
	}
}

// Rust #67979: popups and footer overrides own the keys, so both hints hide.
func TestSavedInlineSideChatHidesHintsWhileFooterIsOwnedLikeRust(t *testing.T) {
	model := sideContextHintModel(t, false, SideChatStorageAttached)
	model.footerHintOverride = "Archiving\u2026"
	visible := model.visibleSideContextLabel()
	if strings.Contains(visible, " to stop & leave") || strings.Contains(visible, " to switch") {
		t.Fatalf("visible label with a footer override = %q, want only the context", visible)
	}
	if !strings.Contains(visible, "from main") {
		t.Fatalf("visible label with a footer override = %q, want the context kept", visible)
	}
}

// The workspace-owned archive action still wins over stop & leave.
func TestSavedInlineSideChatKeepsArchiveWhenWorkspaceOwnsItLikeRust(t *testing.T) {
	model := sideContextHintModel(t, false, SideChatStorageAttached)
	model.featureSettings = map[string]bool{sideWorkspaceFeatureKey: true}
	if label := model.sideContextLabel(); !strings.HasSuffix(label, " to archive") {
		t.Fatalf("workspace side label = %q, want the archive action", label)
	}
}

// The alt screen keeps the closing label, and the legacy fork never advertises
// stop & leave because it is deleted rather than left.
func TestSideChatCloseLabelOutsideInlineSavedChatsLikeRust(t *testing.T) {
	owned := sideContextHintModel(t, true, SideChatStorageAttached)
	if label := owned.sideContextLabel(); !strings.Contains(label, "from main thread") || !strings.HasSuffix(label, " to close") {
		t.Fatalf("owned-screen saved side label = %q, want the closing label", label)
	}
	legacy := sideContextHintModel(t, false, SideChatStorage(0))
	if label := legacy.sideContextLabel(); !strings.HasSuffix(label, " to close") {
		t.Fatalf("legacy inline side label = %q, want the closing label", label)
	}
}
