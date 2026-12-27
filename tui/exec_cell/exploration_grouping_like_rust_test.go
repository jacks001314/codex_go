package execcell

import (
	"strings"
	"testing"
	"time"

	"codex_go/tui"
)

func explorationRead(id string, name string, exitCode int) ExecCall {
	return ExecCall{
		CallID:  id,
		Command: []string{"bash", "-lc", "cat " + name},
		Parsed:  []ParsedCommand{{Kind: ParsedRead, Name: name}},
		Output:  &CommandOutput{ExitCode: intPtr(exitCode)},
		Source:  ExecSourceAgent,
	}
}

// Mirrors Rust #46487: adjacent reads collapse into one summary with unique
// names, and a failed read breaks the group so it stays separate.
func TestExecCellExploringGroupsReadsAndBreaksOnFailureLikeRust(t *testing.T) {
	cell := ExecCell{Calls: []ExecCall{
		explorationRead("a", "a.txt", 0),
		explorationRead("b", "b.txt", 0),
	}}
	display := strings.Join(cell.DisplayLines(80), "\n")
	if !strings.Contains(display, "Read a.txt, b.txt") {
		t.Fatalf("reads were not grouped: %q", display)
	}
	if strings.Count(display, "Read ") != 1 {
		t.Fatalf("grouped reads rendered more than once: %q", display)
	}

	broken := ExecCell{Calls: []ExecCall{
		explorationRead("a", "a.txt", 0),
		explorationRead("b", "b.txt", 1),
		explorationRead("c", "c.txt", 0),
	}}
	display = strings.Join(broken.DisplayLines(80), "\n")
	if strings.Contains(display, "a.txt, b.txt") || strings.Contains(display, "b.txt, c.txt") {
		t.Fatalf("a failed read stayed inside a read summary: %q", display)
	}
	if !strings.Contains(display, "Read a.txt") || !strings.Contains(display, "Read b.txt (exit 1)") || !strings.Contains(display, "Read c.txt") {
		t.Fatalf("failed read grouping = %q", display)
	}
}

// Mirrors Rust #46487: search exit 1 and compound-command outcomes carry their
// exit code on the call's last line.
func TestExecCellExploringAnnotatesExitCodesLikeRust(t *testing.T) {
	search := ExecCell{Calls: []ExecCall{{
		CallID:  "search-1",
		Command: []string{"bash", "-lc", "rg TODO"},
		Parsed:  []ParsedCommand{{Kind: ParsedSearch, Query: "TODO"}},
		Output:  &CommandOutput{ExitCode: intPtr(1)},
		Source:  ExecSourceAgent,
	}}}
	display := strings.Join(search.DisplayLines(80), "\n")
	if !strings.Contains(display, "Search TODO (exit 1)") {
		t.Fatalf("search exit annotation = %q", display)
	}

	compound := ExecCell{Calls: []ExecCall{{
		CallID:  "compound-1",
		Command: []string{"bash", "-lc", "ls dir; rg TODO"},
		Parsed: []ParsedCommand{
			{Kind: ParsedListFiles, Cmd: "ls", Path: "dir"},
			{Kind: ParsedSearch, Query: "TODO"},
		},
		Output: &CommandOutput{ExitCode: intPtr(2)},
		Source: ExecSourceAgent,
	}}}
	display = strings.Join(compound.DisplayLines(80), "\n")
	if !strings.Contains(display, "List dir") || !strings.Contains(display, "Search TODO (command exit 2)") {
		t.Fatalf("compound exit annotation = %q", display)
	}
	if strings.Contains(display, "List dir (command exit 2)") {
		t.Fatalf("a compound command annotated more than its last action: %q", display)
	}
}

func explorationDeclined(id, command string) ExecCall {
	return ExecCall{
		CallID:   id,
		Command:  []string{"bash", "-lc", command},
		Parsed:   []ParsedCommand{{Kind: ParsedRead, Name: command}},
		Output:   &CommandOutput{ExitCode: nil},
		Source:   ExecSourceAgent,
		Duration: durationPtr(time.Second),
	}
}

func durationPtr(duration time.Duration) *time.Duration { return &duration }

