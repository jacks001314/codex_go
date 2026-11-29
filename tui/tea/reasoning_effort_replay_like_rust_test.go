package tea

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"codex_go/appserver"
	codextui "codex_go/tui"
	chatwidget "codex_go/tui/chatwidget"
)

func reasoningEffortReplayModel(t *testing.T, animations bool, effortEffect bool) *Model {
	t.Helper()
	state := codextui.NewState(&codextui.Options{Model: "gpt-5.2", ReasoningEffort: "ultra"})
	state.SetThreadID("thread-effort")
	model := NewModel(state, Options{
		Width:             80,
		Height:            24,
		AnimationsEnabled: &animations,
		Effects: &EffectsSettings{
			Starfield: true,
			Shimmer:   true,
			Welcome:   true,
			Effort:    effortEffect,
			Progress:  true,
			Title:     true,
		},
		StatusLineItems: []string{"model-with-reasoning"},
	})
	return model
}

func applyReasoningEffortSettings(model *Model, effort string, replay chatwidget.ReplayKind) {
	model.applyThreadSettingsUpdated(ThreadSettingsUpdatedMsg{
		ThreadID: model.State.ThreadID,
		Replay:   replay,
		Settings: appserver.Settings{Model: "gpt-5.2", Effort: &effort},
	})
}

// Rust fd95d89146: a restored thread establishes each replayed effort as the
// composer's baseline. Historical high -> max -> ultra updates are therefore
// visible immediately, while a subsequent live ultra -> max update begins by
// retaining the outgoing Ultra footer.
func TestThreadSettingsReplayRestoresEffortWithoutAnimatingLikeRust(t *testing.T) {
	model := reasoningEffortReplayModel(t, true, true)
	now := time.Unix(100, 0)
	model.now = func() time.Time { return now }

	if got := model.composer.Prompt; got != "» " {
		t.Fatalf("initial ultra prompt = %q, want %q", got, "» ")
	}
	for _, effort := range []string{"high", "max", "ultra"} {
		applyReasoningEffortSettings(model, effort, chatwidget.ReplayThreadSnapshot)
		if model.reasoningEffortTransition != nil {
			t.Fatalf("replayed %s started a transition", effort)
		}
		if footer := ansi.Strip(model.renderStatusHeader()); !strings.Contains(footer, "gpt-5.2 "+effort) {
			t.Fatalf("replayed %s footer = %q", effort, footer)
		}
	}
	if got := model.composer.Prompt; got != "» " {
		t.Fatalf("replayed ultra prompt = %q, want %q", got, "» ")
	}

	applyReasoningEffortSettings(model, "max", chatwidget.ReplayNone)
	if got := model.State.EffectiveReasoningEffort(); got != "max" {
		t.Fatalf("live state effort = %q, want max", got)
	}
	if model.reasoningEffortTransition == nil {
		t.Fatal("live ultra -> max did not start a transition")
	}
	if got := model.composer.Prompt; got != "› " {
		t.Fatalf("live max prompt = %q, want %q", got, "› ")
	}
	if footer := ansi.Strip(model.renderStatusHeader()); !strings.Contains(footer, "gpt-5.2 ultra") {
		t.Fatalf("first live transition footer = %q, want outgoing ultra", footer)
	}
	model.renderStatusLineSection(model.renderStatusHeader())

	now = now.Add(reasoningEffortTransitionDuration + time.Millisecond)
	if footer := ansi.Strip(model.renderStatusHeader()); !strings.Contains(footer, "gpt-5.2 max") {
		t.Fatalf("completed transition footer = %q, want max", footer)
	}
	if model.reasoningEffortTransition != nil {
		t.Fatal("completed transition was not retired")
	}
}

func TestLiveReasoningEffortTransitionRespectsMotionPreferencesLikeRust(t *testing.T) {
	for _, test := range []struct {
		name       string
		animations bool
		effect     bool
	}{
		{name: "animations disabled", animations: false, effect: true},
		{name: "effort effect disabled", animations: true, effect: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			model := reasoningEffortReplayModel(t, test.animations, test.effect)
			applyReasoningEffortSettings(model, "max", chatwidget.ReplayNone)
			if model.reasoningEffortTransition != nil {
				t.Fatal("motion preference still started a transition")
			}
			if footer := ansi.Strip(model.renderStatusHeader()); !strings.Contains(footer, "gpt-5.2 max") {
				t.Fatalf("footer = %q, want immediate max", footer)
			}
		})
	}
}

func TestLocalReasoningEffortStateChangeStartsTransitionLikeRust(t *testing.T) {
	model := reasoningEffortReplayModel(t, true, true)
	// Seed the native line exactly as the first steady-state frame does.
	if footer := ansi.Strip(model.renderStatusHeader()); !strings.Contains(footer, "ultra") {
		t.Fatalf("initial footer = %q", footer)
	}
	model.State.ReasoningEffort = "max"
	if footer := ansi.Strip(model.renderStatusHeader()); !strings.Contains(footer, "ultra") {
		t.Fatalf("first local transition footer = %q, want outgoing ultra", footer)
	}
	if model.reasoningEffortTransition == nil {
		t.Fatal("local state update did not start a transition")
	}
	if got := model.composer.Prompt; got != "› " {
		t.Fatalf("local max prompt = %q, want %q", got, "› ")
	}
}

func TestReasoningEffortTransitionWaitsForPassiveFooterLikeRust(t *testing.T) {
	model := reasoningEffortReplayModel(t, true, true)
	now := time.Unix(200, 0)
	model.now = func() time.Time { return now }
	applyReasoningEffortSettings(model, "max", chatwidget.ReplayNone)
	model.modal = &modalState{}
	if footer := ansi.Strip(model.renderStatusHeader()); !strings.Contains(footer, "max") {
		t.Fatalf("hidden transition footer = %q, want current max", footer)
	}
	now = now.Add(10 * time.Second)
	model.modal = nil
	if footer := ansi.Strip(model.renderStatusHeader()); !strings.Contains(footer, "ultra") {
		t.Fatalf("first visible footer = %q, want outgoing ultra", footer)
	}
}
