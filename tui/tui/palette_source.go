package tui

import (
	"errors"
	"time"
)

// Rust parity: codex-rs/tui/src/tui/palette_source.rs (#65221, #65238).
//
// The subscription belongs to the broker across internal screen transitions: it
// refreshes the default colors on theme changes and focus regain through the
// broker's sole input reader, and on supported terminals a mode status reply
// ends the preceding batch of OSC color replies.

const (
	// PaletteStatusQuery asks whether live color reporting (DECSET 2031) is on.
	PaletteStatusQuery = "\x1b[?2031$p"
	// PaletteEnable turns live color reporting on.
	PaletteEnable = "\x1b[?2031h"
	// PaletteDisable turns live color reporting off for a handoff.
	PaletteDisable = "\x1b[?2031l"
	// PaletteDefaultColorQuery is Rust's terminal_palette::DEFAULT_COLOR_QUERY:
	// the combined OSC 10 (foreground) and OSC 11 (background) query.
	PaletteDefaultColorQuery = "\x1b]10;?\x1b\\\x1b]11;?\x1b\\"
)

// DefaultPaletteHandoffTimeout is Rust's terminal_probe::DEFAULT_TIMEOUT, the
// budget for draining color replies before a handoff.
const DefaultPaletteHandoffTimeout = 250 * time.Millisecond

// ErrPaletteHandoffTimeout is Rust's timed-out handoff error, verbatim.
var ErrPaletteHandoffTimeout = errors.New("Timed out waiting for terminal color reports. Please try again.")

// SuspendPaletteHandoffTimeoutMessage is Rust's
// EventBroker::SUSPEND_TIMEOUT_MESSAGE.
const SuspendPaletteHandoffTimeoutMessage = "Press Ctrl+Z to retry. Timed out waiting for terminal color reports."

// PalettePhase tracks what the next query may do.
type PalettePhase int

const (
	// PalettePhaseProbe asks whether reporting is already on.
	PalettePhaseProbe PalettePhase = iota
	// PalettePhaseAwaitReset waits for a "reporting off" status before enabling.
	PalettePhaseAwaitReset
	// PalettePhaseEnable enables reporting and queries the colors.
	PalettePhaseEnable
	// PalettePhaseListening reads color replies until the status reply arrives.
	PalettePhaseListening
	// PalettePhaseRefresh queries the colors of an owned subscription.
	PalettePhaseRefresh
	// PalettePhaseIdle has no subscription.
	PalettePhaseIdle
)

func (p PalettePhase) String() string {
	switch p {
	case PalettePhaseProbe:
		return "probe"
	case PalettePhaseAwaitReset:
		return "await_reset"
	case PalettePhaseEnable:
		return "enable"
	case PalettePhaseListening:
		return "listening"
	case PalettePhaseRefresh:
		return "refresh"
	default:
		return "idle"
	}
}

// PaletteRGB is one reported default color.
type PaletteRGB struct {
	R uint8
	G uint8
	B uint8
}

// PaletteColorReplies holds one query's replies. A usable background is
// sufficient for the composer tint (Rust ColorReplies::colors).
type PaletteColorReplies struct {
	Foreground *PaletteRGB
	Background *PaletteRGB
}

// Record stores a reply for OSC slot 10 (foreground) or 11 (background).
func (r *PaletteColorReplies) Record(slot byte, rgb PaletteRGB) {
	if r == nil {
		return
	}
	switch slot {
	case 10:
		value := rgb
		r.Foreground = &value
	case 11:
		value := rgb
		r.Background = &value
	}
}

// Colors returns the recorded palette. The background is required; the
// foreground is optional.
func (r PaletteColorReplies) Colors() (foreground *PaletteRGB, background PaletteRGB, ok bool) {
	if r.Background == nil {
		return nil, PaletteRGB{}, false
	}
	return r.Foreground, *r.Background, true
}

// InstallPaletteColors installs the freshly reported palette and reports
// whether it changed (Rust terminal_palette::set_default_colors). Hosts wire
// this to the palette cache; the default keeps the cached palette.
var InstallPaletteColors = func(foreground *PaletteRGB, background PaletteRGB) bool {
	return false
}

// PaletteSource owns live default-color reporting. Send, ScheduleFrame,
// PrepareColorQuery, and DrainColorReports are injected by the host so the state
// machine stays testable without a terminal.
type PaletteSource struct {
	// Send writes query sequences to the terminal.
	Send func(parts string) error
	// ScheduleFrame marks a redraw after the palette changed.
	ScheduleFrame func()
	// PrepareColorQuery reports whether the reader can accept a query (no
	// partial paste or queued reports). Nil means always ready.
	PrepareColorQuery func() bool
	// DrainColorReports waits for replies that belong to the current screen and
	// reports whether they drained within the timeout. Nil drains nothing.
	DrainColorReports func(timeout time.Duration) bool

	phase PalettePhase
	// replies are the colors reported for the current query.
	replies PaletteColorReplies
}

