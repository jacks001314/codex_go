package tui

import (
	"sync"
	"sync/atomic"
	"time"
)

// terminalColorProbeTimeout mirrors Rust's DEFAULT_TIMEOUT for the OSC 10/11
// probe (#46855 raised the shared budget to 250 ms).
const terminalColorProbeTimeout = 250 * time.Millisecond

// defaultTerminalColorProbeTimeout resolves an unset budget to the shared Rust
// DEFAULT_TIMEOUT so every platform probe uses the same window (#46855).
func defaultTerminalColorProbeTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return terminalColorProbeTimeout
	}
	return timeout
}

// terminalColorProbeQuery is Rust's combined OSC 10 (foreground) and OSC 11
// (background) query, each terminated with ST.
const terminalColorProbeQuery = "\x1b]10;?\x1b\\\x1b]11;?\x1b\\"

// Rust parity: codex-rs/tui/src/terminal_palette.rs (#43921). The palette cache
// records the terminal's default foreground/background colors once. Rust fills
// it from the startup probe or, failing that, an OSC 10/11 query falling back
// to the native console palette. Go's TUI does not run the startup probe, so
// callers may supply the probe's DefaultColors; otherwise the first lookup
// queries the platform source (the Windows console color table) and reports the
// colors as unavailable when there is none (rendering falls back to dim text,
// matching Rust's unknown-palette branch).

var (
	terminalDefaultColorsMu        sync.Mutex
	terminalDefaultColorsAttempted bool
	terminalDefaultColorsValue     *DefaultColors
	// terminalAppOverSSH is -1 until the startup probe settles the identity,
	// 0 for every other terminal, and 1 for Apple Terminal over SSH.
	terminalAppOverSSH atomic.Int32
	// terminalAlternateScroll is -1 until the startup probe reports DEC private
	// mode 1007, 0 when the terminal starts with alternate scroll disabled, and
	// 1 when it starts enabled (Rust #61697).
	terminalAlternateScroll atomic.Int32
	// terminalProbedKittyGraphics is -1 when the probe did not run, 0 when the
	// terminal rejected the Kitty graphics query, and 1 when it accepted it
	// (Rust Tui::probed_kitty_graphics).
	terminalProbedKittyGraphics atomic.Int32
)

func init() {
	terminalAppOverSSH.Store(-1)
	terminalAlternateScroll.Store(-1)
	terminalProbedKittyGraphics.Store(-1)
}

// TerminalAppOverSSH reports whether the startup probe identified Apple
// Terminal over SSH. Unknown (the probe did not run or timed out) is false,
// matching Rust's `terminal_app_over_ssh.unwrap_or(false)`.
func TerminalAppOverSSH() bool {
	return terminalAppOverSSH.Load() == 1
}

// TerminalAppOverSSHKnown reports the identity and whether the startup probe
// settled it.
func TerminalAppOverSSHKnown() (bool, bool) {
	switch terminalAppOverSSH.Load() {
	case 0:
		return false, true
	case 1:
		return true, true
	default:
		return false, false
	}
}

// SetTerminalAppOverSSHFromStartupProbe records the startup probe's terminal
// identity decision. A nil value marks it unknown.
func SetTerminalAppOverSSHFromStartupProbe(value *bool) {
	if value == nil {
		terminalAppOverSSH.Store(-1)
		return
	}
	if *value {
		terminalAppOverSSH.Store(1)
		return
	}
	terminalAppOverSSH.Store(0)
}

// SetTerminalAppOverSSHForTest installs an identity for a test and returns a
// restore function.
func SetTerminalAppOverSSHForTest(value *bool) func() {
	previous := terminalAppOverSSH.Load()
	SetTerminalAppOverSSHFromStartupProbe(value)
	return func() { terminalAppOverSSH.Store(previous) }
}

// InitialAlternateScrollEnabled reports the DEC private mode 1007 state
// recorded by the startup probe. Unknown defaults to false, matching Rust's
// `alternate_scroll_enabled.unwrap_or(false)`.
func InitialAlternateScrollEnabled() bool {
	return terminalAlternateScroll.Load() == 1
}

// InitialAlternateScrollKnown reports whether the startup probe observed the
// terminal's alternate-scroll mode.
func InitialAlternateScrollKnown() (bool, bool) {
	switch terminalAlternateScroll.Load() {
	case 0:
		return false, true
	case 1:
		return true, true
	default:
		return false, false
	}
}

