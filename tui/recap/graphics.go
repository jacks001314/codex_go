package recap

import (
	"os"
	"strings"

	"codex_go/shell"
)

// FullscreenGraphicsFor mirrors terminal_capabilities::fullscreen_graphics.
// A full-frame image uses an escape protocol only for a direct terminal; a
// multiplexer, redirected stdout, screen, or unknown terminal stays on cells.
func FullscreenGraphicsFor(info *shell.TerminalInfo, term string, directStdout bool) FullscreenGraphics {
	if !directStdout || info == nil || info.Multiplexer != nil {
		return FullscreenQuadrants
	}
	term = strings.ToLower(strings.TrimSpace(term))
	if term == "dumb" || strings.HasPrefix(term, "screen") || strings.HasPrefix(term, "tmux") {
		return FullscreenQuadrants
	}
	switch info.Name {
	case shell.TerminalIterm2:
		return FullscreenInline
	case shell.TerminalKitty, shell.TerminalGhostty, shell.TerminalRex:
		return FullscreenKitty
	case shell.TerminalAppleTerminal:
		return FullscreenQuadrantsWithDarkGaps
	default:
		return FullscreenQuadrants
	}
}

// DetectGraphics is the environment-only probe used by callers that do not
// have terminal metadata available. Runtime TUI wiring uses FullscreenGraphicsFor
// so a multiplexer or redirected stdout cannot negotiate full-frame escapes.
func DetectGraphics(getenv func(string) string) FullscreenGraphics {
	if strings.TrimSpace(getenv("TMUX")) != "" || strings.TrimSpace(getenv("TMUX_PANE")) != "" ||
		strings.TrimSpace(getenv("ZELLIJ")) != "" || strings.TrimSpace(getenv("ZELLIJ_SESSION_NAME")) != "" {
		return FullscreenQuadrants
	}
	term := strings.ToLower(strings.TrimSpace(getenv("TERM")))
	program := strings.ToLower(strings.TrimSpace(getenv("TERM_PROGRAM")))
	if program == "iterm.app" || strings.Contains(program, "iterm") {
		return FullscreenInline
	}
	if strings.Contains(term, "kitty") || strings.Contains(term, "ghostty") ||
		program == "kitty" || program == "ghostty" || program == "rex" {
		return FullscreenKitty
	}
	if program == "apple_terminal" || strings.Contains(program, "apple terminal") {
		return FullscreenQuadrantsWithDarkGaps
	}
	return FullscreenQuadrants
}

// CurrentGraphics asks the shell detector and the terminal-sized stdout about
// the launch environment. The TUI calls this once when opening a player.
func CurrentGraphics() FullscreenGraphics {
	return FullscreenGraphicsFor(shell.CurrentTerminalInfo(), os.Getenv("TERM"), stdoutIsTerminal())
}