// NewPaletteSource starts in Rust's initial probe phase.
func NewPaletteSource(scheduleFrame func()) *PaletteSource {
	return &PaletteSource{ScheduleFrame: scheduleFrame}
}

// Phase reports the current phase.
func (p *PaletteSource) Phase() PalettePhase {
	if p == nil {
		return PalettePhaseIdle
	}
	return p.phase
}

// Pause releases the reader for an internal screen transition; a discarded
// reply is queried again when input resumes.
func (p *PaletteSource) Pause() {
	if p == nil {
		return
	}
	p.RequestRefresh()
}

// Disable turns reporting off, but only when this process owns it.
func (p *PaletteSource) Disable() error {
	if p == nil {
		return nil
	}
	if p.phase == PalettePhaseRefresh || p.phase == PalettePhaseListening {
		if p.Send != nil {
			if err := p.Send(PaletteDisable); err != nil {
				p.phase = PalettePhaseIdle
				return err
			}
		}
	}
	p.phase = PalettePhaseIdle
	return nil
}

// Handoff releases the terminal to an external program: reporting is disabled,
// ownership is rechecked when the broker resumes, and replies still in flight
// from the previous screen are drained. Even a paused reader may have a reply in
// flight, and a stale Enter must never reach the new screen.
func (p *PaletteSource) Handoff(timeout time.Duration) error {
	if p == nil {
		return nil
	}
	if err := p.Disable(); err != nil {
		return err
	}
	p.phase = PalettePhaseProbe
	if p.DrainColorReports != nil && !p.DrainColorReports(timeout) {
		return ErrPaletteHandoffTimeout
	}
	return nil
}

// RequestRefresh asks for a color refresh. On focus regain this retries a
// missing ownership reply before enabling reporting, because only an owned
// subscription can query colors directly.
func (p *PaletteSource) RequestRefresh() {
	if p == nil {
		return
	}
	switch p.phase {
	case PalettePhaseAwaitReset:
		p.phase = PalettePhaseProbe
	case PalettePhaseListening:
		p.phase = PalettePhaseRefresh
	}
}

// Query emits the sequence for the current phase, coalescing refreshes while
// the reader holds a partial paste or queued reports.
func (p *PaletteSource) Query() {
	if p == nil {
		return
	}
	var parts string
	var next PalettePhase
	switch p.phase {
	case PalettePhaseProbe:
		parts, next = PaletteStatusQuery, PalettePhaseAwaitReset
	case PalettePhaseEnable:
		parts, next = PaletteEnable+PaletteDefaultColorQuery+PaletteStatusQuery, PalettePhaseListening
	case PalettePhaseRefresh:
		parts, next = PaletteDefaultColorQuery+PaletteStatusQuery, PalettePhaseListening
	default:
		return
	}
	if p.PrepareColorQuery != nil && !p.PrepareColorQuery() {
		return
	}
	// A late probe reply must count against its own request, even across a pause.
	p.replies = PaletteColorReplies{}
	p.phase = next
	if p.Send == nil {
		return
	}
	if err := p.Send(parts); err != nil {
		_ = p.Disable()
	}
}

// Report applies one terminal event and reports whether it scheduled a redraw.
func (p *PaletteSource) Report(event TerminalEvent) bool {
	if p == nil {
		return false
	}
	switch p.phase {
	case PalettePhaseAwaitReset:
		// An earlier batch can still report "set" after we disabled reporting.
		if event.Kind == TerminalEventColorSchemeReporting && event.ReportingStatus == 2 {
			p.phase = PalettePhaseEnable
		}
	case PalettePhaseListening:
		switch event.Kind {
		case TerminalEventColorSchemeChanged:
			p.RequestRefresh()
		case TerminalEventColor:
			p.replies.Record(event.Slot, event.RGB)
		case TerminalEventColorSchemeReporting:
			if event.ReportingStatus == 1 {
				foreground, background, ok := p.replies.Colors()
				p.replies = PaletteColorReplies{}
				if ok && InstallPaletteColors(foreground, background) {
					if p.ScheduleFrame != nil {
						p.ScheduleFrame()
					}
					return true
				}
			}
		}
	}
	return false
}

// Close is Rust's Drop: reporting never outlives the source.
func (p *PaletteSource) Close() {
	_ = p.Disable()
}
