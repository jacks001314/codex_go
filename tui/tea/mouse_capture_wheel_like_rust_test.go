package tea

import (
	"testing"

	mousemsg "codex_go/tui/mousemsg"
)

// captureDisabledTranscript builds a model whose expanded async questions hand
// mouse gestures back to the terminal (Rust #57285) on top of a scrollable
// transcript, which is the surface #67596 keeps scrollable.
func captureDisabledTranscript(t *testing.T) *Model {
	t.Helper()
	model := scrollableTranscript(t)
	model = feedAsyncQuestions(t, model, "question-wheel", []any{
		map[string]any{"title": "Which database?", "options": []any{"Postgres"}},
	})
	model.expandAsyncQuestions()
	model.syncMouseCapture()
	if model.mouseCapturePolicy != mouseCaptureDisabled || model.mouseCaptureActive {
		t.Fatalf("policy = %v active = %v, want a disabled, uncaptured surface", model.mouseCapturePolicy, model.mouseCaptureActive)
	}
	return model
}

// Rust #67596: a pane can still report wheel input while capture is off, so the
// vertical wheel keeps scrolling, but a queued press, drag, release or motion is
// discarded instead of driving the view.
func TestMouseCaptureOffKeepsWheelAndDropsQueuedGesturesLikeRust(t *testing.T) {
	model := captureDisabledTranscript(t)
	before := model.TranscriptYOffset()

	model.Update(wheelPress(mousemsg.MouseButtonWheelUp))
	if got, want := model.TranscriptYOffset(), before-1; got != want {
		t.Fatalf("wheel-up offset = %d, want %d; the wheel must scroll without capture", got, want)
	}
	model.Update(wheelPress(mousemsg.MouseButtonWheelDown))
	if got, want := model.TranscriptYOffset(), before; got != want {
		t.Fatalf("wheel-down offset = %d, want %d", got, want)
	}

	// A gesture queued before capture stopped must not reach the view: the hover
	// pointer is the observable every motion updates (Rust #62390).
	model.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, X: 3, Y: 2})
	model.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionMotion, Button: mousemsg.MouseButtonLeft, X: 12, Y: 4})
	model.Update(mousemsg.MouseMsg{Action: mousemsg.MouseActionRelease, Button: mousemsg.MouseButtonLeft, X: 12, Y: 4})
	if model.hoverPointerSet {
		t.Fatal("a queued motion reached the view while capture was off")
	}
	if got, want := model.TranscriptYOffset(), before; got != want {
		t.Fatalf("queued gestures moved the transcript to %d, want %d", got, want)
	}
}

// The same events keep their full meaning while capture is active.
func TestMouseCaptureOnForwardsGesturesLikeRust(t *testing.T) {
	model := scrollableTranscript(t)
	model.mouseCapturePolicy = mouseCaptureInherit
	msg := mousemsg.MouseMsg{Action: mousemsg.MouseActionPress, Button: mousemsg.MouseButtonLeft, X: 3, Y: 2}
	if !model.forwardsMouseEvent(msg) {
		t.Fatal("captured mouse must forward press events")
	}
	model.mouseCapturePolicy = mouseCaptureDisabled
	if model.forwardsMouseEvent(msg) {
		t.Fatal("uncaptured mouse must drop press events")
	}
	if !model.forwardsMouseEvent(wheelPress(mousemsg.MouseButtonWheelUp)) {
		t.Fatal("uncaptured mouse must still forward the wheel")
	}
}
