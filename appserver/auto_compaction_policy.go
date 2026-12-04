package appserver

import (
	"strings"

	"codex_go/session"
)

// Rust parity: core/src/session/mod.rs (#65473, "Respect thread auto-compaction
// settings in background compaction").
//
// Rust models the thread policy as `compact::AutoCompactionDisabled` thread
// extension data and exposes `Session::allows_auto_compaction()`. Every
// automatic compaction path - inline pre-turn/post-turn/mid-turn summarization,
// background (speculative) compaction and the `new_context` tool - consults that
// single check.
//
// Go records thread extension data on the thread record, so the same policy is a
// record flag. Rust inserts the marker for prediction forks
// (thread_processor.rs) and thread samples (thread_sample.rs).

// autoCompactionDisabledKey marks a thread whose automatic compaction is
// disabled (Rust `compact::AutoCompactionDisabled`).
const autoCompactionDisabledKey = "auto_compaction_disabled"

// newContextWindowDisabledMessage is Rust's refusal text from
// new_context_window.rs when the thread disables automatic compaction.
const newContextWindowDisabledMessage = "Context resets are disabled for this thread."

// threadAllowsAutoCompaction mirrors Rust `Session::allows_auto_compaction`:
// automatic compaction is enabled unless the thread carries the disabled marker.
func threadAllowsAutoCompaction(record *session.Record) bool {
	if record == nil {
		return true
	}
	return !boolFromMap(record.Metadata.Extra, autoCompactionDisabledKey)
}

// allowsAutoCompactionForThread resolves the thread policy from the live record.
// An unreadable record keeps automatic compaction enabled so a store hiccup
// cannot silently disable summarization.
func (r *RuntimeRouter) allowsAutoCompactionForThread(threadID string) bool {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return true
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, false)
	if err != nil || record == nil {
		return true
	}
	return threadAllowsAutoCompaction(record)
}

// markThreadAutoCompactionDisabled records Rust's
// `compact::AutoCompactionDisabled` thread extension data.
func markThreadAutoCompactionDisabled(record *session.Record) {
	if record == nil {
		return
	}
	record.Metadata.Extra = ensureRecordExtra(record.Metadata.Extra)
	record.Metadata.Extra[autoCompactionDisabledKey] = true
}
