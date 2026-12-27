package execcell

import (
	"strings"
	"testing"
	"time"

	"codex_go/tui"
	"codex_go/utils"
)

func TestAppendOutputKeepsBoundedTail(t *testing.T) {
	cell := NewExecCell(ExecCall{CallID: "call"}, false)
	chunk := strings.Repeat("x", MaxLiveOutputBytes+32)
	if !cell.AppendOutput("call", chunk) {
		t.Fatal("append failed")
	}
	output := cell.Calls[0].Output
	if len(output.AggregatedOutput) != MaxLiveOutputBytes || !output.LiveOutputTruncated {
		t.Fatalf("output len=%d truncated=%v", len(output.AggregatedOutput), output.LiveOutputTruncated)
	}
}

func TestExecCellModelLifecycle(t *testing.T) {
	start := time.Unix(0, 0)
	cell := NewExecCell(ExecCall{
		CallID:    "read-1",
		Command:   []string{"cat", "README.md"},
		Parsed:    []ParsedCommand{{Kind: ParsedRead, Name: "README.md"}},
		Source:    ExecSourceAgent,
		StartTime: &start,
	}, false)
	if !cell.IsExploringCell() || !cell.IsActive() || cell.ShouldFlush() {
		t.Fatalf("initial cell = %#v", cell)
	}

	next, ok := cell.WithAddedCall("search-1", []string{"rg", "TODO"}, []ParsedCommand{{Kind: ParsedSearch, Query: "TODO"}}, ExecSourceAgent, "")
	if !ok || len(next.Calls) != 2 {
		t.Fatalf("WithAddedCall = %#v ok=%v", next, ok)
	}
	if _, ok := next.WithAddedCall("run-1", []string{"go", "test"}, []ParsedCommand{{Kind: ParsedUnknown, Cmd: "go test"}}, ExecSourceAgent, ""); ok {
		t.Fatal("non-exploring call joined exploring cell")
	}

	if !next.AppendOutput("search-1", "chunk") || next.Calls[1].Output.AggregatedOutput != "chunk" {
		t.Fatalf("append output = %#v", next.Calls[1].Output)
	}
	duration := 2 * time.Second
	if !next.CompleteCall("search-1", CommandOutput{ExitCode: intPtr(0)}, duration) {
		t.Fatal("CompleteCall returned false")
	}
	if next.Calls[1].Output == nil || next.Calls[1].Duration == nil || next.Calls[1].StartTime != nil {
		t.Fatalf("completed call = %#v", next.Calls[1])
	}
	if next.CompleteCall("missing", CommandOutput{}, duration) {
		t.Fatal("missing CompleteCall returned true")
	}

	next.MarkFailed()
	if next.Calls[0].Output == nil || next.Calls[0].Output.ExitCode == nil || *next.Calls[0].Output.ExitCode != 1 {
		t.Fatalf("MarkFailed = %#v", next.Calls[0])
	}
}

func TestOutputLinesTruncatesWithTranscriptHint(t *testing.T) {
	output := &CommandOutput{
		ExitCode:         intPtr(0),
		AggregatedOutput: "1\n2\n3\n4\n5\n6\n7\n",
	}
	lines := OutputLinesFor(output, OutputLinesParams{LineLimit: 2})
	if lines.Omitted == nil || *lines.Omitted != 3 {
		t.Fatalf("omitted = %#v", lines.Omitted)
	}
	joined := strings.Join(lines.Lines, "\n")
	if !strings.Contains(joined, "… +3 lines (ctrl+t to view transcript)") {
		t.Fatalf("output lines:\n%s", joined)
	}
	if got := OutputLinesFor(&CommandOutput{ExitCode: intPtr(0), AggregatedOutput: "ok"}, OutputLinesParams{OnlyErr: true}); len(got.Lines) != 0 {
		t.Fatalf("OnlyErr success output = %#v", got)
	}
}

