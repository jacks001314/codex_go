package tui

import (
	"bytes"
	"time"
)

// Rust parity: crossterm's `PendingColorReplies` and
// `buffer_input_with_pending_color_replies`, shipped with codex-rs #65159, plus
// the `pending_color_replies` tracker in
// codex-rs/tui/src/terminal_capabilities/terminal_probe/startup_replay.rs.
//
// The startup probe's OSC 10/11 query can be answered *after* the live input
// reader starts: the terminal splits the reply across the probe/live handoff, or
// sends it entirely late. At the boundary those bytes are indistinguishable from
// typing - `ESC ]` decodes as Alt+] and a lone `ESC` parses as a key press - so
// forwarding them emits a bogus key and then leaks the reply payload into the
// composer as text. Input that could still become a reply for a slot the probe
// is waiting for is therefore withheld until the reply's two-second window
// closes, and a window that closes without an answer releases the bytes so an
// idle Escape still dismisses browsing.

// ColorReplyGate withholds ambiguous trailing input while the startup probe is
// still owed a default terminal color (#65159).
type ColorReplyGate struct {
	pending PendingColorReplies
	closeAt time.Time
}

// NewColorReplyGate returns a gate for the replies still outstanding and the
// instant their window closes.
func NewColorReplyGate(pending PendingColorReplies, closeAt time.Time) *ColorReplyGate {
	return &ColorReplyGate{pending: pending, closeAt: closeAt}
}

// CloseAt reports when the reply window closes.
func (g *ColorReplyGate) CloseAt() time.Time {
	if g == nil {
		return time.Time{}
	}
	return g.closeAt
}

// Pending reports the replies the gate still considers outstanding.
func (g *ColorReplyGate) Pending() PendingColorReplies {
	if g == nil {
		return PendingColorReplies{}
	}
	return g.pending
}

// Release splits buffered input into the leading bytes the live reader may hand
// to the input parser now and the trailing bytes it must keep until the window
// closes. A complete reply retires its slot, matching Rust: once the terminal
// answered, a later standalone Escape no longer waits for the window.
func (g *ColorReplyGate) Release(buffered []byte, now time.Time) (int, int) {
	if g == nil || !g.pending.Any() || !now.Before(g.closeAt) {
		if g != nil {
			g.pending = PendingColorReplies{}
		}
		return len(buffered), 0
	}
	for index := 0; index < len(buffered); index++ {
		if buffered[index] != escapeByte {
			continue
		}
		kind, slot, length := classifyColorReplyTail(buffered[index:], g.pending)
		switch kind {
		case colorReplyComplete:
			g.retire(slot)
			if !g.pending.Any() {
				return len(buffered), 0
			}
			if length > 1 {
				index += length - 1
			}
		case colorReplyIncomplete:
			return index, len(buffered) - index
		}
	}
	return len(buffered), 0
}

func (g *ColorReplyGate) retire(slot byte) {
	switch slot {
	case 10:
		g.pending.Foreground = false
	case 11:
		g.pending.Background = false
	}
}

const escapeByte = 0x1b

type colorReplyTailKind int

const (
	colorReplyAbsent colorReplyTailKind = iota
	colorReplyIncomplete
	colorReplyComplete
)

// pendingColorReplyPrefix is one OSC default-color frame the probe is waiting
// for: the full frame prefix plus the slot number its reply carries.
type pendingColorReplyPrefix struct {
	prefix []byte
	slot   byte
}

func pendingColorReplyPrefixes(pending PendingColorReplies) []pendingColorReplyPrefix {
	prefixes := make([]pendingColorReplyPrefix, 0, 2)
	if pending.Foreground {
		prefixes = append(prefixes, pendingColorReplyPrefix{prefix: []byte("\x1b]10;"), slot: 10})
	}
	if pending.Background {
		prefixes = append(prefixes, pendingColorReplyPrefix{prefix: []byte("\x1b]11;"), slot: 11})
	}
	return prefixes
}

// classifyColorReplyTail reports whether tail, which starts at an Escape, is a
// complete reply for a pending slot, a viable prefix of one, or neither. A
// complete reply reports its frame length so the caller can skip past it.
func classifyColorReplyTail(tail []byte, pending PendingColorReplies) (colorReplyTailKind, byte, int) {
	if len(tail) > maxReplayedOSCBytes {
		return colorReplyAbsent, 0, 0
	}
	for _, reply := range pendingColorReplyPrefixes(pending) {
		if isProperPrefix(tail, reply.prefix) {
			return colorReplyIncomplete, reply.slot, 0
		}
		if bytes.HasPrefix(tail, reply.prefix) {
			kind, length := scanColorReplyPayload(tail, len(reply.prefix))
			return kind, reply.slot, length
		}
	}
	return colorReplyAbsent, 0, 0
}

// scanColorReplyPayload looks for the frame terminator the way the probe's own
// parser does: BEL, ST, or a C1 cancel that settles the sequence without one.
func scanColorReplyPayload(tail []byte, start int) (colorReplyTailKind, int) {
	for index := start; index < len(tail); index++ {
		switch tail[index] {
		case 0x07:
			return colorReplyComplete, index + 1
		case 0x18, 0x1a:
			return colorReplyAbsent, 0
		case escapeByte:
			if index+1 >= len(tail) {
				return colorReplyIncomplete, 0
			}
			if tail[index+1] != '\\' {
				return colorReplyAbsent, 0
			}
			return colorReplyComplete, index + 2
		}
	}
	return colorReplyIncomplete, 0
}

func isProperPrefix(value, prefix []byte) bool {
	return len(value) < len(prefix) && bytes.Equal(value, prefix[:len(value)])
}
