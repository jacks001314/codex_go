package tea

import (
	"image/color"

	bubbletea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	codextui "codex_go/tui"
	tuiterm "codex_go/tui/tui"
)

// Rust parity: codex-rs/tui/src/tui/palette_source.rs (#65221, #65238) and
// Tui::probe_default_colors_after_protected_startup.
//
// The TUI caches the terminal's default colors at startup. On a local Kitty,
// Ghostty, or Rex session the palette is refreshed through the same input stream
// as keyboard input: initially by asking whether live reporting (DECSET 2031) is
// already on, then by querying OSC 10/11 on theme changes and focus regain.

// modeLivePalette is DECSET 2031, the terminal's live color-reporting mode.
var modeLivePalette = ansi.DECMode(2031)

// isLivePaletteModeReport reports whether the mode report answers the live
// palette status query.
func isLivePaletteModeReport(mode ansi.Mode) bool {
	return mode != nil && mode.Mode() == int(modeLivePalette)
}

func init() {
	tuiterm.InstallPaletteColors = installLivePaletteColors
}

// installLivePaletteColors installs a live-reported palette into the cached
// defaults and reports whether it changed (Rust
// terminal_palette::set_default_colors).
func installLivePaletteColors(foreground *tuiterm.PaletteRGB, background tuiterm.PaletteRGB) bool {
	colors := codextui.DefaultColors{
		BG:                codextui.RGBColor{R: background.R, G: background.G, B: background.B},
		ForegroundMissing: foreground == nil,
	}
	if foreground != nil {
		colors.FG = codextui.RGBColor{R: foreground.R, G: foreground.G, B: foreground.B}
	}
	return codextui.SetDefaultTerminalColors(&colors)
}

// livePaletteSupported reports whether this session may subscribe to live color
// reporting (Rust terminal_capabilities::supports_live_palette). It is
// injectable so the model flow stays testable on hosts without a Unix terminal.
var livePaletteSupported = func() bool {
	// Rust also requires a DA1 reply before subscribing: without that barrier a
	// legacy Escape can be mistaken for the start of a delayed OSC reply.
	return codextui.SupportsLivePalette() && codextui.TerminalDA1Supported()
}

// enableLivePaletteCmd subscribes to live color reporting once the TUI owns the
// terminal. The first query is only a status probe; colors are refreshed after
// the reply says reporting is off.
func (m *Model) enableLivePaletteCmd() bubbletea.Cmd {
	if m == nil || m.livePalette != nil || !livePaletteSupported() {
		return nil
	}
	m.livePalette = tuiterm.NewPaletteSource(nil)
	return m.livePaletteQueryCmd()
}

// livePaletteQueryCmd emits the sequence the subscription currently needs.
func (m *Model) livePaletteQueryCmd() bubbletea.Cmd {
	if m == nil || m.livePalette == nil {
		return nil
	}
	var payload string
	m.livePalette.Send = func(parts string) error {
		payload += parts
		return nil
	}
	m.livePalette.Query()
	m.livePalette.Send = nil
	m.livePalettePayload = payload
	if payload == "" {
		return nil
	}
	return bubbletea.Raw(payload)
}

// livePaletteHandoffCmd releases the subscription before the terminal belongs to
// another program, so its reports cannot be interpreted as this screen's input.
func (m *Model) livePaletteHandoffCmd() bubbletea.Cmd {
	if m == nil || m.livePalette == nil {
		return nil
	}
	var payload string
	m.livePalette.Send = func(parts string) error {
		payload += parts
		return nil
	}
	// Go's input reader is Bubble Tea's, so replies still in flight are dropped
	// as color events instead of being drained here.
	_ = m.livePalette.Handoff(0)
	m.livePalette.Send = nil
	m.livePalettePayload = payload
	if payload == "" {
		return nil
	}
	return bubbletea.Raw(payload)
}

// livePaletteProbeCmd rechecks ownership when the terminal comes back.
func (m *Model) livePaletteProbeCmd() bubbletea.Cmd {
	if m == nil || m.livePalette == nil {
		return nil
	}
	if m.livePalette.Phase() != tuiterm.PalettePhaseProbe {
		m.livePalette.RequestRefresh()
	}
	return m.livePaletteQueryCmd()
}

// livePaletteSequence runs the release first, then the command that gives the
// terminal away.
func (m *Model) livePaletteSequence(next bubbletea.Cmd) bubbletea.Cmd {
	release := m.livePaletteHandoffCmd()
	switch {
	case release == nil:
		return next
	case next == nil:
		return release
	default:
		return bubbletea.Sequence(release, next)
	}
}

// applyLivePaletteModeReport handles the DECSET 2031 status reply.
func (m *Model) applyLivePaletteModeReport(value ansi.ModeSetting) bubbletea.Cmd {
	if m == nil || m.livePalette == nil {
		return nil
	}
	m.livePalette.Report(tuiterm.TerminalEvent{
		Kind:            tuiterm.TerminalEventColorSchemeReporting,
		ReportingStatus: livePaletteReportingStatus(value),
	})
	return m.livePaletteQueryCmd()
}

// livePaletteReportingStatus maps a DECRQM setting to Rust's status byte: 1 is
// "set", 2 is "reset", and anything unrecognized keeps the source idle.
func livePaletteReportingStatus(value ansi.ModeSetting) int {
	switch value {
	case ansi.ModeSet, ansi.ModePermanentlySet:
		return 1
	case ansi.ModeReset, ansi.ModePermanentlyReset:
		return 2
	default:
		return 0
	}
}

// applyLivePaletteColor records one OSC 10/11 reply. The redraw happens through
// this Update's normal render pass when the palette cache reports a change.
func (m *Model) applyLivePaletteColor(slot byte, rgb tuiterm.PaletteRGB) {
	if m == nil || m.livePalette == nil {
		return
	}
	m.livePalette.Report(tuiterm.TerminalEvent{
		Kind: tuiterm.TerminalEventColor,
		Slot: slot,
		RGB:  rgb,
	})
}

// livePaletteRGB converts a reported terminal color to its 8-bit components.
func livePaletteRGB(value color.Color) tuiterm.PaletteRGB {
	if value == nil {
		return tuiterm.PaletteRGB{}
	}
	red, green, blue, _ := value.RGBA()
	return tuiterm.PaletteRGB{R: uint8(red >> 8), G: uint8(green >> 8), B: uint8(blue >> 8)}
}

// requestLivePaletteRefresh queries the colors after a theme change or focus
// regain. An unowned subscription re-probes ownership instead.
func (m *Model) requestLivePaletteRefresh() bubbletea.Cmd {
	if m == nil || m.livePalette == nil {
		return nil
	}
	m.livePalette.Report(tuiterm.TerminalEvent{Kind: tuiterm.TerminalEventColorSchemeChanged})
	return m.livePaletteQueryCmd()
}

// isLivePaletteThemeEvent reports whether the event is the terminal's light/dark
// notification (Rust TerminalEvent::ColorSchemeChanged).
func isLivePaletteThemeEvent(message bubbletea.Msg) bool {
	switch message.(type) {
	case uv.LightColorSchemeEvent, uv.DarkColorSchemeEvent:
		return true
	default:
		return false
	}
}
