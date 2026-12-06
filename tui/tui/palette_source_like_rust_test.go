package tui

import (
	"errors"
	"testing"
	"time"
)

// Rust parity: codex-rs/tui/src/tui/palette_source.rs and the PTY suites
// live_palette_tests.rs / focus_palette.rs (#65221, #65238).

func stubPaletteInstall(t *testing.T, changed bool) *[]PaletteRGB {
	t.Helper()
	previous := InstallPaletteColors
	installed := []PaletteRGB{}
	InstallPaletteColors = func(foreground *PaletteRGB, background PaletteRGB) bool {
		installed = append(installed, background)
		return changed
	}
	t.Cleanup(func() { InstallPaletteColors = previous })
	return &installed
}

func newTestPaletteSource(t *testing.T) (*PaletteSource, *[]string, *int) {
	t.Helper()
	sent := []string{}
	frames := 0
	source := NewPaletteSource(func() { frames++ })
	source.Send = func(parts string) error {
		sent = append(sent, parts)
		return nil
	}
	return source, &sent, &frames
}

// startPaletteListening drives Rust”s probe -> await_reset -> enable -> listen
// handshake so a test can start from an owned subscription.
func startPaletteListening(source *PaletteSource) {
	source.Query()
	source.Report(TerminalEvent{Kind: TerminalEventColorSchemeReporting, ReportingStatus: 2})
	source.Query()
}

func TestPaletteSourceEnablesReportingWhenTerminalRepliesReset(t *testing.T) {
	installed := stubPaletteInstall(t, true)
	source, sent, frames := newTestPaletteSource(t)

	if source.Phase() != PalettePhaseProbe {
		t.Fatalf("initial phase = %v, want probe", source.Phase())
	}
	source.Query()
	if len(*sent) != 1 || (*sent)[0] != PaletteStatusQuery {
		t.Fatalf("probe sent = %q", *sent)
	}
	if source.Phase() != PalettePhaseAwaitReset {
		t.Fatalf("phase after probe = %v, want await_reset", source.Phase())
	}

	source.Report(TerminalEvent{Kind: TerminalEventColorSchemeReporting, ReportingStatus: 2})
	if source.Phase() != PalettePhaseEnable {
		t.Fatalf("phase after reset reply = %v, want enable", source.Phase())
	}

	source.Query()
	want := PaletteEnable + PaletteDefaultColorQuery + PaletteStatusQuery
	if len(*sent) != 2 || (*sent)[1] != want {
		t.Fatalf("enable sent = %q, want %q", *sent, want)
	}
	if source.Phase() != PalettePhaseListening {
		t.Fatalf("phase after enable = %v, want listening", source.Phase())
	}

	source.Report(TerminalEvent{Kind: TerminalEventColor, Slot: 11, RGB: PaletteRGB{R: 17, G: 17, B: 17}})
	source.Report(TerminalEvent{Kind: TerminalEventColor, Slot: 10, RGB: PaletteRGB{R: 238, G: 238, B: 238}})
	if *frames != 0 {
		t.Fatalf("replies alone scheduled %d frames", *frames)
	}
	if scheduled := source.Report(TerminalEvent{Kind: TerminalEventColorSchemeReporting, ReportingStatus: 1}); !scheduled {
		t.Fatal("status reply did not schedule a redraw")
	}
	if *frames != 1 {
		t.Fatalf("frames = %d, want 1", *frames)
	}
	if len(*installed) != 1 || (*installed)[0] != (PaletteRGB{R: 17, G: 17, B: 17}) {
		t.Fatalf("installed = %#v", *installed)
	}
}

func TestPaletteSourceSkipsRedrawWhenPaletteIsUnchanged(t *testing.T) {
	stubPaletteInstall(t, false)
	source, _, frames := newTestPaletteSource(t)
	startPaletteListening(source)
	source.Report(TerminalEvent{Kind: TerminalEventColor, Slot: 11, RGB: PaletteRGB{R: 1, G: 2, B: 3}})
	if scheduled := source.Report(TerminalEvent{Kind: TerminalEventColorSchemeReporting, ReportingStatus: 1}); scheduled {
		t.Fatal("unchanged palette scheduled a redraw")
	}
	if *frames != 0 {
		t.Fatalf("frames = %d, want 0", *frames)
	}
}