// Mirrors Rust #70397: declined calls are rendered without a sentinel exit and
// count separately from nonzero exits in compact exploration summaries.
func TestExecCellDeclinedExplorationLikeRust(t *testing.T) {
	single := ExecCell{Calls: []ExecCall{{
		CallID:  "declined",
		Command: []string{"bash", "-lc", "cat private.txt"},
		Parsed:  []ParsedCommand{{Kind: ParsedRead, Name: "private.txt"}},
		Output:  &CommandOutput{ExitCode: nil},
		Source:  ExecSourceAgent,
	}}}
	display := strings.Join(single.DisplayLines(80), "\n")
	if !strings.Contains(display, "Declined") || !strings.Contains(display, "cat private.txt") {
		t.Fatalf("single declined display = %q", display)
	}
	if strings.Contains(display, "Exited (status") || strings.Contains(display, "(no output)") {
		t.Fatalf("declined command rendered as a process failure: %q", display)
	}
	transcript := strings.Join(single.TranscriptLines(80), "\n")
	if !strings.Contains(transcript, "Declined") || strings.Contains(transcript, "✗") {
		t.Fatalf("declined transcript = %q", transcript)
	}
	if got := single.ToolCallLabels(); len(got) != 1 || got[0] != "Declined cat private.txt" {
		t.Fatalf("declined labels = %#v", got)
	}
	if single.DeclinedCount() != 1 || single.ToolCallSummaryClass() != tui.ToolCallSummaryNone {
		t.Fatalf("declined metadata count=%d class=%v", single.DeclinedCount(), single.ToolCallSummaryClass())
	}

	read := explorationRead("read", "first.txt", 0)
	missing := explorationRead("missing", "missing.txt", 1)
	later := explorationRead("later", "later.txt", 0)
	search := ExecCall{CallID: "search", Command: []string{"bash", "-lc", "rg absent ."}, Parsed: []ParsedCommand{{Kind: ParsedSearch, Query: "absent"}}, Output: &CommandOutput{ExitCode: intPtr(1)}, Source: ExecSourceAgent}
	errorCall := ExecCall{CallID: "error", Command: []string{"bash", "-lc", "rg text missing.txt"}, Parsed: []ParsedCommand{{Kind: ParsedSearch, Query: "text", Path: "missing.txt"}}, Output: &CommandOutput{ExitCode: intPtr(2)}, Source: ExecSourceAgent}
	compound := ExecCall{CallID: "compound", Command: []string{"bash", "-lc", "cat existing.txt && rg absent ."}, Parsed: []ParsedCommand{{Kind: ParsedRead, Name: "existing.txt"}, {Kind: ParsedSearch, Query: "absent"}}, Output: &CommandOutput{ExitCode: intPtr(1)}, Source: ExecSourceAgent}
	declined := explorationDeclined("declined", "cat private.txt")
	group := ExecCell{Calls: []ExecCall{read, missing, later, search, errorCall, compound, declined}}
	full := strings.Join(group.DisplayLines(80), "\n")
	if !strings.Contains(full, "Read missing.txt (exit 1)") || !strings.Contains(full, "Declined cat private.txt") {
		t.Fatalf("full mixed exploration = %q", full)
	}
	if strings.Contains(full, "Exited (status") {
		t.Fatalf("exploration leaked a command outcome label: %q", full)
	}
	rows := group.CompactDisplayLinesWithTheme(24, "")
	if len(rows) != tui.PreviewLines+1 {
		t.Fatalf("compact mixed exploration rows = %#v", rows)
	}
	if rows[0] != "• 4 nonzero · 1 declined" {
		t.Fatalf("compact mixed exploration header = %q", rows[0])
	}
	if len(rows) < 2 || !strings.Contains(rows[1], "Read first.txt") {
		t.Fatalf("compact mixed exploration rows = %#v", rows)
	}
	// A mixed compact summary should keep both counts when the natural header
	// overflows the narrow width and never leak a process outcome label.
	for _, row := range rows {
		if strings.Contains(row, "Exited (status") {
			t.Fatalf("compact exploration leaked process failure label: %q", row)
		}
	}

	allDeclined := ExecCell{Calls: []ExecCall{explorationDeclined("d1", "cat a.txt"), explorationDeclined("d2", "cat b.txt")}}
	if got := allDeclined.DisplayLines(80)[0]; got != "• Declined" {
		t.Fatalf("all-declined exploration heading = %q", got)
	}
}

func TestExecCellMarkFailedSkipsDeclinedLikeRust(t *testing.T) {
	cell := ExecCell{Calls: []ExecCall{{CallID: "declined", Declined: true, Source: ExecSourceAgent}}}
	cell.MarkFailed()
	if cell.Calls[0].Output != nil || !cell.Calls[0].IsDeclined() {
		t.Fatalf("MarkFailed changed declined call = %#v", cell.Calls[0])
	}
}
