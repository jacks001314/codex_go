package tea

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"codex_go/appserver"
	codextui "codex_go/tui"
	chatwidget "codex_go/tui/chatwidget"
)

// Rust c6b00eacb9/9b6a7e3d0e: when the terminal palette is unavailable, the
// composer stays on the terminal's default background but gains gray top and
// bottom borders. Replaying thread settings must keep that surface intact.
func TestThreadSettingsReplayKeepsComposerBordersWithoutPaletteLikeRust(t *testing.T) {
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
	border := strings.Repeat("─", model.width)
	if ansi.Strip(rows[0]) != border || ansi.Strip(rows[2]) != border {
		t.Fatalf("composer borders = %#v, want %q above and below", rows, border)
	}
	if strings.Contains(rows[1], "48;") {
		t.Fatalf("composer guessed a background without a terminal palette: %q", rows[1])
	}
}