func TestOutputLinesNormalizesPowerShellCRLF(t *testing.T) {
	lines := OutputLinesFor(&CommandOutput{AggregatedOutput: "alpha\r\nbeta\r\n"}, OutputLinesParams{LineLimit: 5})
	if got := strings.Join(lines.Lines, "|"); got != "alpha|beta" {
		t.Fatalf("CRLF output = %q, want alpha|beta", got)
	}
}

func TestExecCellDisplayAndTranscript(t *testing.T) {
	duration := time.Second
	cell := NewExecCell(ExecCall{
		CallID:  "call-1",
		Command: []string{"bash", "-lc", "echo hello"},
		Output: &CommandOutput{
			ExitCode:         intPtr(0),
			AggregatedOutput: "hello\n",
			FormattedOutput:  "hello\n",
		},
		Source:   ExecSourceUserShell,
		Duration: &duration,
	}, false)
	display := strings.Join(cell.DisplayLines(80), "\n")
	if !strings.Contains(display, "• You ran echo hello") || !strings.Contains(display, "└ hello") {
		t.Fatalf("display:\n%s", display)
	}
	transcript := strings.Join(cell.TranscriptLines(80), "\n")
	if !strings.Contains(transcript, "$ echo hello") || !strings.Contains(transcript, "✓ - 1s") {
		t.Fatalf("transcript:\n%s", transcript)
	}
	if !cell.ShouldFlush() {
		t.Fatal("completed non-exploring cell should flush")
	}

	if got := StripShellCommand([]string{"pwsh", "-NoProfile", "-Command", "Get-ChildItem"}); got != "Get-ChildItem" {
		t.Fatalf("powershell strip = %q", got)
	}
	if got := StripShellCommand([]string{"fish", "-lc", "echo hello"}); got != "fish -lc 'echo hello'" {
		t.Fatalf("fish should not be stripped like Rust tui exec display: %q", got)
	}
	if got := StripShellCommand([]string{"foo", "bar baz", "weird&stuff"}); got != "foo 'bar baz' 'weird&stuff'" {
		t.Fatalf("fallback quoting = %q", got)
	}
}

func TestExecCellDisplayMatchesRustContinuationAndOutputLayout(t *testing.T) {
	cell := NewExecCell(ExecCall{
		CallID:  "call-1",
		Command: []string{"pwsh", "-NoProfile", "-Command", "Get-NetIPConfiguration | Format-List InterfaceAlias,InterfaceIndex,NetProfile.Name,IPv4Address,IPv6Address,IPv4DefaultGateway,IPv6DefaultGateway,DNSServer; Get-NetAdapter | Format-Table -AutoSize Name,InterfaceDescription,Status,MacAddress,LinkSpeed"},
		Output: &CommandOutput{
			ExitCode:         intPtr(0),
			AggregatedOutput: "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\neleven\n",
		},
		Source: ExecSourceAgent,
	}, false)

	clean := strings.Split(utils.StripANSI(strings.Join(cell.DisplayLinesWithTheme(72, "dracula"), "\n")), "\n")
	if len(clean) == 0 || !strings.HasPrefix(clean[0], "• Ran ") {
		t.Fatalf("Rust-style command header missing: %#v", clean)
	}
	continuations := 0
	outputRows := 0
	for _, line := range clean[1:] {
		if strings.HasPrefix(line, "  │ ") {
			continuations++
		}
		if strings.HasPrefix(line, "  └ ") || strings.HasPrefix(line, "    ") {
			outputRows++
		}
	}
	if continuations != 3 {
		t.Fatalf("expected two command continuations plus one ellipsis, got %d: %#v", continuations, clean)
	}
	if outputRows > ToolCallMaxLines {
		t.Fatalf("output rows = %d, want at most %d: %#v", outputRows, ToolCallMaxLines, clean)
	}
	if !strings.Contains(strings.Join(clean, "\n"), tui.TranscriptDisclosureHint()) {
		t.Fatalf("truncated output should advertise transcript: %#v", clean)
	}
}

