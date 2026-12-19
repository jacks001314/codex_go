package tui

import (
	"runtime"
	"testing"

	"codex_go/shell"
)

// Rust parity: terminal_capabilities_tests.rs
// live_palette_requires_a_supported_direct_local_terminal (#65221).

func TestSupportsLivePaletteRequiresSupportedDirectLocalTerminal(t *testing.T) {
	term := "xterm-256color"
	tmux := &shell.Multiplexer{Name: shell.MultiplexerTmux}
	zellij := &shell.Multiplexer{Name: shell.MultiplexerZellij}
	cases := []struct {
		name        string
		terminal    shell.TerminalName
		multiplexer *shell.Multiplexer
		term        string
		ssh         bool
		expected    bool
	}{
		{name: "ghostty", terminal: shell.TerminalGhostty, term: term, expected: true},
		{name: "rex", terminal: shell.TerminalRex, term: term, expected: true},
		{name: "kitty", terminal: shell.TerminalKitty, term: term, expected: true},
		{name: "iterm2", terminal: shell.TerminalIterm2, term: term, expected: true},
		{name: "unknown", terminal: shell.TerminalUnknown, term: term},
		{name: "ssh", terminal: shell.TerminalGhostty, term: term, ssh: true},
		{name: "tmux", terminal: shell.TerminalGhostty, multiplexer: tmux, term: term},
		{name: "zellij", terminal: shell.TerminalGhostty, multiplexer: zellij, term: term},
		{name: "screen term", terminal: shell.TerminalGhostty, term: "screen-256color"},
		{name: "tmux term", terminal: shell.TerminalGhostty, term: "tmux-256color"},
		{name: "dumb term", terminal: shell.TerminalGhostty, term: "dumb"},
	}
	for _, testCase := range cases {
		env := map[string]string{"TERM": term}
		if testCase.term != "" {
			env["TERM"] = testCase.term
		}
		if testCase.ssh {
			env["SSH_CONNECTION"] = "10.0.0.1 1 10.0.0.2 2"
		}
		lookup := func(key string) (string, bool) {
			value, ok := env[key]
			return value, ok
		}
		info := &shell.TerminalInfo{Name: testCase.terminal, Multiplexer: testCase.multiplexer}
		if got := supportsLivePaletteFor(info, lookup, true); got != testCase.expected {
			t.Errorf("%s: supported = %v, want %v", testCase.name, got, testCase.expected)
		}
	}
}

func TestSupportsLivePaletteRequiresDirectStdoutAndScreenInactive(t *testing.T) {
	lookup := func(key string) (string, bool) {
		if key == "TERM" {
			return "xterm-kitty", true
		}
		return "", false
	}
	restore := SetLivePaletteStdoutForTest(false)
	if livePaletteDirectStdout(lookup) {
		restore()
		t.Fatal("redirected stdout counted as a direct terminal")
	}
	restore()
	restore = SetLivePaletteStdoutForTest(true)
	defer restore()
	if !livePaletteDirectStdout(lookup) {
		t.Fatal("direct terminal stdout was rejected")
	}
	screen := func(key string) (string, bool) {
		if key == "STY" {
			return "1234.pts-0.host", true
		}
		return lookup(key)
	}
	if livePaletteDirectStdout(screen) {
		t.Fatal("screen session counted as a direct terminal")
	}
}

func TestSupportsLivePaletteHonorsInjectedSession(t *testing.T) {
	restoreInfo := SetLivePaletteForTest(
		&shell.TerminalInfo{Name: shell.TerminalKitty},
		map[string]string{"TERM": "xterm-kitty"},
	)
	defer restoreInfo()
	restoreStdout := SetLivePaletteStdoutForTest(false)
	if SupportsLivePalette() {
		restoreStdout()
		t.Fatal("redirected stdout reported live palette support")
	}
	restoreStdout()
	// The platform gate still applies: Windows has no live color reporting even
	// when the session otherwise qualifies.
	if runtime.GOOS == "windows" && SupportsLivePalette() {
		t.Fatal("Windows reported live palette support")
	}
}

func TestSetDefaultTerminalColorsReportsChanges(t *testing.T) {
	restore := SetDefaultTerminalColorsForTest(nil)
	defer restore()

	herdrProgram := "herdr"
	herdr := &shell.TerminalInfo{Name: shell.TerminalUnknown, TermProgram: &herdrProgram}
	env := func(key string) (string, bool) {
		if key == "TERM" {
			return "xterm-256color", true
		}
		return "", false
	}
	if !supportsLivePaletteFor(herdr, env, true) {
		t.Fatal("direct Herdr pane did not enable live palette notifications")
	}
	mux := &shell.Multiplexer{Name: shell.MultiplexerTmux}
	if supportsLivePaletteFor(&shell.TerminalInfo{Name: shell.TerminalUnknown, TermProgram: &herdrProgram, Multiplexer: mux}, env, true) {
		t.Fatal("multiplexed Herdr pane enabled live palette notifications")
	}

	dark := DefaultColors{FG: RGBColor{R: 238, G: 238, B: 238}, BG: RGBColor{R: 17, G: 17, B: 17}}
	if !SetDefaultTerminalColors(&dark) {
		t.Fatal("first palette install was not a change")
	}
	light := DefaultColors{FG: RGBColor{R: 40, G: 40, B: 40}, BG: RGBColor{R: 250, G: 250, B: 250}}
	if SetDefaultTerminalColors(&dark) {
		t.Fatal("unchanged palette reported a change")
	}
	if !SetDefaultTerminalColors(&light) {
		t.Fatal("changed palette did not report a change")
	}
	if background, known := DefaultTerminalBackground(); !known || background != (RGB{R: 250, G: 250, B: 250}) {
		t.Fatalf("background = %#v known=%v", background, known)
	}
	if !SetDefaultTerminalColors(nil) {
		t.Fatal("clearing a known palette was not a change")
	}
	if _, known := DefaultTerminalBackground(); known {
		t.Fatal("cleared palette still reported known")
	}
	if SetDefaultTerminalColors(nil) {
		t.Fatal("clearing an unknown palette reported a change")
	}
}
