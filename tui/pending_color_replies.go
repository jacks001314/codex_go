package tui

import "bytes"

// Rust parity: codex-rs/tui/src/terminal_capabilities/terminal_probe/startup_replay.rs
// `pending_color_replies` (#65159).
//
// A terminal's startup color reply can arrive in pieces across the handoff from
// the startup probe to the live input reader. Each completed reply frame clears
// its slot; a frame whose leading Escape lands in the live reader must not be
// read as a key press.

// PendingColorReplies reports which OSC 10/11 replies the probe's query still
// owes. Both start pending, so a terminal that answers nothing keeps waiting for
// the whole reply window.
type PendingColorReplies struct {
	Foreground bool
	Background bool
}

// Any reports whether either slot is still outstanding.
func (p PendingColorReplies) Any() bool { return p.Foreground || p.Background }

// ParsePendingColorReplies tracks completed color frames without treating
// bracketed-paste payload as replies. Frame endings are counted from the start
// of the OSC sequence, bounded like Rust's MAX_REPLAYED_OSC_BYTES scan.
func ParsePendingColorReplies(input []byte) PendingColorReplies {
	pending := PendingColorReplies{Foreground: true, Background: true}
	cursor := 0
	insidePaste := false
	for cursor < len(input) {
		rest := input[cursor:]
		if insidePaste {
			if bytes.HasPrefix(rest, terminalPasteEnd) {
				insidePaste = false
				cursor += len(terminalPasteEnd)
			} else {
				cursor++
			}
			continue
		}
		if bytes.HasPrefix(rest, terminalPasteStart) {
			insidePaste = true
			cursor += len(terminalPasteStart)
			continue
		}
		if bytes.HasPrefix(rest, []byte("\x1b]")) {
			if end, ok := completeColorFrameLen(rest); ok {
				switch {
				case bytes.HasPrefix(rest, []byte("\x1b]10;")):
					pending.Foreground = false
				case bytes.HasPrefix(rest, []byte("\x1b]11;")):
					pending.Background = false
				}
				cursor += end
				continue
			}
		}
		cursor++
	}
	return pending
}

// completeColorFrameLen returns the byte length of a complete OSC frame that
// starts at the beginning of input. BEL, ST, and the two C1 terminators Rust
// rejects (0x03, 0x04) decide the outcome; anything else keeps scanning inside
// the same bound.
func completeColorFrameLen(input []byte) (int, bool) {
	limit := len(input)
	if limit > maxReplayedOSCBytes {
		limit = maxReplayedOSCBytes
	}
	for index := 2; index < limit; index++ {
		switch input[index] {
		case 0x07:
			return index + 1, true
		case 0x03, 0x04:
			return 0, false
		case 0x1b:
			if index+1 < limit && input[index+1] == '\\' {
				return index + 2, true
			}
			return 0, false
		}
	}
	return 0, false
}