// Rust's alternate-screen transcript uses exec_cell::compact for a single
// command: only the first source line is shown, a multi-line command gets a
// trailing ellipsis, and overlong headers clip instead of wrapping.
func TestExecCellCompactDisplayKeepsOneHeaderRowLikeRust(t *testing.T) {
	cell := NewExecCell(ExecCall{
		CallID:  "call-1",
		Command: []string{"bash", "-lc", "printf 'first row'\nprintf 'second row'"},
		Output: &CommandOutput{
			ExitCode:         intPtr(0),
			AggregatedOutput: "first row\nsecond row\n",
		},
		Source: ExecSourceAgent,
	}, false)

	lines := cell.CompactDisplayLinesWithTheme(80, "dracula")
	clean := strings.Split(utils.StripANSI(strings.Join(lines, "\n")), "\n")
	if len(clean) < 2 {
		t.Fatalf("compact display lost output rows: %#v", clean)
	}
	if got := clean[0]; !strings.HasPrefix(got, "\u2022 Ran ") || !strings.HasSuffix(got, " …") {
		t.Fatalf("compact header = %q, want a clipped first line with ellipsis", got)
	}
	if strings.Contains(clean[0], "\u2502") || strings.Contains(clean[0], "second row") {
		t.Fatalf("compact header wrapped or leaked the second source line: %q", clean[0])
	}

	long := NewExecCell(ExecCall{
		CallID:  "call-2",
		Command: []string{"bash", "-lc", strings.Repeat("abcdef", 20)},
		Source:  ExecSourceAgent,
	}, false)
	header := long.CompactDisplayLinesWithTheme(32, "dracula")[0]
	if width := tui.DisplayWidth(utils.StripANSI(header)); width > 32 {
		t.Fatalf("compact header width = %d, want <= 32: %q", width, utils.StripANSI(header))
	}
	if !strings.HasSuffix(utils.StripANSI(header), "…") {
		t.Fatalf("overlong compact header = %q, want ellipsis", utils.StripANSI(header))
	}
}

// Rust #46680: syntax-highlighted diff/output text keeps its foreground colors
// instead of being wrapped in the dim SGR.
func TestExecCellDoesNotDimSyntaxHighlightedOutputLikeRust(t *testing.T) {
	cell := NewExecCell(ExecCall{
		CallID:  "call-1",
		Command: []string{"git", "diff"},
		Output: &CommandOutput{
			ExitCode:         intPtr(0),
			AggregatedOutput: "\x1b[31m+red line\x1b[0m\nplain line\n",
		},
		Source: ExecSourceUserShell,
	}, false)
	lines := cell.DisplayLinesWithTheme(80, "dracula")
	sawStyled, sawPlainDim := false, false
	for _, line := range lines {
		if strings.Contains(line, "+red line") {
			sawStyled = true
			if strings.Contains(line, ansiDim) {
				t.Fatalf("syntax-highlighted line was dimmed: %q", line)
			}
		}
		if strings.Contains(line, "plain line") && strings.Contains(line, ansiDim) {
			sawPlainDim = true
		}
	}
	if !sawStyled || !sawPlainDim {
		t.Fatalf("styled=%v plainDim=%v lines=%#v", sawStyled, sawPlainDim, lines)
	}
}

