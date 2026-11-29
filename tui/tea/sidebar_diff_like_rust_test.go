package tea

import (
	"strings"
	"testing"

	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
	"github.com/charmbracelet/x/ansi"
)

func TestSidebarDiffReusesReaderAndOnlyLatestResultWinsLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-a")
	state.AddHistoryLines([]string{"parent conversation"}, []string{"parent conversation"})
	model := NewModel(state, Options{
		Width:            120,
		Height:           16,
		SessionPickerCWD: `D:\repo`,
		FeatureSettings:  map[string]bool{sideWorkspaceFeatureKey: true},
		OnReadGitDiff: func(string, string) (string, bool, error) {
			return "", true, nil
		},
	})

	firstCmd := model.applyDiffCommand()
	if firstCmd == nil {
		t.Fatal("first /diff returned no command")
	}
	tabs := model.sidebarDocumentsFor("thread-a")
	if len(tabs) != 1 {
		t.Fatalf("diff tabs after dispatch = %d, want 1", len(tabs))
	}
	tab := tabs[0]
	if title := model.sidebarDocumentTitle(tab, 20); title != "Diff" {
		t.Fatalf("diff tab title = %q, want Diff", title)
	}
	if model.sidebarDocumentActiveTab() != tab || !model.sidebarChooserFocused {
		t.Fatalf("diff tab was not synchronously focused: active=%v focused=%t", model.sidebarDocumentActiveTab(), model.sidebarChooserFocused)
	}
	if split, ok := model.renderSideWorkspace(model.width, model.height); !ok || !strings.Contains(ansi.Strip(split), "parent conversation") {
		t.Fatalf("diff did not retain the parent conversation: ok=%t\n%s", ok, ansi.Strip(split))
	}

	first := firstCmd().(DiffResultMsg)
	first.Text = "diff --git a/app.go b/app.go\n\x1b[31m-old\x1b[m\n\x1b[32m+new\x1b[m\n"
	model.applyDiffResult(first)
	tab.Scroll = 1

	refreshCmd := model.applyDiffCommand()
	if refreshCmd == nil {
		t.Fatal("refresh /diff returned no command")
	}
	if got := model.sidebarDocumentsFor("thread-a"); len(got) != 1 || got[0] != tab {
		t.Fatalf("refresh replaced the diff tab: %#v", got)
	}
	if tab.Scroll != 1 {
		t.Fatalf("refresh scroll = %d, want 1", tab.Scroll)
	}
	refreshing := ansi.Strip(model.renderSidebarDocument(40, 12))
	for _, want := range []string{"+new", "Refreshing…"} {
		if !strings.Contains(refreshing, want) {
			t.Fatalf("refreshing diff missing %q:\n%s", want, refreshing)
		}
	}
	model.focusMainComposer()

	latest := refreshCmd().(DiffResultMsg)
	latest.Text = strings.Replace(first.Text, "+new", "+latest", 1)
	model.applyDiffResult(latest)
	model.applyDiffResult(first)
	updated := ansi.Strip(model.renderSidebarDocument(40, 12))
	if !strings.Contains(updated, "+latest") || strings.Contains(updated, "+new") {
		t.Fatalf("stale result replaced the latest diff:\n%s", updated)
	}
	if model.sidebarChooserFocused {
		t.Fatal("diff completion stole focus from the main composer")
	}

	pendingCmd := model.applyDiffCommand()
	pending := pendingCmd().(DiffResultMsg)
	model.closeSidebarDocumentTab(tab.ID)
	model.applyDiffResult(pending)
	if len(model.sidebarDocumentsFor("thread-a")) != 0 {
		t.Fatal("late diff result reopened a closed tab")
	}
}

func TestSidebarDiffFallsBackToPagerWhenSplitUnavailableLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-a")
	model := NewModel(state, Options{
		Width:            80,
		Height:           16,
		SessionPickerCWD: `D:\repo`,
		FeatureSettings:  map[string]bool{sideWorkspaceFeatureKey: true},
		OnReadGitDiff: func(string, string) (string, bool, error) {
			return "diff --git a/app.go b/app.go\n+fallback\n", true, nil
		},
	})

	cmd := model.applyDiffCommand()
	if len(model.sidebarDocumentsFor("thread-a")) != 0 {
		t.Fatal("narrow /diff opened a sidebar tab")
	}
	model.applyDiffResult(cmd().(DiffResultMsg))
	if model.overlay == nil || !strings.Contains(ansi.Strip(model.viewString()), "+fallback") {
		t.Fatalf("narrow /diff did not open the pager:\n%s", ansi.Strip(model.viewString()))
	}
}

func TestSidebarDiffEmptyPatchIsItalicLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-a")
	model := NewModel(state, Options{
		Width:            120,
		Height:           14,
		SessionPickerCWD: `D:\repo`,
		FeatureSettings:  map[string]bool{sideWorkspaceFeatureKey: true},
		OnReadGitDiff: func(string, string) (string, bool, error) {
			return "", true, nil
		},
	})
	cmd := model.applyDiffCommand()
	model.applyDiffResult(cmd().(DiffResultMsg))
	tab := model.sidebarDocumentActiveTab()
	if tab == nil || !strings.Contains(tab.diffLine(0), "\x1b[3mNo changes detected.\x1b[23m") {
		t.Fatalf("empty diff line = %q, want italic message", tab.diffLine(0))
	}
}