func TestPaletteSourceRequiresBackgroundReply(t *testing.T) {
	installed := stubPaletteInstall(t, true)
	source, _, _ := newTestPaletteSource(t)
	startPaletteListening(source)
	source.Report(TerminalEvent{Kind: TerminalEventColor, Slot: 10, RGB: PaletteRGB{R: 238, G: 238, B: 238}})
	if scheduled := source.Report(TerminalEvent{Kind: TerminalEventColorSchemeReporting, ReportingStatus: 1}); scheduled {
		t.Fatal("foreground-only reply scheduled a redraw")
	}
	if len(*installed) != 0 {
		t.Fatalf("installed without a background: %#v", *installed)
	}
}

func TestPaletteSourceRefreshesOnThemeChangeWithoutReEnabling(t *testing.T) {
	source, sent, _ := newTestPaletteSource(t)
	startPaletteListening(source)
	source.Report(TerminalEvent{Kind: TerminalEventColorSchemeChanged})
	if source.Phase() != PalettePhaseRefresh {
		t.Fatalf("phase after theme change = %v, want refresh", source.Phase())
	}
	source.Query()
	want := PaletteDefaultColorQuery + PaletteStatusQuery
	if last := (*sent)[len(*sent)-1]; last != want {
		t.Fatalf("refresh sent = %q, want %q", last, want)
	}
	if source.Phase() != PalettePhaseListening {
		t.Fatalf("phase after refresh = %v, want listening", source.Phase())
	}
}

func TestPaletteSourceReProbesWhenOwnershipReplyIsMissing(t *testing.T) {
	source, sent, _ := newTestPaletteSource(t)
	// A probe whose ownership reply never arrives must not enable reporting on
	// the next refresh request: only an owned subscription queries colors.
	source.Query()
	if source.Phase() != PalettePhaseAwaitReset {
		t.Fatalf("phase after probe = %v, want await_reset", source.Phase())
	}
	source.RequestRefresh()
	if source.Phase() != PalettePhaseProbe {
		t.Fatalf("phase after refresh request = %v, want probe", source.Phase())
	}
	source.Query()
	if last := (*sent)[len(*sent)-1]; last != PaletteStatusQuery {
		t.Fatalf("re-probe sent = %q", last)
	}
}
func TestPaletteSourcePauseQueriesAgainWhenListening(t *testing.T) {
	source, _, _ := newTestPaletteSource(t)
	startPaletteListening(source)
	source.Pause()
	if source.Phase() != PalettePhaseRefresh {
		t.Fatalf("phase after pause = %v, want refresh", source.Phase())
	}
}

func TestPaletteSourceHandoffDisablesDrainsAndReProbes(t *testing.T) {
	source, sent, _ := newTestPaletteSource(t)
	drained := time.Duration(-1)
	source.DrainColorReports = func(timeout time.Duration) bool {
		drained = timeout
		return true
	}
	startPaletteListening(source)
	if err := source.Handoff(time.Second); err != nil {
		t.Fatalf("handoff error = %v", err)
	}
	if last := (*sent)[len(*sent)-1]; last != PaletteDisable {
		t.Fatalf("handoff sent = %q, want disable", last)
	}
	if drained != time.Second {
		t.Fatalf("drain timeout = %v", drained)
	}
	if source.Phase() != PalettePhaseProbe {
		t.Fatalf("phase after handoff = %v, want probe", source.Phase())
	}
}

func TestPaletteSourceHandoffTimeoutReportsRustError(t *testing.T) {
	source, _, _ := newTestPaletteSource(t)
	source.DrainColorReports = func(time.Duration) bool { return false }
	startPaletteListening(source)
	err := source.Handoff(DefaultPaletteHandoffTimeout)
	if !errors.Is(err, ErrPaletteHandoffTimeout) {
		t.Fatalf("handoff error = %v", err)
	}
	if err.Error() != "Timed out waiting for terminal color reports. Please try again." {
		t.Fatalf("handoff error text = %q", err.Error())
	}
	// Rust keeps the TUI active, so the source stays eligible to re-probe.
	if source.Phase() != PalettePhaseProbe {
		t.Fatalf("phase after timeout = %v, want probe", source.Phase())
	}
}

