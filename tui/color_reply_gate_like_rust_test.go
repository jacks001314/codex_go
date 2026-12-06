package tui

import (
	"strings"
	"testing"
	"time"
)

// Rust parity: crossterm's `PendingColorReplies` checks in
// codex-rs/tui/tests/suite/startup_color_replay_tests.rs and
// startup_idle_escape_tests.rs (#65159). Those are PTY tests; the Go reader
// withholds bytes instead of teaching the parser a new timeout, so the same
// decisions are pinned here at the gate.

func TestColorReplyGateHoldsUnresolvedRepliesLikeRust(t *testing.T) {
	both := PendingColorReplies{Foreground: true, Background: true}
	foregroundOnly := PendingColorReplies{Foreground: true}
	backgroundOnly := PendingColorReplies{Background: true}
	now := time.Unix(1000, 0)
	window := now.Add(ColorReplyWindow)

	cases := []struct {
		name     string
		buffered string
		pending  PendingColorReplies
		held     string
	}{
		{name: "idle escape could still start a reply", buffered: "\x1b", pending: both, held: "\x1b"},
		{name: "escape bracket decodes as alt bracket", buffered: "\x1b]", pending: both, held: "\x1b]"},
		{name: "slot tens digit", buffered: "\x1b]1", pending: backgroundOnly, held: "\x1b]1"},
		{name: "slot number without terminator", buffered: "\x1b]10", pending: foregroundOnly, held: "\x1b]10"},
		{name: "payload without terminator", buffered: "\x1b]11;rgb:0000", pending: backgroundOnly, held: "\x1b]11;rgb:0000"},
		{name: "st terminator split from its backslash", buffered: "\x1b]10;rgb:ffff\x1b", pending: foregroundOnly, held: "\x1b]10;rgb:ffff\x1b"},
		{name: "typed text then split reply", buffered: "before-color-\x1b]", pending: backgroundOnly, held: "\x1b]"},
		{name: "answered slot no longer waits", buffered: "\x1b]11;", pending: foregroundOnly},
		{name: "alt key chord resolves at once", buffered: "\x1bO", pending: both},
		{name: "csi replies are not color replies", buffered: "\x1b[1;1R\x1b[?1;2c", pending: both},
		{name: "unrelated osc", buffered: "\x1b]12;rgb:1111/1111/1111\x07", pending: both},
		{name: "cancelled string", buffered: "\x1b]10;rgb:1\x1bX", pending: foregroundOnly},
		{name: "c1 cancel", buffered: "\x1b]10;rgb:1\x18", pending: foregroundOnly},
		{name: "complete bel reply is handed on", buffered: "\x1b]10;rgb:ffff/ffff/ffff\x07", pending: foregroundOnly},
		{name: "complete st reply is handed on", buffered: "\x1b]11;rgb:0000/0000/0000\x1b\\", pending: backgroundOnly},
		{name: "oversized payload stops being viable", buffered: "\x1b]10;" + strings.Repeat("x", maxReplayedOSCBytes), pending: foregroundOnly},
		{name: "nothing pending", buffered: "\x1b", pending: PendingColorReplies{}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			gate := NewColorReplyGate(testCase.pending, window)
			release, hold := gate.Release([]byte(testCase.buffered), now)
			if release+hold != len(testCase.buffered) {
				t.Fatalf("release %d + hold %d != %d buffered bytes", release, hold, len(testCase.buffered))
			}
			if got := testCase.buffered[release:]; got != testCase.held {
				t.Fatalf("held %q, want %q", got, testCase.held)
			}
		})
	}
}

func TestColorReplyGateRetiresSlotsAndWindowLikeRust(t *testing.T) {
	both := PendingColorReplies{Foreground: true, Background: true}
	now := time.Unix(2000, 0)

	gate := NewColorReplyGate(both, now.Add(ColorReplyWindow))
	if release, hold := gate.Release([]byte("\x1b]11;rgb:0/0/0\x07"), now); hold != 0 || release != len("\x1b]11;rgb:0/0/0\x07") {
		t.Fatalf("complete background reply: release %d hold %d", release, hold)
	}
	if got := gate.Pending(); got != (PendingColorReplies{Foreground: true}) {
		t.Fatalf("pending after the background reply = %+v, want only the foreground", got)
	}
	// The unanswered slot still extends an idle Escape.
	if _, hold := gate.Release([]byte("\x1b"), now); hold != 1 {
		t.Fatalf("idle escape hold = %d, want 1", hold)
	}

	gate = NewColorReplyGate(both, now.Add(ColorReplyWindow))
	gate.Release([]byte("\x1b]10;x\x07\x1b]11;y\x07"), now)
	if gate.Pending().Any() {
		t.Fatalf("pending after both replies = %+v, want none", gate.Pending())
	}
	if _, hold := gate.Release([]byte("\x1b"), now); hold != 0 {
		t.Fatalf("idle escape after both replies hold = %d, want 0", hold)
	}

	// A closed window releases the withheld bytes so an idle Escape still
	// dismisses browsing instead of being stranded.
	gate = NewColorReplyGate(both, now)
	if release, hold := gate.Release([]byte("\x1b]"), now); release != 2 || hold != 0 {
		t.Fatalf("expired window: release %d hold %d", release, hold)
	}
	if gate.Pending().Any() {
		t.Fatalf("expired window kept pending replies: %+v", gate.Pending())
	}
}
