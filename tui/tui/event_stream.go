package tui

import "time"

// Rust parity subset: codex-rs/tui/src/tui/event_stream.rs.

type EventBrokerState string

const (
	EventBrokerPaused  EventBrokerState = "paused"
	EventBrokerStart   EventBrokerState = "start"
	EventBrokerRunning EventBrokerState = "running"
)

type EventBroker struct {
	State       EventBrokerState
	ResumeCount int
	// Palette is the live default-color subscription. It is nil until a host
	// opts in with EnablePaletteSource (Rust EventBroker::enable_palette_source).
	Palette *PaletteSource
	// suspendHandoffTimedOut records a timed-out color-report drain before a
	// suspend so the recovery surface can tell the user to retry with Ctrl+Z.
	suspendHandoffTimedOut bool
}

func NewEventBroker() *EventBroker {
	return &EventBroker{State: EventBrokerStart}
}

func (b *EventBroker) PauseEvents() {
	if b == nil {
		return
	}
	b.State = EventBrokerPaused
	if b.Palette != nil {
		b.Palette.Pause()
	}
}

// PauseForHandoff pauses events and drains the color reports that already
// belong to this screen. A background-only palette still has no subscription, so
// a timed-out drain is the only failure.
func (b *EventBroker) PauseForHandoff(timeout time.Duration) error {
	if b == nil {
		return nil
	}
	b.PauseEvents()
	if b.Palette == nil {
		return nil
	}
	return b.Palette.Handoff(timeout)
}

// MarkSuspendHandoffTimeout records whether the drain before a suspend timed out.
func (b *EventBroker) MarkSuspendHandoffTimeout(timedOut bool) {
	if b != nil {
		b.suspendHandoffTimedOut = timedOut
	}
}

// TakeSuspendTimeoutMessage returns Rust's retry hint once per timed-out suspend.
func (b *EventBroker) TakeSuspendTimeoutMessage() string {
	if b == nil || !b.suspendHandoffTimedOut {
		return ""
	}
	b.suspendHandoffTimedOut = false
	return SuspendPaletteHandoffTimeoutMessage
}

// EnablePaletteSource subscribes to live color reporting, coalescing repeated
// requests into the existing subscription (Rust EventBroker::enable_palette_source).
func (b *EventBroker) EnablePaletteSource(scheduleFrame func()) {
	if b == nil || b.Palette != nil {
		return
	}
	if b.State == EventBrokerRunning {
		b.State = EventBrokerStart
	}
	b.Palette = NewPaletteSource(scheduleFrame)
}

// DisablePaletteSource releases live color reporting on exit.
func (b *EventBroker) DisablePaletteSource() {
	if b == nil || b.Palette == nil {
		return
	}
	b.Palette.Close()
	b.Palette = nil
}

func (b *EventBroker) ResumeEvents() {
	if b != nil {
		b.State = EventBrokerStart
		b.ResumeCount++
	}
}

func (b *EventBroker) ActiveEventSourceAvailable() bool {
	if b == nil || b.State == EventBrokerPaused {
		return false
	}
	if b.State == EventBrokerStart {
		b.State = EventBrokerRunning
	}
	return true
}

type TerminalEventKind string

const (
	TerminalEventKey         TerminalEventKind = "key"
	TerminalEventResize      TerminalEventKind = "resize"
	TerminalEventPaste       TerminalEventKind = "paste"
	TerminalEventFocusGained TerminalEventKind = "focus_gained"
	TerminalEventFocusLost   TerminalEventKind = "focus_lost"
	TerminalEventMouse       TerminalEventKind = "mouse"
	// TerminalEventColor is an OSC 10/11 default color reply.
	TerminalEventColor TerminalEventKind = "color"
	// TerminalEventColorSchemeChanged is the terminal's light/dark notification
	// (Rust TerminalEvent::ColorSchemeChanged).
	TerminalEventColorSchemeChanged TerminalEventKind = "color_scheme_changed"
	// TerminalEventColorSchemeReporting is the DECSET 2031 mode status reply:
	// 1 means reporting is set, 2 means reset.
	TerminalEventColorSchemeReporting TerminalEventKind = "color_scheme_reporting"
)

