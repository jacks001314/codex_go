package tea

import (
	"strings"
	"testing"

	codextui "codex_go/tui"
	"codex_go/utils"
)

func composerHintTestModel(t *testing.T, width int, show bool) *Model {
	t.Helper()
	model := NewModel(codextui.NewState(nil), Options{
		Width:        width,
		Height:       24,
		ShowTooltips: &show,
	})
	model.activityFollow = true
	return model
}

func composerGapTipText(t *testing.T, model *Model) string {
	t.Helper()
	view := utils.StripANSI(model.viewString())
	for _, line := range strings.Split(view, "\n") {
		if strings.Contains(line, "Tip: ") {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// containsNonComposerTip reports a startup or turn tip.
func containsNonComposerTip(view string) bool {
	for _, line := range strings.Split(view, "\n") {
		if !strings.Contains(line, "Tip: ") {
			continue
		}
		return true
	}
	return false
}

// TestComposerGapOmitsDiscoveryTipsLikeRust covers Rust app/composer_hints.rs:
// the owned gap has no generic rotating discovery hint.
func TestComposerGapOmitsDiscoveryTipsLikeRust(t *testing.T) {
	model := composerHintTestModel(t, 80, true)
	if got := composerGapTipText(t, model); got != "" {
		t.Fatalf("fresh composer-gap tip = %q, want none", got)
	}

	model.State.AddMessage(codextui.RoleUser, "one")
	if got := composerGapTipText(t, model); got != "" {
		t.Fatalf("post-prompt composer-gap tip = %q, want none", got)
	}
}

// TestComposerHintYieldRulesLikeRust keeps tips out of drafts, narrow screens,
// disabled settings, and active work.
func TestComposerHintYieldRulesLikeRust(t *testing.T) {
	narrow := composerHintTestModel(t, 32, true)
	if got := composerGapTipText(t, narrow); got != "" {
		t.Fatalf("narrow tip = %q, want none", got)
	}
	disabled := composerHintTestModel(t, 80, false)
	if got := composerGapTipText(t, disabled); got != "" {
		t.Fatalf("disabled tip = %q, want none", got)
	}
	draft := composerHintTestModel(t, 80, true)
	draft.setComposerPrompt("draft")
	if got := composerGapTipText(t, draft); got != "" {
		t.Fatalf("draft tip = %q, want none", got)
	}
	running := composerHintTestModel(t, 80, true)
	running.setStatus("running")
	if got := composerGapTipText(t, running); got != "" {
		t.Fatalf("running tip = %q, want none", got)
	}
	terminalTranscript := composerHintTestModel(t, 80, true)
	terminalTranscript.ownedScreen = false
	if got := composerGapTipText(t, terminalTranscript); got != "" {
		t.Fatalf("terminal transcript tip = %q, want none", got)
	}
}
