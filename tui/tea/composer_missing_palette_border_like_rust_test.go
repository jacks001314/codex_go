package tea

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"codex_go/appserver"
	codextui "codex_go/tui"
	chatwidget "codex_go/tui/chatwidget"
)

// Rust leaves the composer unstyled when the terminal palette is unavailable.
// Replaying thread settings must not add horizontal borders around the empty
// input block.
func TestThreadSettingsReplayKeepsBorderlessComposerWithoutPaletteLikeRust(t *testing.T) {
	restoreColors := codextui.SetDefaultTerminalColorsForTest(nil)
	defer restoreColors()
	restoreLevel := codextui.SetStdoutColorLevelForTest(codextui.ColorTrue)
	defer restoreLevel()

	model := reasoningEffortReplayModel(t, true, true)
	applyReasoningEffortSettings(model, "max", chatwidget.ReplayThreadSnapshot)
	effort := "ultra"
	model.applyThreadSettingsUpdated(ThreadSettingsUpdatedMsg{
		ThreadID: model.State.ThreadID,
		Replay:   chatwidget.ReplayThreadSnapshot,
		Settings: appserver.Settings{Model: "gpt-5.2", Effort: &effort},
	})

	rows := strings.Split(model.renderComposerRegion("» Ask Codex to do anything"), "\n")
	if len(rows) != 3 {
		t.Fatalf("composer rows = %d, want 3: %#v", len(rows), rows)
	}
	if got := strings.TrimSpace(ansi.Strip(rows[0])); got != "" {
		t.Fatalf("top composer padding = %q, want blank", got)
	}
	if got := strings.TrimSpace(ansi.Strip(rows[2])); got != "" {
		t.Fatalf("bottom composer padding = %q, want blank", got)
	}
	if got := ansi.Strip(rows[1]); !strings.Contains(got, "» Ask Codex to do anything") {
		t.Fatalf("composer row = %q, want prompt placeholder", got)
	}
	if strings.Contains(rows[1], "48;") {
		t.Fatalf("composer guessed a background without a terminal palette: %q", rows[1])
	}
}
