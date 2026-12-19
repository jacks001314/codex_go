package tui

import (
	"os"
	"runtime"
	"strings"

	"codex_go/shell"
)

// Rust parity: codex-rs/tui/src/terminal_capabilities.rs (supports_live_palette,
// #65221) and codex-rs/tui/src/tui/palette_source.rs (#65238).

// Live palette reporting sequences. A status reply ends the preceding batch of
// OSC color replies, which is how the reader knows the batch is complete.
const (
	LivePaletteStatusQuery = "\x1b[?2031$p"
	LivePaletteEnable      = "\x1b[?2031h"
	LivePaletteDisable     = "\x1b[?2031l"
)

// LivePaletteColorQuery is Rust's terminal_palette::DEFAULT_COLOR_QUERY: the
// combined OSC 10 (foreground) and OSC 11 (background) query.
func LivePaletteColorQuery() string { return terminalColorProbeQuery }

// Seams for the identity-driven capability decision (Rust terminal_info()).
var (
	livePaletteTerminalInfo = shell.CurrentTerminalInfo
	livePaletteLookupEnv    = os.LookupEnv
	// livePaletteStdoutIsTerminal is injectable for tests.
	livePaletteStdoutIsTerminal = func() bool { return stdoutIsTerminal() }
)

// SupportsLivePalette mirrors terminal_capabilities::supports_live_palette: a
// direct local Kitty, Ghostty, Rex, iTerm2, or Herdr pane may subscribe to live
// terminal color reporting. Everything else keeps the startup-cached palette.
func SupportsLivePalette() (supported bool) {
	if runtime.GOOS == "windows" {
		return false
	}
	lookupEnv := livePaletteLookupEnv
	if lookupEnv == nil {
		return false
	}
	return supportsLivePaletteFor(livePaletteTerminalInfo(), lookupEnv, livePaletteDirectStdout(lookupEnv))
}

// livePaletteDirectStdout mirrors terminal_capabilities::direct_stdout: a screen
// session is an output hop, so it cannot report live palette changes.
func livePaletteDirectStdout(lookupEnv func(string) (string, bool)) bool {
	return livePaletteStdoutIsTerminal() && !livePaletteEnvPresent(lookupEnv, "STY")
}

// supportsLivePaletteFor is SupportsLivePalette with the terminal identity, the
// environment, and the direct-stdout decision injected.
func supportsLivePaletteFor(
	info *shell.TerminalInfo,
	lookupEnv func(string) (string, bool),
	directStdout bool,
) bool {
	if info == nil || !directStdout {
		return false
	}
	if livePaletteEnvPresent(lookupEnv, "SSH_TTY") || livePaletteEnvPresent(lookupEnv, "SSH_CONNECTION") {
		return false
	}
	if !isDirectTerminalInfo(info, lookupEnv) {
		return false
	}
	if info.Name == shell.TerminalKitty || info.Name == shell.TerminalGhostty ||
		info.Name == shell.TerminalRex || info.Name == shell.TerminalIterm2 {
		return true
	}
	return info.TermProgram != nil && strings.EqualFold(strings.TrimSpace(*info.TermProgram), "herdr")
}

// isDirectTerminalInfo mirrors terminal_capabilities::is_direct_terminal: a
// multiplexer or a screen/tmux/dumb TERM speaks for its attached clients.
func isDirectTerminalInfo(info *shell.TerminalInfo, lookupEnv func(string) (string, bool)) bool {
	if info == nil || info.Multiplexer != nil {
		return false
	}
	if lookupEnv == nil {
		return true
	}
	term, ok := lookupEnv("TERM")
	if !ok {
		return true
	}
	return term != "dumb" && !strings.HasPrefix(term, "screen") && !strings.HasPrefix(term, "tmux")
}

func livePaletteEnvPresent(lookupEnv func(string) (string, bool), key string) bool {
	if lookupEnv == nil {
		return false
	}
	_, ok := lookupEnv(key)
	return ok
}

// SetLivePaletteStdoutForTest pins the direct-stdout decision and returns a
// restore function.
func SetLivePaletteStdoutForTest(isTerminal bool) func() {
	previous := livePaletteStdoutIsTerminal
	livePaletteStdoutIsTerminal = func() bool { return isTerminal }
	return func() { livePaletteStdoutIsTerminal = previous }
}

func SetLivePaletteForTest(info *shell.TerminalInfo, env map[string]string) func() {
	previousInfo := livePaletteTerminalInfo
	previousEnv := livePaletteLookupEnv
	livePaletteTerminalInfo = func() *shell.TerminalInfo { return info }
	livePaletteLookupEnv = func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	}
	return func() {
		livePaletteTerminalInfo = previousInfo
		livePaletteLookupEnv = previousEnv
	}
}