func TestSidebarDiffLargePatchLaysOutOnlyVisibleChunksLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-a")
	model := NewModel(state, Options{
		Width:            120,
		Height:           14,
		SessionPickerCWD: `D:\repo`,
		FeatureSettings:  map[string]bool{sideWorkspaceFeatureKey: true},
		OnReadGitDiff: func(string, string) (string, bool, error) {
			return "", true, nil
		},
	})

	cmd := model.applyDiffCommand()
	msg := cmd().(DiffResultMsg)
	msg.Text = strings.Repeat("+generated output\n", 66_000) + "+last hunk\n"
	model.applyDiffResult(msg)
	tab := model.sidebarDocumentActiveTab()
	if tab == nil || len(tab.diffChunks) < 500 || tab.diffLines != 66_001 {
		t.Fatalf("large diff chunks/lines = %d/%d", len(tab.diffChunks), tab.diffLines)
	}
	if tab.rendered || len(tab.renderLines) != 0 {
		t.Fatalf("large diff eagerly rendered all lines: rendered=%t lines=%d", tab.rendered, len(tab.renderLines))
	}
	tab.Scroll = model.sidebarDocumentMaxScroll(tab)
	wide := ansi.Strip(model.renderSidebarDocument(40, 12))
	if !strings.Contains(wide, "+last hunk") || len(tab.diffCache.lines) > sidebarDiffLinesPerChunk {
		t.Fatalf("large diff tail/cache invalid: cache=%d\n%s", len(tab.diffCache.lines), wide)
	}
	tab.Scroll = model.sidebarDocumentMaxScroll(tab)
	tab.DiffPinnedBottom = true
	if tab.rendered || len(tab.renderLines) != 0 {
		t.Fatalf("large diff render materialized offscreen tail: rendered=%t lines=%d", tab.rendered, len(tab.renderLines))
	}
	model.beginSidebarDocumentFind(tab)
	model.updateSidebarDocumentFindKey(tab, keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune("last hunk")})
	if match, ok := tab.Find.selected(); !ok || match != 66_000 {
		t.Fatalf("large diff find match = %d/%t, want 66000/true", match, ok)
	}
	if tab.rendered || len(tab.renderLines) != 0 {
		t.Fatalf("large diff find eagerly materialized rows: rendered=%t lines=%d", tab.rendered, len(tab.renderLines))
	}
	model.cancelSidebarDocumentFind(tab)

	refresh := model.applyDiffCommand()
	pending := ansi.Strip(model.renderSidebarDocument(32, 12))
	if !strings.Contains(pending, "+last hunk") || !strings.Contains(pending, "Refreshing…") {
		t.Fatalf("large diff refresh lost tail/state:\n%s", pending)
	}
	latest := refresh().(DiffResultMsg)
	latest.Text = msg.Text + "+refreshed hunk\n"
	model.applyDiffResult(latest)
	resized := ansi.Strip(model.renderSidebarDocument(32, 12))
	if !strings.Contains(resized, "+refreshed hunk") {
		t.Fatalf("large diff resize lost refreshed tail:\n%s", resized)
	}
}

func TestSidebarDiffIsNotWatchedAsAFileLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-a")
	loads := 0
	model := NewModel(state, Options{
		Width:            120,
		Height:           14,
		SessionPickerCWD: `D:\repo`,
		FeatureSettings:  map[string]bool{sideWorkspaceFeatureKey: true},
		OnReadGitDiff: func(string, string) (string, bool, error) {
			return "+patch\n", true, nil
		},
		OnSidebarDocument: func(SidebarDocumentRequest) SidebarDocumentView {
			loads++
			return SidebarDocumentView{}
		},
	})
	cmd := model.applyDiffCommand()
	model.applyDiffResult(cmd().(DiffResultMsg))
	if got := model.sidebarDocumentReloadChangedCmds(); len(got) != 0 || loads != 0 {
		t.Fatalf("diff tab entered file watch: cmds=%d loads=%d", len(got), loads)
	}
	if cmd := model.sidebarDocumentWatchCmd(); cmd != nil || model.sidebarDocumentWatchScheduled {
		t.Fatal("diff-only sidebar armed the file watch timer")
	}
}

func TestSidebarDiffCWDChangeDoesNotRetainForeignPatchLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-a")
	model := NewModel(state, Options{
		Width:            120,
		Height:           14,
		SessionPickerCWD: `D:\repo-a`,
		FeatureSettings:  map[string]bool{sideWorkspaceFeatureKey: true},
		OnReadGitDiff: func(string, string) (string, bool, error) {
			return "+repo-a secret\n", true, nil
		},
	})
	first := model.applyDiffCommand()
	model.applyDiffResult(first().(DiffResultMsg))
	tab := model.sidebarDocumentActiveTab()
	if tab == nil || !strings.Contains(ansi.Strip(model.renderSidebarDocument(40, 12)), "repo-a secret") {
		t.Fatal("first repository patch missing")
	}

	model.sessionCWD = `D:\repo-b`
	model.applyDiffCommand()
	opening := ansi.Strip(model.renderSidebarDocument(40, 12))
	if strings.Contains(opening, "repo-a secret") || !strings.Contains(opening, "Opening…") {
		t.Fatalf("cwd switch retained foreign patch:\n%s", opening)
	}
	if model.sidebarDocumentActiveTab() != tab {
		t.Fatal("cwd switch should reuse the Diff tab identity")
	}
}