// SetAlternateScrollFromStartupProbe records the terminal's initial DEC private
// mode 1007 state. A nil value marks it unknown.
func SetAlternateScrollFromStartupProbe(value *bool) {
	if value == nil {
		terminalAlternateScroll.Store(-1)
		return
	}
	if *value {
		terminalAlternateScroll.Store(1)
		return
	}
	terminalAlternateScroll.Store(0)
}

// ProbedKittyGraphics reports the startup probe's Kitty graphics answer. Known
// true forces Kitty output for the session, known false disables image output,
// and unknown keeps the environment-based detection (Rust
// App::preview_image_protocol).
func ProbedKittyGraphics() (bool, bool) {
	switch terminalProbedKittyGraphics.Load() {
	case 0:
		return false, true
	case 1:
		return true, true
	default:
		return false, false
	}
}

// SetProbedKittyGraphics records the startup probe's Kitty graphics answer. A
// nil value marks it unknown.
func SetProbedKittyGraphics(value *bool) {
	if value == nil {
		terminalProbedKittyGraphics.Store(-1)
		return
	}
	if *value {
		terminalProbedKittyGraphics.Store(1)
		return
	}
	terminalProbedKittyGraphics.Store(0)
}

// SetProbedKittyGraphicsForTest installs an answer and returns a restore
// function.
func SetProbedKittyGraphicsForTest(value *bool) func() {
	previous := terminalProbedKittyGraphics.Load()
	SetProbedKittyGraphics(value)
	return func() { terminalProbedKittyGraphics.Store(previous) }
}

// SetInitialAlternateScrollForTest installs an initial scroll mode and returns
// a restore function.
func SetInitialAlternateScrollForTest(value *bool) func() {
	previous := terminalAlternateScroll.Load()
	SetAlternateScrollFromStartupProbe(value)
	return func() { terminalAlternateScroll.Store(previous) }
}

// DefaultTerminalColors reports the terminal's default foreground/background
// colors, querying the platform source once when the cache is unset (Rust
// terminal_palette::default_colors).
func DefaultTerminalColors() (DefaultColors, bool) {
	return defaultTerminalColors()
}

// ProbeTerminalDefaultColors queries the terminal's OSC 10/11 default colors and
// installs them into the palette cache (Rust terminal_probe::default_colors plus
// set_default_colors_from_startup_probe). It must run before the TUI's input loop
// starts; hosts without a probe report false.
func ProbeTerminalDefaultColors(timeout time.Duration) bool {
	_, _, ok := ProbeTerminalStartup(timeout)
	return ok
}

// ProbeTerminalStartup queries the terminal's startup state and returns the
// default colors plus the input that was not a probe reply. Callers replay the
// leftover input into the TUI's input stream, mirroring Rust's
// `terminal_probe::startup` and `startup_replay_input`.
func ProbeTerminalStartup(timeout time.Duration) (DefaultColors, []byte, bool) {
	result := ProbeTerminalStartupWithReplies(timeout)
	return result.Colors, result.Leftover, result.OK
}

// ColorReplyWindow is Rust's two-second budget, measured from the color query,
// for a reply whose leading Escape already reached the live input reader
// (#65159).
const ColorReplyWindow = 2 * time.Second

// ColorReplyDeadline is the instant a color reply window opened at queriedAt
// closes.
func ColorReplyDeadline(queriedAt time.Time) time.Time {
	return queriedAt.Add(ColorReplyWindow)
}

// TerminalStartupProbeResult is the startup probe outcome: the default colors,
// the input to replay, and the color replies the query still owes (#65159).
type TerminalStartupProbeResult struct {
	Colors   DefaultColors
	Leftover []byte
	OK       bool
	// PendingReplies lists the OSC 10/11 replies that did not complete inside
	// the probe window.
	PendingReplies PendingColorReplies
	// RepliesCloseAt is when the reply window opened at the query closes.
	RepliesCloseAt time.Time
}

// ProbeTerminalStartupWithReplies is ProbeTerminalStartup plus the outstanding
// color replies and their deadline. Hosts pass both to the replaying input
// reader so a delayed reply cannot be read as a key press.
func ProbeTerminalStartupWithReplies(timeout time.Duration) TerminalStartupProbeResult {
	queriedAt := time.Now()
	colors, leftover, ok := probePlatformTerminalDefaultColors(timeout)
	result := TerminalStartupProbeResult{
		Leftover:       leftover,
		OK:             ok,
		PendingReplies: ParsePendingColorReplies(leftover),
		RepliesCloseAt: ColorReplyDeadline(queriedAt),
	}
	if !ok {
		return result
	}
	SetDefaultColorsFromStartupProbe(&colors)
	result.Colors = colors
	return result
}

