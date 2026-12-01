package tea

import (
	"os"
	"path/filepath"
	"testing"

	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
)

// Rust #65034: the slash menu ranks commands within each match tier by recent
// dispatches, aggregates aliases, and stores the window separately from `$`
// picker history.

func TestSlashPopupRanksCommandsByRecentUsageLikeRust(t *testing.T) {
	model := onlineSlashModel(t, "/s")
	rows := model.slashPopup.Items
	if len(rows) < 2 {
		t.Fatalf("/s rows = %#v", rows)
	}
	before := rows[0].Name
	target := rows[len(rows)-1].Name
	if target == before {
		t.Fatalf("no distinct row to rank: %#v", rows)
	}
	model.commandUsage.record(target)
	model.commandUsage.record(target)
	model.refreshSlashPopup()
	if got := model.slashPopup.Items[0].Name; got != target {
		t.Fatalf("ranked first row = %q, want %q (was %q)", got, target, before)
	}
}

func TestSlashPopupAliasSharesUsageLikeRust(t *testing.T) {
	model := onlineSlashModel(t, "/q")
	if len(model.slashPopup.Items) == 0 || model.slashPopup.Items[0].Name != "quit" {
		t.Fatalf("prefix /q rows = %#v", model.slashPopup.Items)
	}
	model.commandUsage.record("exit")
	model.refreshSlashPopup()
	rows := model.slashPopup.Items
	if len(rows) != 1 || rows[0].Name != "quit" {
		t.Fatalf("/q after /exit dispatch = %#v, want the quit alias", rows)
	}
}

func TestSlashPopupRankedShutdownRequiresExplicitSelectionLikeRust(t *testing.T) {
	model := onlineSlashModel(t, "/")
	model.commandUsage.record("exit")
	model.commandUsage.record("exit")
	model.commandUsage.record("exit")
	model.refreshSlashPopup()
	if got := model.slashPopup.Items[0].Name; got != "exit" {
		t.Fatalf("ranked first row = %q, want exit", got)
	}
	if model.slashPopup.Selected != -1 {
		t.Fatalf("ranked shutdown command was preselected: %d", model.slashPopup.Selected)
	}
	draft := model.ComposerValue()
	_, cmd := model.Update(key(keymsg.KeyEnter))
	if cmd != nil {
		t.Fatal("Enter on an unselected ranked shutdown command dispatched")
	}
	if got := model.ComposerValue(); got != draft {
		t.Fatalf("Enter changed the draft to %q", got)
	}
	model.moveSlashPopupSelection(1)
	if got := model.selectedSlashPopupName(); got != "exit" {
		t.Fatalf("explicit navigation selected %q, want exit", got)
	}

	// A fully typed shutdown name remains directly selectable.
	full := onlineSlashModel(t, "/logout")
	if got := full.selectedSlashPopupName(); got != "logout" {
		t.Fatalf("full /logout selected %q", got)
	}
}

func TestSlashCommandUsagePersistsSeparatelyLikeRust(t *testing.T) {
	home := t.TempDir()
	usage := newSlashCommandUsage(home, "save-all")
	usage.record("model")
	usage.flush()
	if _, err := os.Stat(filepath.Join(home, "slash_command_usage.json")); err != nil {
		t.Fatalf("slash_command_usage.json missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "mention_usage.json")); !os.IsNotExist(err) {
		t.Fatalf("slash usage leaked into mention_usage.json (err=%v)", err)
	}
	reloaded := newSlashCommandUsage(home, "save-all")
	defer reloaded.flush()
	if got := reloaded.frequencies()["model"]; got != 1 {
		t.Fatalf("reloaded model frequency = %d, want 1", got)
	}
}

// TestSlashCommandUsageSkipsBareCdAndUnknownLikeRust mirrors Rust's dispatch
// points: bare /cd hands off to the inline argument dispatcher without counting,
// /cd with an argument counts, and an unrecognized slash input never dispatches.
func TestSlashCommandUsageSkipsBareCdAndUnknownLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-online")
	model := NewModel(state, Options{Width: 120, Height: 24})

	model.applyCommand(&codextui.CommandInvocation{Command: codextui.CommandCd, Name: "/cd"})
	if got := model.commandUsage.frequencies()["cd"]; got != 0 {
		t.Fatalf("bare /cd frequency = %d, want 0", got)
	}
	model.applyCommand(&codextui.CommandInvocation{Command: codextui.CommandUnknown, Name: "/nope"})
	if got := model.commandUsage.frequencies()["unknown"]; got != 0 {
		t.Fatalf("unrecognized command frequency = %d, want 0", got)
	}

	model.applyCommand(&codextui.CommandInvocation{Command: codextui.CommandCd, Args: t.TempDir(), Name: "/cd"})
	if got := model.commandUsage.frequencies()["cd"]; got != 1 {
		t.Fatalf("/cd with an argument frequency = %d, want 1", got)
	}
}