// Mirrors Rust #46492: agent command output uses the shared three-row preview,
// so the visible rows are bounded and the hidden logical lines are counted, while
// the transcript keeps the full output.
func TestExecCellDisplayUsesSharedThreeRowPreviewLikeRust(t *testing.T) {
	cell := NewExecCell(ExecCall{
		CallID:  "call-1",
		Command: []string{"bash", "-lc", "run"},
		Output: &CommandOutput{
			ExitCode:         intPtr(0),
			AggregatedOutput: "one\ntwo\nthree\nfour\nfive\nsix\n",
			FormattedOutput:  "one\ntwo\nthree\nfour\nfive\nsix\n",
		},
		Source: ExecSourceAgent,
	}, false)

	clean := utils.StripANSI(strings.Join(cell.DisplayLines(80), "\n"))
	if !strings.Contains(clean, "+3 lines ("+tui.TranscriptDisclosureHint()+")") {
		t.Fatalf("preview should report three hidden lines: %q", clean)
	}
	outputRows := 0
	for _, line := range strings.Split(clean, "\n")[1:] {
		if strings.HasPrefix(line, "  \u2514 ") || strings.HasPrefix(line, "    ") {
			outputRows++
		}
	}
	if want := tui.PreviewLines + 1; outputRows != want {
		t.Fatalf("output rows = %d, want %d (three preview rows plus the marker): %q", outputRows, want, clean)
	}

	transcript := strings.Join(cell.TranscriptLines(80), "\n")
	for _, line := range []string{"one", "two", "three", "four", "five", "six"} {
		if !strings.Contains(transcript, line) {
			t.Fatalf("transcript dropped %q: %q", line, transcript)
		}
	}
	if strings.Contains(transcript, tui.TranscriptDisclosureHint()) {
		t.Fatalf("transcript should not advertise a truncated preview: %q", transcript)
	}
}

func TestExecCellDisplayWithThemeHighlightsCommandAndKeepsRawPlain(t *testing.T) {
	duration := time.Second
	cell := NewExecCell(ExecCall{
		CallID:  "call-1",
		Command: []string{"bash", "-lc", "echo 'hello'"},
		Output: &CommandOutput{
			ExitCode:         intPtr(0),
			AggregatedOutput: "hello\n",
			FormattedOutput:  "hello\n",
		},
		Source:   ExecSourceAgent,
		Duration: &duration,
	}, false)

	display := strings.Join(cell.DisplayLinesWithTheme(80, "dracula"), "\n")
	if !strings.Contains(display, "\x1b[") {
		t.Fatalf("themed display should include ANSI styling:\n%q", display)
	}
	clean := utils.StripANSI(display)
	if !strings.Contains(clean, "Ran echo 'hello'") || !strings.Contains(clean, "hello") {
		t.Fatalf("stripped themed display lost content:\n%s", clean)
	}
	raw := strings.Join(cell.RawLines(), "\n")
	if strings.Contains(raw, "\x1b[") {
		t.Fatalf("raw lines should stay unstyled:\n%q", raw)
	}
}

