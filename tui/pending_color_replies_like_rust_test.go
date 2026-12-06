package tui

import (
	"testing"
	"time"
)

// Rust parity: codex-rs/tui/src/terminal_capabilities/terminal_probe/startup_replay.rs
// pending_color_replies and the parser coverage added in #65159.

func TestPendingColorRepliesTracksCompletedFrames(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  PendingColorReplies
	}{
		{
			name:  "nothing answered",
			input: "",
			want:  PendingColorReplies{Foreground: true, Background: true},
		},
		{
			name:  "both answered with BEL and ST",
			input: "\x1b]10;rgb:eeee/eeee/eeee\x07\x1b]11;rgb:1111/1111/1111\x1b\\",
			want:  PendingColorReplies{},
		},
		{
			name:  "only the background arrived",
			input: "\x1b]11;rgb:1111/1111/1111\x07",
			want:  PendingColorReplies{Foreground: true},
		},
		{
			name:  "split reply leaves the slot pending",
			input: "\x1b]10;rgb:eeee/eeee/eeee\x07\x1b]11;rgb:11",
			want:  PendingColorReplies{Background: true},
		},
		{
			name:  "typeahead before the reply does not hide it",
			input: "hello\x1b]10;rgb:eeee/eeee/eeee\x07",
			want:  PendingColorReplies{Background: true},
		},
		{
			name:  "a reply's BEL is not the editor shortcut",
			input: "\x07",
			want:  PendingColorReplies{Foreground: true, Background: true},
		},
		{
			name:  "C1 terminated frame is rejected",
			input: "\x1b]10;rgb:eeee/eeee/eeee\x04",
			want:  PendingColorReplies{Foreground: true, Background: true},
		},
		{
			name:  "reply inside a paste is not a report",
			input: "\x1b[200~\x1b]10;rgb:eeee/eeee/eeee\x07\x1b[201~",
			want:  PendingColorReplies{Foreground: true, Background: true},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := ParsePendingColorReplies([]byte(testCase.input)); got != testCase.want {
				t.Fatalf("pending = %#v, want %#v", got, testCase.want)
			}
		})
	}
}

func TestStartupReplayClearsSlotsForConsumedReplies(t *testing.T) {
	input := []byte("\x1b]10;rgb:eeee/eeee/eeee\x07\x1b]11;rgb:1111/1111/1111\x1b\\typed")
	replay, pending := StartupReplayInputWithReplies(input)
	if string(replay) != "typed" {
		t.Fatalf("replay = %q, want the typeahead only", replay)
	}
	if pending.Any() {
		t.Fatalf("pending = %#v, want nothing outstanding", pending)
	}
}

func TestStartupReplayKeepsSplitReplyAndItsPendingSlot(t *testing.T) {
	input := []byte("\x1b]11;rgb:11")
	replay, pending := StartupReplayInputWithReplies(input)
	if string(replay) != string(input) {
		t.Fatalf("replay = %q, want the retained prefix", replay)
	}
	if !pending.Background {
		t.Fatalf("pending = %#v, want the background still outstanding", pending)
	}
	if !pending.Foreground {
		t.Fatalf("pending = %#v, want the foreground still outstanding", pending)
	}
}

func TestStartupReplayClearsSlotForReplyConsumedInsidePaste(t *testing.T) {
	input := []byte("\x1b[200~paste\x1b]10;rgb:eeee/eeee/eeee\x07text\x1b[201~")
	replay, pending := StartupReplayInputWithReplies(input)
	if string(replay) != "\x1b[200~pastetext\x1b[201~" {
		t.Fatalf("replay = %q", replay)
	}
	if pending.Foreground {
		t.Fatal("a reply consumed inside the paste kept its slot pending")
	}
	if !pending.Background {
		t.Fatal("the unanswered background slot was cleared")
	}
}

func TestColorReplyWindowMatchesRustTwoSeconds(t *testing.T) {
	start := ColorReplyDeadline(ColorReplyDeadlineZero())
	if got := start.Sub(ColorReplyDeadlineZero()); got != ColorReplyWindow {
		t.Fatalf("window = %v, want %v", got, ColorReplyWindow)
	}
	if ColorReplyWindow != 2*time.Second {
		t.Fatalf("window = %v, want two seconds", ColorReplyWindow)
	}
}

// ColorReplyDeadlineZero is a fixed instant so the window test avoids wall clock.
func ColorReplyDeadlineZero() time.Time {
	return time.Unix(1_700_000_000, 0)
}