func TestPaletteSourceDisableOnlyTouchesOwnedSubscription(t *testing.T) {
	source, sent, _ := newTestPaletteSource(t)
	if err := source.Disable(); err != nil {
		t.Fatalf("disable error = %v", err)
	}
	if len(*sent) != 0 {
		t.Fatalf("disable before ownership sent %q", *sent)
	}
	if source.Phase() != PalettePhaseIdle {
		t.Fatalf("phase = %v, want idle", source.Phase())
	}
}

func TestPaletteSourceCoalescesQueryWhileReaderIsBusy(t *testing.T) {
	source, sent, _ := newTestPaletteSource(t)
	source.PrepareColorQuery = func() bool { return false }
	source.Query()
	if len(*sent) != 0 {
		t.Fatalf("busy reader still sent %q", *sent)
	}
	if source.Phase() != PalettePhaseProbe {
		t.Fatalf("phase = %v, want probe", source.Phase())
	}
}

func TestEventStreamFocusRegainRefreshesPaletteLikeRust(t *testing.T) {
	broker := NewEventBroker()
	broker.EnablePaletteSource(nil)
	stream := NewEventStreamState(broker)
	startPaletteListening(broker.Palette)

	stream.PushTerminalEvent(TerminalEvent{Kind: TerminalEventFocusLost})
	stream.PushTerminalEvent(TerminalEvent{Kind: TerminalEventFocusGained})
	if event, ok := stream.NextEvent(); !ok || event.Kind != TuiEventDraw {
		t.Fatalf("focus regain = %#v ok=%v", event, ok)
	}
	if broker.Palette.Phase() != PalettePhaseRefresh {
		t.Fatalf("phase after focus regain = %v, want refresh", broker.Palette.Phase())
	}
}

func TestEventStreamFirstFocusKeepsStartupPalette(t *testing.T) {
	broker := NewEventBroker()
	broker.EnablePaletteSource(nil)
	stream := NewEventStreamState(broker)
	startPaletteListening(broker.Palette)

	stream.PushTerminalEvent(TerminalEvent{Kind: TerminalEventFocusGained})
	stream.NextEvent()
	if broker.Palette.Phase() != PalettePhaseListening {
		t.Fatalf("first focus phase = %v, want listening", broker.Palette.Phase())
	}
}

func TestEventStreamColorReportRedrawsOnlyWhenPaletteChanges(t *testing.T) {
	installed := stubPaletteInstall(t, true)
	broker := NewEventBroker()
	broker.EnablePaletteSource(nil)
	stream := NewEventStreamState(broker)
	startPaletteListening(broker.Palette)

	stream.PushTerminalEvent(TerminalEvent{Kind: TerminalEventColor, Slot: 11, RGB: PaletteRGB{R: 250, G: 250, B: 250}})
	stream.PushTerminalEvent(TerminalEvent{Kind: TerminalEventColorSchemeReporting, ReportingStatus: 1})
	if event, ok := stream.NextEvent(); !ok || event.Kind != TuiEventDraw {
		t.Fatalf("palette change = %#v ok=%v", event, ok)
	}
	if len(*installed) != 1 {
		t.Fatalf("installed = %#v", *installed)
	}
}

func TestEventStreamPaletteEnableIsIdempotentLikeRust(t *testing.T) {
	broker := NewEventBroker()
	broker.EnablePaletteSource(nil)
	first := broker.Palette
	broker.EnablePaletteSource(nil)
	if broker.Palette != first {
		t.Fatal("second enable replaced the existing subscription")
	}
}

func TestEventBrokerSuspendTimeoutMessageIsConsumedOnce(t *testing.T) {
	broker := NewEventBroker()
	if message := broker.TakeSuspendTimeoutMessage(); message != "" {
		t.Fatalf("unexpected message %q", message)
	}
	broker.MarkSuspendHandoffTimeout(true)
	if message := broker.TakeSuspendTimeoutMessage(); message != SuspendPaletteHandoffTimeoutMessage {
		t.Fatalf("message = %q", message)
	}
	if message := broker.TakeSuspendTimeoutMessage(); message != "" {
		t.Fatalf("message repeated: %q", message)
	}
}
