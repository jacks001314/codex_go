package tea

import (
	"image/color"
	"testing"

	bubbletea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	codextui "codex_go/tui"
	tuiterm "codex_go/tui/tui"
)

// Rust parity: codex-rs/tui/tests/suite/live_palette_tests.rs and
// focus_palette.rs (#65221, #65238).

func livePaletteTestModel(t *testing.T, supported bool) *Model {
	t.Helper()
	previous := livePaletteSupported
	livePaletteSupported = func() bool { return supported }
	t.Cleanup(func() { livePaletteSupported = previous })
	t.Cleanup(codextui.SetDefaultTerminalColorsForTest(nil))
	model, _ := sparkleTestModel(t, "gpt-5", false, DefaultEffectsSettings())
	return model
}

func TestLivePaletteStartsWithStatusProbeLikeRust(t *testing.T) {
	model := livePaletteTestModel(t, true)
	if cmd := model.enableLivePaletteCmd(); cmd == nil {
		t.Fatal("supported terminal did not start a palette subscription")
	}
	if model.livePalettePhase() != tuiterm.PalettePhaseAwaitReset {
		t.Fatalf("phase = %v, want await_reset", model.livePalettePhase())
	}
	if model.livePalettePayload != tuiterm.PaletteStatusQuery {
		t.Fatalf("probe payload = %q", model.livePalettePayload)
	}
	// A second enable must not replace the subscription (Rust keeps one source).
	source := model.livePalette
	model.enableLivePaletteCmd()
	if model.livePalette != source {
		t.Fatal("second enable replaced the palette source")
	}
}

func TestLivePaletteUnsupportedTerminalStaysInactive(t *testing.T) {
	model := livePaletteTestModel(t, false)
	_, cmd := model.Update(bubbletea.WindowSizeMsg{Width: 80, Height: 24})
	if cmd != nil {
		t.Fatalf("unsupported terminal returned %T", cmd)
	}
	if model.livePalette != nil {
		t.Fatal("unsupported terminal created a subscription")
	}
}

func TestLivePaletteEnablesReportingAfterResetStatusLikeRust(t *testing.T) {
	model := livePaletteTestModel(t, true)
	model.enableLivePaletteCmd()
	model.Update(bubbletea.ModeReportMsg{Mode: ansi.DECMode(2031), Value: ansi.ModeReset})
	want := tuiterm.PaletteEnable + tuiterm.PaletteDefaultColorQuery + tuiterm.PaletteStatusQuery
	if model.livePalettePayload != want {
		t.Fatalf("enable payload = %q, want %q", model.livePalettePayload, want)
	}
	if model.livePalettePhase() != tuiterm.PalettePhaseListening {
		t.Fatalf("phase = %v, want listening", model.livePalettePhase())
	}
}

func TestLivePaletteInstallsReportedColorsLikeRust(t *testing.T) {
	model := livePaletteTestModel(t, true)
	model.enableLivePaletteCmd()
	model.Update(bubbletea.ModeReportMsg{Mode: ansi.DECMode(2031), Value: ansi.ModeReset})

	model.Update(bubbletea.ForegroundColorMsg{Color: color.RGBA{R: 238, G: 238, B: 238, A: 255}})
	model.Update(bubbletea.BackgroundColorMsg{Color: color.RGBA{R: 17, G: 17, B: 17, A: 255}})
	model.Update(bubbletea.ModeReportMsg{Mode: ansi.DECMode(2031), Value: ansi.ModeSet})

	background, known := codextui.DefaultTerminalBackground()
	if !known || background != (codextui.RGB{R: 17, G: 17, B: 17}) {
		t.Fatalf("background = %#v known=%v", background, known)
	}
	foreground, known := codextui.DefaultTerminalForeground()
	if !known || foreground != (codextui.RGB{R: 238, G: 238, B: 238}) {
		t.Fatalf("foreground = %#v known=%v", foreground, known)
	}
}

func TestLivePaletteRefreshesOnThemeChangeLikeRust(t *testing.T) {
	model := livePaletteTestModel(t, true)
	model.enableLivePaletteCmd()
	model.Update(bubbletea.ModeReportMsg{Mode: ansi.DECMode(2031), Value: ansi.ModeReset})

	model.Update(uv.DarkColorSchemeEvent{})
	want := tuiterm.PaletteDefaultColorQuery + tuiterm.PaletteStatusQuery
	if model.livePalettePayload != want {
		t.Fatalf("refresh payload = %q, want %q", model.livePalettePayload, want)
	}
}

func TestLivePaletteQueriesOnFocusRegainLikeRust(t *testing.T) {
	model := livePaletteTestModel(t, true)
	model.enableLivePaletteCmd()
	model.Update(bubbletea.ModeReportMsg{Mode: ansi.DECMode(2031), Value: ansi.ModeReset})

	model.Update(bubbletea.BlurMsg{})
	model.Update(bubbletea.FocusMsg{})
	want := tuiterm.PaletteDefaultColorQuery + tuiterm.PaletteStatusQuery
	if model.livePalettePayload != want {
		t.Fatalf("focus payload = %q, want %q", model.livePalettePayload, want)
	}
}

func TestLivePaletteReleasesBeforeEditorHandoffLikeRust(t *testing.T) {
	model := livePaletteTestModel(t, true)
	model.enableLivePaletteCmd()
	model.Update(bubbletea.ModeReportMsg{Mode: ansi.DECMode(2031), Value: ansi.ModeReset})

	cmd := model.livePaletteHandoffCmd()
	if cmd == nil {
		t.Fatal("handoff returned no sequence")
	}
	if model.livePalettePayload != tuiterm.PaletteDisable {
		t.Fatalf("handoff payload = %q, want disable", model.livePalettePayload)
	}
	if model.livePalettePhase() != tuiterm.PalettePhaseProbe {
		t.Fatalf("phase after handoff = %v, want probe", model.livePalettePhase())
	}
	// Returning from the editor rechecks ownership instead of assuming it.
	model.livePaletteProbeCmd()
	if model.livePalettePayload != tuiterm.PaletteStatusQuery {
		t.Fatalf("post-editor payload = %q, want status probe", model.livePalettePayload)
	}
}

func TestLivePaletteReleasesOnQuitLikeRust(t *testing.T) {
	model := livePaletteTestModel(t, true)
	model.enableLivePaletteCmd()
	model.Update(bubbletea.ModeReportMsg{Mode: ansi.DECMode(2031), Value: ansi.ModeReset})
	model.quitCmd()
	if model.livePalettePayload != tuiterm.PaletteDisable {
		t.Fatalf("quit payload = %q, want disable", model.livePalettePayload)
	}
}

func (m *Model) livePalettePhase() tuiterm.PalettePhase {
	if m == nil || m.livePalette == nil {
		return tuiterm.PalettePhaseIdle
	}
	return m.livePalette.Phase()
}