// defaultTerminalColors reports the cached terminal default colors. Like Rust's
// palette cache, the first lookup records the result so a later probe result is
// only observed when it is installed through SetDefaultColorsFromStartupProbe
// or the test seam.
func defaultTerminalColors() (DefaultColors, bool) {
	terminalDefaultColorsMu.Lock()
	defer terminalDefaultColorsMu.Unlock()
	if !terminalDefaultColorsAttempted {
		terminalDefaultColorsAttempted = true
		// Mirrors Rust Cache::get_or_init_with(query_default_colors): the first
		// lookup records the platform result for the process lifetime.
		if colors, ok := platformTerminalDefaultColors(); ok {
			value := colors
			terminalDefaultColorsValue = &value
		}
	}
	if terminalDefaultColorsValue == nil {
		return DefaultColors{}, false
	}
	return *terminalDefaultColorsValue, true
}

// decodeConsoleDefaultColors maps a Windows console attributes word and color
// table to the terminal's default colors, mirroring Rust
// decode_console_default_colors. The low nibble selects the foreground palette
// entry and the high nibble the background entry.
func decodeConsoleDefaultColors(attributes uint16, colorTable [16]uint32) DefaultColors {
	return DefaultColors{
		FG: decodeColorRef(colorTable[attributes&0x0f]),
		BG: decodeColorRef(colorTable[(attributes>>4)&0x0f]),
	}
}

func decodeColorRef(colorRef uint32) RGBColor {
	return RGBColor{
		R: uint8(colorRef & 0xff),
		G: uint8((colorRef >> 8) & 0xff),
		B: uint8((colorRef >> 16) & 0xff),
	}
}

// SetDefaultColorsFromStartupProbe records the startup probe's terminal default
// colors (Rust set_default_colors_from_startup_probe). A nil value marks the
// lookup as attempted-but-unavailable.
func SetDefaultColorsFromStartupProbe(colors *DefaultColors) {
	SetDefaultTerminalColors(colors)
}

// SetDefaultTerminalColors installs the terminal's default colors and reports
// whether the cached palette changed, mirroring Rust
// terminal_palette::set_default_colors. A live palette refresh redraws only when
// this reports a change; a nil value records an attempted-but-unavailable
// palette.
func SetDefaultTerminalColors(colors *DefaultColors) bool {
	terminalDefaultColorsMu.Lock()
	defer terminalDefaultColorsMu.Unlock()
	previous := terminalDefaultColorsValue
	terminalDefaultColorsAttempted = true
	if colors == nil {
		terminalDefaultColorsValue = nil
		return previous != nil
	}
	cloned := *colors
	terminalDefaultColorsValue = &cloned
	return previous == nil || *previous != cloned
}

// SetDefaultTerminalColorsForTest installs colors for a test and returns a
// restore function, mirroring Rust's with_test_default_colors seam.
func SetDefaultTerminalColorsForTest(colors *DefaultColors) func() {
	terminalDefaultColorsMu.Lock()
	previousAttempted := terminalDefaultColorsAttempted
	previousValue := terminalDefaultColorsValue
	terminalDefaultColorsMu.Unlock()
	SetDefaultColorsFromStartupProbe(colors)
	return func() {
		terminalDefaultColorsMu.Lock()
		defer terminalDefaultColorsMu.Unlock()
		terminalDefaultColorsAttempted = previousAttempted
		terminalDefaultColorsValue = previousValue
	}
}

// DefaultTerminalForeground reports the palette foreground and whether the
// terminal answered the foreground query (Rust terminal_palette::default_fg).
func DefaultTerminalForeground() (RGB, bool) {
	colors, ok := defaultTerminalColors()
	if !ok || colors.ForegroundMissing {
		return RGB{}, false
	}
	return RGB{R: colors.FG.R, G: colors.FG.G, B: colors.FG.B}, true
}

// DefaultTerminalBackground reports the palette background and whether any
// palette is known. A background-only reply still shades surfaces (Rust #63191).
func DefaultTerminalBackground() (RGB, bool) {
	colors, ok := defaultTerminalColors()
	if !ok {
		return RGB{}, false
	}
	return RGB{R: colors.BG.R, G: colors.BG.G, B: colors.BG.B}, true
}

// defaultTerminalColorsRGB reports the default colors as RGB for callers that
// need both halves of the palette.
func defaultTerminalColorsRGB() (RGB, RGB, bool) {
	foreground, foregroundKnown := DefaultTerminalForeground()
	background, backgroundKnown := DefaultTerminalBackground()
	return foreground, background, foregroundKnown && backgroundKnown
}