func TestExecCellExploringDisplayKeepsLongURLIntact(t *testing.T) {
	urlLike := "example.test/api/v1/projects/alpha-team/releases/2026-02-17/builds/1234567890/artifacts/reports/performance/summary/detail/with/a/very/long/path"
	cell := NewExecCell(ExecCall{
		CallID: "search",
		Parsed: []ParsedCommand{{
			Kind:  ParsedSearch,
			Query: urlLike,
		}},
		Source: ExecSourceAgent,
	}, false)
	rendered := cell.DisplayLines(36)
	count := 0
	for _, line := range rendered {
		if strings.Contains(line, urlLike) {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected full URL-like query once, got %d lines=%#v", count, rendered)
	}
}

func TestUnifiedExecInteractionFormatting(t *testing.T) {
	input := strings.Repeat("x", 100) + "\n`"
	summary := SummarizeInteractionInput(input)
	if !strings.HasSuffix(summary, "...") || strings.Contains(summary, "\n") || strings.Contains(summary, "`") {
		t.Fatalf("summary = %q", summary)
	}
	waited := FormatUnifiedExecInteraction([]string{"bash", "-lc", "python server.py"}, "")
	if waited != "Waited for `python server.py`" {
		t.Fatalf("waited = %q", waited)
	}
	interacted := FormatUnifiedExecInteraction([]string{"bash", "-lc", "python server.py"}, "q")
	if interacted != "Interacted with `python server.py`, sent `q`" {
		t.Fatalf("interacted = %q", interacted)
	}
	zsh := FormatUnifiedExecInteraction([]string{"zsh", "-c", "echo hi"}, "")
	if zsh != "Waited for `echo hi`" {
		t.Fatalf("zsh interaction = %q", zsh)
	}
	powershell := FormatUnifiedExecInteraction([]string{"pwsh", "-NoProfile", "-Command", "Get-ChildItem"}, "")
	if powershell != "Waited for `pwsh -NoProfile -Command Get-ChildItem`" {
		t.Fatalf("powershell interaction should use Rust join fallback: %q", powershell)
	}
}

func TestExecCellNonExploringCommandsRenderIndividuallyLikeRust(t *testing.T) {
	cell := NewExecCell(ExecCall{
		CallID:  "call-first",
		Command: []string{"bash", "-lc", "printf first"},
		Source:  ExecSourceAgent,
	}, false)
	if !cell.CompleteCall("call-first", CommandOutput{ExitCode: intPtr(0), AggregatedOutput: "first\n", FormattedOutput: "first\n"}, time.Second) {
		t.Fatal("first CompleteCall failed")
	}
	// Rust #41893: a completed non-exploring command flushes and renders on its
	// own; it never accumulates into a compact summary with the next command.
	if !cell.ShouldFlush() {
		t.Fatal("a completed non-exploring cell must flush")
	}
	if _, ok := cell.WithAddedCall("call-second", []string{"bash", "-lc", "printf second"}, nil, ExecSourceAgent, ""); ok {
		t.Fatal("a second command must not join a non-exploring cell")
	}
	display := strings.Join(cell.DisplayLines(80), "\n")
	if !strings.Contains(display, "printf first") || strings.Contains(display, "Ran 1 command") {
		t.Fatalf("completed command display:\n%s", display)
	}
}

// Rust #46487: adjacent read/list/search calls stay grouped, including after a
// failed read, and never flush while the group is exploring.
func TestExecCellExploringGroupStaysOpenLikeRust(t *testing.T) {
	cell := NewExecCell(ExecCall{
		CallID:  "read-1",
		Command: []string{"bash", "-lc", "cat README.md"},
		Parsed:  []ParsedCommand{{Kind: ParsedRead, Name: "README.md"}},
		Source:  ExecSourceAgent,
	}, false)
	if !cell.CompleteCall("read-1", CommandOutput{ExitCode: intPtr(1), AggregatedOutput: "missing\n"}, time.Second) {
		t.Fatal("CompleteCall failed")
	}
	if cell.ShouldFlush() {
		t.Fatal("exploration stays open after a failed read")
	}
	next, ok := cell.WithAddedCall("search-1", []string{"bash", "-lc", "rg TODO"}, []ParsedCommand{{Kind: ParsedSearch, Query: "TODO"}}, ExecSourceAgent, "")
	if !ok {
		t.Fatal("an adjacent search must join the exploring group")
	}
	if len(next.Calls) != 2 {
		t.Fatalf("exploring calls = %d, want 2", len(next.Calls))
	}
	display := strings.Join(next.DisplayLines(80), "\n")
	if !strings.Contains(display, "Exploring") || !strings.Contains(display, "Read README.md") || !strings.Contains(display, "Search TODO") {
		t.Fatalf("active exploring group display:\n%s", display)
	}
	if !next.CompleteCall("search-1", CommandOutput{ExitCode: intPtr(0)}, time.Second) {
		t.Fatal("search CompleteCall failed")
	}
	if next.ShouldFlush() {
		t.Fatal("a completed exploring group stays grouped for adjacent calls")
	}
	if display = strings.Join(next.DisplayLines(80), "\n"); !strings.Contains(display, "Explored") {
		t.Fatalf("completed exploring group display:\n%s", display)
	}
}

// Mirrors Rust #48761: the compact activity marker keeps the shortcut hint only
// while it fits the available width.
func TestExecCellDropsDisclosureHintWhenItDoesNotFitLikeRust(t *testing.T) {
	cell := NewExecCell(ExecCall{
		CallID:  "call-hint",
		Command: []string{"bash", "-lc", "run"},
		Output: &CommandOutput{
			ExitCode:         intPtr(0),
			AggregatedOutput: "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\n",
			FormattedOutput:  "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\n",
		},
		Source: ExecSourceAgent,
	}, false)
	wide := strings.Join(cell.DisplayLinesWithTheme(120, "dracula"), "\n")
	if !strings.Contains(wide, "+7 lines ("+tui.TranscriptHint+")") {
		t.Fatalf("wide render lost the transcript hint: %q", wide)
	}
	narrow := strings.Join(cell.DisplayLinesWithTheme(16, "dracula"), "\n")
	if strings.Contains(narrow, "to view transcript") {
		t.Fatalf("narrow render kept the transcript hint: %q", narrow)
	}
	if !strings.Contains(narrow, "+7 lines") {
		t.Fatalf("narrow render lost the hidden-line count: %q", narrow)
	}
}

// Mirrors Rust #54433: a nonzero exit is reported with the neutral compact
// label and the red marker is gone, while a zero exit keeps the green marker
// and the plain "Ran" label.
func TestExecCellNonzeroExitUsesNeutralCompactLabelLikeRust(t *testing.T) {
	const ansiRed = "\x1b[1;31m"
	const ansiGreen = "\x1b[1;32m"

	failed := NewExecCell(ExecCall{
		CallID:  "call-1",
		Command: []string{"bash", "-lc", "echo output"},
		Output: &CommandOutput{
			ExitCode:         intPtr(1),
			AggregatedOutput: "boom\n",
			FormattedOutput:  "boom\n",
		},
		Source: ExecSourceAgent,
	}, false)

	display := strings.Join(failed.DisplayLinesWithTheme(80, "dracula"), "\n")
	clean := utils.StripANSI(display)
	if !strings.Contains(clean, "Exited (status 1) echo output") {
		t.Fatalf("nonzero exit label = %q, want the neutral status label", clean)
	}
	if strings.Contains(clean, "Failed (exit") {
		t.Fatalf("nonzero exit still uses the old label: %q", clean)
	}
	if strings.Contains(display, ansiRed) {
		t.Fatalf("nonzero exit marker kept the red styling: %q", display)
	}

	ok := NewExecCell(ExecCall{
		CallID:  "call-2",
		Command: []string{"bash", "-lc", "echo output"},
		Output: &CommandOutput{
			ExitCode:         intPtr(0),
			AggregatedOutput: "ok\n",
			FormattedOutput:  "ok\n",
		},
		Source: ExecSourceAgent,
	}, false)

	okDisplay := strings.Join(ok.DisplayLinesWithTheme(80, "dracula"), "\n")
	if !strings.Contains(utils.StripANSI(okDisplay), "Ran echo output") {
		t.Fatalf("zero exit label changed: %q", okDisplay)
	}
	if !strings.Contains(okDisplay, ansiGreen) {
		t.Fatalf("zero exit marker lost the green styling: %q", okDisplay)
	}
}

// Mirrors Rust #54433: the compact exploration summary reports the neutral count
// of nonzero exits (singular and plural) and keeps the header plus the shared
// three-row detail budget.
func TestExecCellExploringSummaryUsesNeutralNonzeroExitCountsLikeRust(t *testing.T) {
	readCall := func(id string, code int) ExecCall {
		return ExecCall{
			CallID:  id,
			Command: []string{"bash", "-lc", "cat " + id},
			Parsed:  []ParsedCommand{{Kind: ParsedRead, Name: id + ".txt"}},
			Output:  &CommandOutput{ExitCode: intPtr(code)},
			Source:  ExecSourceAgent,
		}
	}

	full := strings.Join(ExecCell{Calls: []ExecCall{readCall("first", 1), readCall("second", 0)}}.DisplayLines(80), "\n")
	if strings.Contains(full, "nonzero exit") {
		t.Fatalf("full exploration display should not carry the compact count: %q", full)
	}
	if !strings.Contains(full, "Read first.txt (exit 1)") || !strings.Contains(full, "Read second.txt") {
		t.Fatalf("full exploration display = %q", full)
	}

	singular := strings.Join(ExecCell{Calls: []ExecCall{readCall("first", 1), readCall("second", 0)}}.CompactDisplayLinesWithTheme(80, ""), "\n")
	if !strings.Contains(singular, "\u00b7 1 nonzero exit") {
		t.Fatalf("singular nonzero exit summary = %q", singular)
	}
	if strings.Contains(singular, "nonzero exits") {
		t.Fatalf("one nonzero exit must not render the plural label: %q", singular)
	}
	if strings.Contains(singular, "failed") {
		t.Fatalf("exploration summary kept the old failure label: %q", singular)
	}

	plural := ExecCell{Calls: []ExecCall{readCall("a", 1), readCall("b", 1), readCall("c", 1), readCall("d", 1)}}
	rows := plural.CompactDisplayLinesWithTheme(80, "")
	got := strings.Join(rows, "\n")
	if !strings.Contains(got, "\u00b7 4 nonzero exits") {
		t.Fatalf("plural nonzero exit summary = %q", got)
	}
	if len(rows) != tui.PreviewLines+1 {
		t.Fatalf("exploration preview rows = %d, want %d (header plus the shared detail budget): %#v", len(rows), tui.PreviewLines+1, rows)
	}
	if !strings.HasPrefix(got, "\u2022 Explored \u00b7 4 nonzero exits") {
		t.Fatalf("exploration header = %q, want the count appended to the header", strings.SplitN(got, "\n", 2)[0])
	}
}

// TestActiveExecCellSpinsWhileRunningLikeRust covers exec_cell::render: an
// in-flight call uses the activity marker (blinking bullet, or the static
// bullet under reduced motion) instead of a frozen outcome glyph.
func TestActiveExecCellSpinsWhileRunningLikeRust(t *testing.T) {
	restore := tui.SetStdoutColorLevelForTest(tui.ColorANSI16)
	defer restore()
	start := time.Now().Add(-700 * time.Millisecond)
	cell := NewExecCell(ExecCall{
		CallID:    "run-1",
		Command:   []string{"echo", "done"},
		Source:    ExecSourceAgent,
		StartTime: &start,
	}, true)
	if got := cell.DisplayLines(80)[0]; !strings.HasPrefix(got, "\u25e6 Running echo done") {
		t.Fatalf("active marker = %q, want the off-phase activity glyph", got)
	}
	cell.AnimationsEnabled = false
	// Reduced motion keeps the static bullet (ReducedMotionIndicator::StaticBullet).
	if got := cell.DisplayLines(80)[0]; !strings.HasPrefix(got, "\u2022 Running echo done") {
		t.Fatalf("reduced-motion marker = %q", got)
	}
}

// TestUnifiedExecCommandClassificationLikeRust covers
// chatwidget::exec_state::is_standard_tool_call / is_unified_exec_source.
func TestUnifiedExecCommandClassificationLikeRust(t *testing.T) {
	if IsStandardToolCall(nil) || IsStandardToolCall([]ParsedCommand{{Kind: ParsedUnknown, Cmd: "powershell -NoProfile"}}) {
		t.Fatal("unknown actions must not count as standard tool calls")
	}
	if !IsStandardToolCall([]ParsedCommand{{Kind: ParsedRead, Name: "README.md"}}) {
		t.Fatal("read actions must count as standard tool calls")
	}
	if !IsUnifiedExecSource(ExecSourceUnifiedExecStartup) || !IsUnifiedExecSource(ExecSourceUnifiedExecInteraction) {
		t.Fatal("unified exec lifecycle sources must be recognized")
	}
	if IsUnifiedExecSource(ExecSourceAgent) || IsUnifiedExecSource(ExecSourceUserShell) {
		t.Fatal("agent and user-shell sources are not unified exec")
	}
}