type TerminalEvent struct {
	Kind  TerminalEventKind
	Key   string
	Paste string
	// Slot is 10 (foreground) or 11 (background) for TerminalEventColor.
	Slot byte
	// RGB is the reported default color for TerminalEventColor.
	RGB PaletteRGB
	// ReportingStatus is the DECRQM value for
	// TerminalEventColorSchemeReporting.
	ReportingStatus int
}

type TuiEventKind string

const (
	TuiEventDraw   TuiEventKind = "draw"
	TuiEventKey    TuiEventKind = "key"
	TuiEventResize TuiEventKind = "resize"
	TuiEventPaste  TuiEventKind = "paste"
)

type TuiEvent struct {
	Kind  TuiEventKind
	Key   string
	Paste string
}

type EventStreamState struct {
	Open            bool
	Broker          *EventBroker
	TerminalFocused bool
	PollDrawFirst   bool
	DrawPending     int
	Events          []TerminalEvent
}

func NewEventStreamState(broker *EventBroker) *EventStreamState {
	if broker == nil {
		broker = NewEventBroker()
	}
	return &EventStreamState{Open: true, Broker: broker, TerminalFocused: true}
}

func (s *EventStreamState) PushTerminalEvent(event TerminalEvent) {
	if s != nil {
		s.Events = append(s.Events, event)
	}
}

func (s *EventStreamState) PushDraw() {
	if s != nil {
		s.DrawPending++
	}
}

func (s *EventStreamState) NextEvent() (TuiEvent, bool) {
	if s == nil || !s.Open {
		return TuiEvent{}, false
	}
	drawFirst := s.PollDrawFirst
	s.PollDrawFirst = !s.PollDrawFirst
	if drawFirst {
		if event, ok := s.nextDraw(); ok {
			return event, true
		}
		return s.nextTerminal()
	}
	if event, ok := s.nextTerminal(); ok {
		return event, true
	}
	return s.nextDraw()
}

func (s *EventStreamState) nextDraw() (TuiEvent, bool) {
	if s.DrawPending <= 0 {
		return TuiEvent{}, false
	}
	s.DrawPending--
	return TuiEvent{Kind: TuiEventDraw}, true
}

func (s *EventStreamState) nextTerminal() (TuiEvent, bool) {
	if s.Broker != nil && !s.Broker.ActiveEventSourceAvailable() {
		return TuiEvent{}, false
	}
	for len(s.Events) > 0 {
		event := s.Events[0]
		s.Events = s.Events[1:]
		if mapped, ok := s.MapTerminalEvent(event); ok {
			return mapped, true
		}
	}
	return TuiEvent{}, false
}

// palette returns the broker's live palette subscription, if any.
func (s *EventStreamState) palette() *PaletteSource {
	if s == nil || s.Broker == nil {
		return nil
	}
	return s.Broker.Palette
}

func (s *EventStreamState) MapTerminalEvent(event TerminalEvent) (TuiEvent, bool) {
	if s == nil {
		return TuiEvent{}, false
	}
	switch event.Kind {
	case TerminalEventKey:
		return TuiEvent{Kind: TuiEventKey, Key: event.Key}, true
	case TerminalEventResize:
		return TuiEvent{Kind: TuiEventResize}, true
	case TerminalEventPaste:
		return TuiEvent{Kind: TuiEventPaste, Paste: event.Paste}, true
	case TerminalEventFocusGained:
		// Rust #65238 refreshes the palette on focus regain, but only for a real
		// regain: the first focus event of a session keeps the startup palette.
		if !s.TerminalFocused {
			if palette := s.palette(); palette != nil {
				palette.RequestRefresh()
			}
		}
		s.TerminalFocused = true
		return TuiEvent{Kind: TuiEventDraw}, true
	case TerminalEventFocusLost:
		s.TerminalFocused = false
		return TuiEvent{}, false
	case TerminalEventColor, TerminalEventColorSchemeChanged, TerminalEventColorSchemeReporting:
		if palette := s.palette(); palette != nil && palette.Report(event) {
			s.PushDraw()
		}
		return TuiEvent{}, false
	default:
		return TuiEvent{}, false
	}
}
