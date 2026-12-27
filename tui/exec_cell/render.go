package execcell

import (
	"strconv"
	"strings"
	"time"

	"codex_go/shell"
	"codex_go/tui"
	"codex_go/utils"
)

// Rust parity: codex-rs/tui/src/exec_cell/render.rs.

const (
	ToolCallMaxLines          = 5
	UserShellToolCallMaxLines = 50
	maxInteractionPreview     = 80
	commandContinuationLines  = 2
	ansiReset                 = "\x1b[0m"
	ansiBold                  = "\x1b[1m"
	ansiDim                   = "\x1b[2m"
	ansiGreenBold             = "\x1b[1;32m"
)

type OutputLinesParams struct {
	LineLimit        int
	OnlyErr          bool
	IncludeAnglePipe bool
	IncludePrefix    bool
}

type OutputLines struct {
	Lines   []string
	Omitted *int
}

func NewActiveExecCommand(callID string, command []string, parsed []ParsedCommand, source ExecCommandSource, interactionInput string, animationsEnabled bool) ExecCell {
	now := time.Now()
	return NewExecCell(ExecCall{
		CallID:           callID,
		Command:          append([]string(nil), command...),
		Parsed:           append([]ParsedCommand(nil), parsed...),
		Source:           source,
		StartTime:        &now,
		InteractionInput: interactionInput,
	}, animationsEnabled)
}

func OutputLinesFor(output *CommandOutput, params OutputLinesParams) OutputLines {
	if output == nil || (params.OnlyErr && output.ExitCode != nil && *output.ExitCode == 0) {
		return OutputLines{}
	}
	lineLimit := params.LineLimit
	if lineLimit <= 0 {
		lineLimit = ToolCallMaxLines
	}
	sourceLines := splitCommandOutputLines(output.AggregatedOutput)
	total := len(sourceLines)
	headEnd := min(total, lineLimit)
	out := []string{}
	for i, raw := range sourceLines[:headEnd] {
		out = append(out, outputPrefix(i, params)+raw)
	}
	showEllipsis := total > 2*lineLimit
	var omitted *int
	if showEllipsis {
		value := total - 2*lineLimit
		omitted = &value
		out = append(out, OutputEllipsisText(value))
	}
	tailStart := headEnd
	if showEllipsis {
		tailStart = total - lineLimit
	}
	for _, raw := range sourceLines[tailStart:] {
		prefix := ""
		if params.IncludePrefix {
			prefix = "    "
		}
		out = append(out, prefix+raw)
	}
	return OutputLines{Lines: out, Omitted: omitted}
}

func (c ExecCell) DisplayLines(width int) []string {
	if c.showExplorationSummary() {
		return c.exploringDisplayLines(width)
	}
	return c.commandDisplayLines(width)
}

func (c ExecCell) DisplayLinesWithTheme(width int, themeID string) []string {
	if strings.TrimSpace(themeID) == "" {
		return c.DisplayLines(width)
	}
	if c.showExplorationSummary() {
		return c.exploringDisplayLines(width)
	}
	return c.commandDisplayLinesWithTheme(width, themeID)
}

// ScrollbackDisplayLinesWithTheme renders a permanent terminal-owned row.
// Rust #64015 labels an unfinished unified-exec launch "Started" because the
// terminal cannot repaint text it has already committed to native scrollback.
func (c ExecCell) ScrollbackDisplayLinesWithTheme(width int, themeID string) []string {
	if c.IsExploringCell() || len(c.Calls) != 1 || c.Calls[0].Source != ExecSourceUnifiedExecStartup || c.Calls[0].Output != nil {
		return c.DisplayLinesWithTheme(width, themeID)
	}
	return commandCallDisplayLinesStyledModeTitle(
		width,
		c.Calls[0],
		themeID,
		strings.TrimSpace(themeID) != "",
		false,
		c.AnimationsEnabled,
		time.Now(),
		"Started",
	)
}

// CompactDisplayLinesWithTheme renders the owned alternate-screen transcript.
// Rust's exec_cell::compact keeps the command header on one row: the first
// source line (plus " …" when the command has more lines) is clipped to the
// cell width with an ellipsis. Inline scrollback keeps the wrapping renderer
// from exec_cell::render.
func (c ExecCell) CompactDisplayLinesWithTheme(width int, themeID string) []string {
	if c.showExplorationSummary() {
		return c.compactExploringDisplayLines(width)
	}
	if len(c.Calls) != 1 || c.Calls[0].IsUserShellCommand() {
		return c.DisplayLinesWithTheme(width, themeID)
	}
	return commandCallDisplayLinesStyledMode(width, c.Calls[0], themeID, strings.TrimSpace(themeID) != "", true, c.AnimationsEnabled, time.Now())
}

// ToolCallLabels returns the output-free invocation descriptions of this cell
// in chronological order (Rust ExecCell::tool_call_labels). User shells are
// excluded and a nonmatching parsed action falls back to the command.
func (c ExecCell) ToolCallLabels() []string {
	labels := make([]string, 0, len(c.Calls))
	for _, call := range c.Calls {
		if call.IsUserShellCommand() {
			continue
		}
		if call.IsDeclined() {
			labels = append(labels, "Declined "+StripShellCommand(call.Command))
			continue
		}
		active := call.Duration == nil
		label := execCallToolCallLabel(call, active)
		if code, ok := call.NonzeroExit(); ok {
			label += " (exit " + strconv.Itoa(code) + ")"
		}
		labels = append(labels, label)
	}
	return labels
}

func execCallToolCallLabel(call ExecCall, active bool) string {
	readVerb, searchVerb, searchFilesVerb, listVerb, runVerb := "Read", "Searched for", "Searched files in", "Listed files in", "Ran"
	if active {
		readVerb, searchVerb, searchFilesVerb, listVerb, runVerb = "Reading", "Searching for", "Searching files in", "Listing files in", "Running"
	}
	if len(call.Parsed) == 1 {
		parsed := call.Parsed[0]
		switch parsed.Kind {
		case ParsedRead:
			return readVerb + " " + parsed.Name
		case ParsedSearch:
			if parsed.Query != "" {
				target := parsed.Query
				if parsed.Path != "" {
					target += " in " + parsed.Path
				}
				return searchVerb + " " + target
			}
			if parsed.Path != "" {
				return searchFilesVerb + " " + parsed.Path
			}
		case ParsedListFiles:
			target := parsed.Path
			if target == "" {
				target = "."
			}
			return listVerb + " " + target
		}
	}
	return runVerb + " " + StripShellCommand(call.Command)
}

// ToolCallSummaryClass reports completed, successful ExecCells to the
// transcript's explored/ran counters (Rust ToolGroup::index_turn).
func (c ExecCell) ToolCallSummaryClass() tui.ToolCallSummaryClass {
	if len(c.Calls) == 0 || c.IsActive() {
		return tui.ToolCallSummaryNone
	}
	for _, call := range c.Calls {
		if call.Output == nil || call.Output.ExitCode == nil || *call.Output.ExitCode != 0 {
			return tui.ToolCallSummaryNone
		}
	}
	if c.IsExploringCell() {
		return tui.ToolCallSummaryExplored
	}
	return tui.ToolCallSummaryRan
}

// ActivityDisclosure reports the inline detail control for this group. Rust
// parity: ExecCell::activity_disclosure. Exploring groups always expose generic
// details; a completed command reports the retained output lines its compact
// preview hides.
func (c ExecCell) ActivityDisclosure(width int) tui.ActivityDisclosure {
	if c.showExplorationSummary() {
		return tui.ActivityDisclosure{Generic: true}
	}
	if len(c.Calls) != 1 {
		return tui.ActivityDisclosure{}
	}
	call := c.Calls[0]
	if call.IsUserShellCommand() {
		if userShellOutputTruncated(call, width) {
			return tui.ActivityDisclosure{Generic: true}
		}
		return tui.ActivityDisclosure{}
	}
	if !call.IsUnifiedExecInteraction() && call.Output != nil {
		lines := splitCommandOutputLines(call.Output.AggregatedOutput)
		clipped := 0
		for index := max(len(lines)-tui.PreviewLines, 0); index < len(lines); index++ {
			if tui.DisplayWidth(utils.StripANSI(lines[index]))+4 > max(width, 1) {
				clipped++
			}
		}
		if hidden := max(len(lines)-tui.PreviewLines, 0) + clipped; hidden > 0 {
			return tui.ActivityDisclosure{HiddenLines: hidden}
		}
	}
	script := StripShellCommand(call.Command)
	if strings.Contains(script, "\n") {
		return tui.ActivityDisclosure{Generic: true}
	}
	if display := c.DisplayLines(1 << 15); len(display) > 0 &&
		tui.DisplayWidth(utils.StripANSI(display[0])) > max(width, 1) {
		return tui.ActivityDisclosure{Generic: true}
	}
	if call.Output != nil {
		lines := splitCommandOutputLines(call.Output.AggregatedOutput)
		if len(lines) > tui.PreviewLines {
			return tui.ActivityDisclosure{Generic: true}
		}
		for _, line := range lines {
			if tui.DisplayWidth(utils.StripANSI(line))+4 > max(width, 1) {
				return tui.ActivityDisclosure{Generic: true}
			}
		}
	}
	return tui.ActivityDisclosure{}
}

func userShellOutputTruncated(call ExecCall, width int) bool {
	if call.Output == nil {
		return false
	}
	if len(splitCommandOutputLines(call.Output.AggregatedOutput)) > UserShellToolCallMaxLines {
		return true
	}
	for _, line := range callDisplayLines(call, width) {
		plain := utils.StripANSI(line)
		if strings.Contains(plain, "\u2026 +") && strings.Contains(plain, "lines") {
			return true
		}
	}
	return false
}

func callDisplayLines(call ExecCall, width int) []string {
	return commandCallDisplayLinesStyled(width, call, "", false, false, time.Now())
}

func (c ExecCell) TranscriptLines(width int) []string {
	out := []string{}
	for index, call := range c.Calls {
		if index > 0 {
			out = append(out, "")
		}
		script := StripShellCommand(call.Command)
		out = append(out, tui.AdaptiveWrapLine(script, tui.WrapOptions{
			Width:            width,
			InitialIndent:    "$ ",
			SubsequentIndent: "    ",
			BreakWords:       true,
		})...)
		if call.Output != nil && !call.IsUnifiedExecInteraction() {
			out = append(out, splitCommandOutputLines(call.Output.FormattedOutput)...)
		}
		if call.Output != nil {
			if call.IsDeclined() {
				out = append(out, "Declined")
			} else if call.Output.ExitCode != nil && (*call.Output.ExitCode != 0 || call.Duration != nil) {
				code := *call.Output.ExitCode
				result := "✓"
				if code != 0 {
					result = "✗"
					result += " (" + tui.FormatInt(int64(code)) + ")"
				}
				if call.Duration != nil {
					result += " - " + call.Duration.String()
				}
				out = append(out, result)
			} else if call.Duration != nil {
				result := "✓ - " + call.Duration.String()
				out = append(out, result)
			}
		}
	}
	return out
}

// TranscriptLinesWithReasoning renders the expanded transcript, interleaving the
// group's reasoning blocks in transcript order (Rust ExecCell::detailed_lines
// with HistoryRenderMode::Rich, #46565). RawLines stays reasoning-free.
func (c ExecCell) TranscriptLinesWithReasoning(width int, renderReasoning func(tui.ActivityReasoning, int) []string) []string {
	if len(c.Reasoning) == 0 || renderReasoning == nil {
		return c.TranscriptLines(width)
	}
	group := tui.ActivityGroup[ExecCall]{Calls: c.Calls, Reasoning: c.Reasoning}
	return group.TranscriptLines(width, true, func(index int, call ExecCall) []string {
		out := []string{}
		if index > 0 {
			out = append(out, "")
		}
		single := ExecCell{Calls: []ExecCall{call}}
		return append(out, single.TranscriptLines(width)...)
	}, renderReasoning)
}

func (c ExecCell) RawLines() []string {
	return c.TranscriptLines(1 << 15)
}

func (c ExecCell) showExplorationSummary() bool {
	if !c.IsExploringCell() {
		return false
	}
	return !(len(c.Calls) == 1 && c.Calls[0].IsDeclined())
}

func (c ExecCell) exploringDisplayLines(width int) []string {
	title := "Explored"
	if c.IsActive() {
		title = "Exploring"
	} else if c.DeclinedCount() == len(c.Calls) {
		title = "Declined"
	}
	out := []string{"• " + title}
	appendEntry := func(label string, body string) {
		out = append(out, tui.AdaptiveWrapLine(body, tui.WrapOptions{
			Width:            width,
			InitialIndent:    "  └ " + label + " ",
			SubsequentIndent: "    ",
			BreakWords:       true,
		})...)
	}
	for index := 0; index < len(c.Calls); {
		call := c.Calls[index]
		if call.IsDeclined() {
			appendEntry("Declined", StripShellCommand(call.Command))
			index++
			continue
		}
		if _, failed := call.NonzeroExit(); !failed && exploringReadsOnly(call) {
			// Rust #46487: adjacent successful reads collapse into one summary.
			// The group stops before a failed, declined, or non-read call,
			// so unsuccessful reads stay separate from successful read summaries.
			names := []string{}
			seen := map[string]bool{}
			collect := func(current ExecCall) {
				for _, parsed := range current.Parsed {
					if seen[parsed.Name] {
						continue
					}
					seen[parsed.Name] = true
					names = append(names, parsed.Name)
				}
			}
			collect(call)
			end := index + 1
			for end < len(c.Calls) {
				next := c.Calls[end]
				if next.IsDeclined() {
					break
				}
				if _, failed := next.NonzeroExit(); failed || !exploringReadsOnly(next) {
					break
				}
				collect(next)
				end++
			}
			appendEntry("Read", strings.Join(names, ", "))
			index = end
			continue
		}
		exitCode, failed := call.NonzeroExit()
		for position, parsed := range call.Parsed {
			label, body := parsedDisplay(parsed)
			if failed && position == len(call.Parsed)-1 {
				// A compound command has one exit code, not an outcome for each
				// parsed action.
				if len(call.Parsed) > 1 {
					body += " (command exit " + tui.FormatInt(int64(exitCode)) + ")"
				} else {
					body += " (exit " + tui.FormatInt(int64(exitCode)) + ")"
				}
			}
			appendEntry(label, body)
		}
		index++
	}
	return out
}

// compactExploringDisplayLines mirrors Rust ExecCell::compact_hyperlink_lines
// for exploration groups (#54433/#70397): append neutral nonzero/declined counts
// to the header, keep the header plus the shared detail budget, and clip each
// row to the available width.
func (c ExecCell) compactExploringDisplayLines(width int) []string {
	out := c.exploringDisplayLines(width)
	limit := 1 + tui.PreviewLines
	declined := c.DeclinedCount()
	showDeclines := len(out) > limit && declined > 0 && declined < len(c.Calls)
	if showDeclines {
		out[0] += " · " + tui.FormatInt(int64(declined)) + " declined"
	}
	if len(out) > limit {
		out = out[:limit]
	}
	nonzeroExits := 0
	for _, call := range c.Calls {
		if _, ok := call.NonzeroExit(); ok {
			nonzeroExits++
		}
	}
	if nonzeroExits > 0 {
		label := "nonzero exits"
		if nonzeroExits == 1 {
			label = "nonzero exit"
		}
		out[0] += " · " + tui.FormatInt(int64(nonzeroExits)) + " " + label
		if showDeclines && tui.DisplayWidth(utils.StripANSI(out[0])) > max(width, 1) {
			out[0] = "• " + tui.FormatInt(int64(nonzeroExits)) + " nonzero · " + tui.FormatInt(int64(declined)) + " declined"
		}
	}
	for i := range out {
		out[i] = tui.TruncateWithEllipsis(out[i], max(width, 1))
	}
	return out
}

// exploringNonzeroExit reports the call's nonzero exit code once its output is
// known, mirroring Rust's exploring_display_lines exit annotation (#46487).
func exploringNonzeroExit(call ExecCall) (int, bool) {
	return call.NonzeroExit()
}

// exploringReadsOnly reports whether every parsed action is a read, which is
// what Rust collapses into one "Read a, b" summary.
func exploringReadsOnly(call ExecCall) bool {
	if len(call.Parsed) == 0 {
		return false
	}
	for _, parsed := range call.Parsed {
		if parsed.Kind != ParsedRead {
			return false
		}
	}
	return true
}

func (c ExecCell) commandDisplayLines(width int) []string {
	return c.commandDisplayLinesStyled(width, "", false)
}

func (c ExecCell) commandDisplayLinesWithTheme(width int, themeID string) []string {
	return c.commandDisplayLinesStyled(width, themeID, true)
}

func (c ExecCell) commandDisplayLinesStyled(width int, themeID string, styled bool) []string {
	if len(c.Calls) != 1 {
		return nil
	}
	return commandCallDisplayLinesStyled(width, c.Calls[0], themeID, styled, c.AnimationsEnabled, time.Now())
}

func commandCallDisplayLinesStyled(width int, call ExecCall, themeID string, styled bool, animationsEnabled bool, now time.Time) []string {
	return commandCallDisplayLinesStyledMode(width, call, themeID, styled, false, animationsEnabled, now)
}

func commandCallDisplayLinesStyledMode(width int, call ExecCall, themeID string, styled bool, compact bool, animationsEnabled bool, now time.Time) []string {
	return commandCallDisplayLinesStyledModeTitle(width, call, themeID, styled, compact, animationsEnabled, now, "Running")
}

func commandCallDisplayLinesStyledModeTitle(width int, call ExecCall, themeID string, styled bool, compact bool, animationsEnabled bool, now time.Time, runningTitle string) []string {
	width = max(width, 1)
	success := call.Output != nil && call.Output.ExitCode != nil && *call.Output.ExitCode == 0
	// Rust #54433/#70397: a nonzero exit is a neutral compact outcome, a
	// declined command is bold without color, and neither is labelled failed.
	nonzeroExit, hasNonzeroExit := call.NonzeroExit()
	declined := call.IsDeclined()
	// Rust exec_cell::render::activity_marker: an in-flight call spins the
	// activity indicator (or the static bullet when progress effects are off),
	// while a finished call freezes the outcome marker.
	bullet := "•"
	if call.Output == nil {
		mode := tui.MotionModeFromAnimationsEnabled(animationsEnabled)
		trueColor := tui.DetectStdoutColorLevel() == tui.ColorTrue
		indicator := tui.ActivityIndicator
		if styled {
			indicator = tui.ActivityIndicatorStyled
		}
		if glyph, ok := indicator(call.StartTime, mode, tui.ReducedMotionStaticBullet, trueColor, now); ok && glyph != "" {
			bullet = glyph
			if styled && glyph == "◦" {
				bullet = ansiWrap(ansiDim, bullet)
			}
		}
	} else if styled {
		switch {
		case hasNonzeroExit, declined:
			bullet = ansiWrap(ansiBold, bullet)
		case success:
			bullet = ansiWrap(ansiGreenBold, bullet)
		default:
			bullet = ansiWrap(ansiDim, bullet)
		}
	}
	title := runningTitle
	switch {
	case declined:
		title = "Declined"
	case hasNonzeroExit:
		title = "Exited (status " + tui.FormatInt(int64(nonzeroExit)) + ")"
	case call.Output != nil && call.IsUserShellCommand():
		title = "You ran"
	case call.Output != nil:
		title = "Ran"
	}
	cmdDisplay := StripShellCommand(call.Command)
	if call.IsUnifiedExecInteraction() {
		cmdDisplay = FormatUnifiedExecInteraction(call.Command, call.InteractionInput)
		title = ""
	}
	headerPrefix := bullet + " "
	if title != "" {
		if styled {
			headerPrefix += ansiWrap(ansiBold, title) + " "
		} else {
			headerPrefix += title + " "
		}
	}
	var lines []string
	if compact {
		lines = []string{commandCompactHeaderLine(headerPrefix, cmdDisplay, width, themeID, styled)}
	} else {
		lines = commandHeaderLines(headerPrefix, cmdDisplay, width, themeID, styled)
	}
	if call.Output != nil {
		if !call.IsUserShellCommand() {
			// Rust #46492: agent command output uses the shared three-row preview
			// with a hidden-line count, so a long result cannot flood the cell.
			sourceLines := splitCommandOutputLines(call.Output.AggregatedOutput)
			preview := tui.ToolOutputPreviewLines(sourceLines, max(width-4, 1), len(sourceLines))
			if len(preview) == 0 && !declined && !call.IsUnifiedExecInteraction() {
				preview = []string{"(no output)"}
			}
			for index, line := range preview {
				prefix := "    "
				if index == 0 {
					prefix = "  └ "
				}
				line = prefix + line
				if styled {
					line = dimOutputUnlessStyled(line)
				}
				lines = append(lines, line)
			}
			return lines
		}
		limit := ToolCallMaxLines
		displayLimit := ToolCallMaxLines
		if call.IsUserShellCommand() {
			limit = UserShellToolCallMaxLines
			displayLimit = UserShellToolCallMaxLines
		}
		output := OutputLinesFor(call.Output, OutputLinesParams{LineLimit: limit})
		if len(output.Lines) == 0 && !declined && !call.IsUnifiedExecInteraction() {
			line := "  └ (no output)"
			if styled {
				line = dimOutputUnlessStyled(line)
			}
			lines = append(lines, line)
		} else {
			wrappedOutput := make([]string, 0, len(output.Lines))
			for _, line := range output.Lines {
				wrappedOutput = append(wrappedOutput, tui.AdaptiveWrapLine(line, tui.WrapOptions{
					Width:      max(width-4, 1),
					BreakWords: true,
				})...)
			}
			prefixedOutput := make([]string, 0, len(wrappedOutput))
			for index, line := range wrappedOutput {
				prefix := "    "
				if index == 0 {
					prefix = "  └ "
				}
				prefixedOutput = append(prefixedOutput, prefix+line)
			}
			for _, line := range truncateOutputLinesMiddle(prefixedOutput, displayLimit, width, output.Omitted) {
				if styled {
					line = dimOutputUnlessStyled(line)
				}
				lines = append(lines, line)
			}
		}
	}
	return lines
}

// dimOutputUnlessStyled preserves syntax-highlighted output. Wrapping an
// already-styled line in the dim SGR would undo contrast correction
// (Rust #46680).
func dimOutputUnlessStyled(line string) string {
	if strings.Contains(line, "\x1b[") {
		return line
	}
	return ansiWrap(ansiDim, line)
}

// commandCompactHeaderLine mirrors exec_cell::compact_command_lines: keep the
// first source line, append " …" when more lines exist, then clip the whole
// header (prefix included) to the cell width.
func commandCompactHeaderLine(prefix string, command string, width int, themeID string, styled bool) string {
	command = strings.ReplaceAll(command, "\r\n", "\n")
	first, hasMore := command, false
	if index := strings.IndexByte(command, '\n'); index >= 0 {
		first = command[:index]
		hasMore = strings.TrimSpace(command[index+1:]) != ""
	}
	header := prefix + highlightCommandLine(first, themeID, styled)
	if hasMore {
		header += " \u2026"
	}
	return tui.TruncateWithEllipsis(header, max(width, 1))
}

func commandHeaderLines(prefix string, command string, width int, themeID string, styled bool) []string {
	if width <= 0 {
		width = 1
	}
	prefixWidth := tui.DisplayWidth(utils.StripANSI(prefix))
	initialIndent := strings.Repeat(" ", min(prefixWidth, max(width-1, 0)))
	wrapped := tui.AdaptiveWrapLine(command, tui.WrapOptions{
		Width:            width,
		InitialIndent:    initialIndent,
		SubsequentIndent: "    ",
		BreakWords:       true,
	})
	if len(wrapped) == 0 {
		wrapped = []string{initialIndent}
	}
	first := strings.TrimPrefix(wrapped[0], initialIndent)
	lines := []string{prefix + highlightCommandLine(first, themeID, styled)}
	continuation := make([]string, 0, len(wrapped)-1)
	for _, line := range wrapped[1:] {
		continuation = append(continuation, strings.TrimPrefix(line, "    "))
	}
	if len(continuation) > commandContinuationLines {
		omitted := len(continuation) - commandContinuationLines
		continuation = append(append([]string(nil), continuation[:commandContinuationLines]...), "… +"+tui.FormatInt(int64(omitted))+" lines")
	}
	for _, line := range continuation {
		continuationPrefix := "  │ "
		if styled {
			continuationPrefix = ansiWrap(ansiDim, continuationPrefix)
		}
		lines = append(lines, continuationPrefix+highlightCommandLine(line, themeID, styled))
	}
	return lines
}

func highlightCommandLine(line string, themeID string, styled bool) string {
	if !styled || len(line) > 4096 {
		return line
	}
	return tui.HighlightBashANSI(line, themeID)
}

func truncateOutputLinesMiddle(lines []string, maxRows int, width int, omittedHint *int) []string {
	if maxRows <= 0 || len(lines) == 0 {
		return nil
	}
	width = max(width, 1)
	rows := make([]int, len(lines))
	totalRows := 0
	for index, line := range lines {
		rows[index] = tui.PhysicalRowCount(utils.StripANSI(line), width)
		totalRows += rows[index]
	}
	if totalRows <= maxRows {
		return lines
	}
	baseOmitted := 0
	if omittedHint != nil {
		baseOmitted = *omittedHint
	}
	estimatedOmitted := baseOmitted + len(lines)
	if omittedHint != nil {
		estimatedOmitted--
	}
	hint := tui.TranscriptDisclosureHint()
	ellipsisText := func(omitted int) string {
		// Rust #48761: keep the shortcut hint out of the marker when it would not
		// fit the available width.
		withHint := "    " + outputEllipsisText(omitted, hint)
		if hint == "" || tui.DisplayWidth(withHint) <= width {
			return withHint
		}
		return "    " + outputEllipsisText(omitted, "")
	}
	ellipsis := ellipsisText(estimatedOmitted)
	ellipsisRows := tui.PhysicalRowCount(utils.StripANSI(ellipsis), width)
	if ellipsisRows >= maxRows {
		return []string{ellipsis}
	}

	availableRows := maxRows - ellipsisRows
	headBudget := availableRows / 2
	tailBudget := availableRows - headBudget
	headEnd := 0
	headRows := 0
	for headEnd < len(lines) && headRows+rows[headEnd] <= headBudget {
		headRows += rows[headEnd]
		headEnd++
	}
	tailStart := len(lines)
	tailRows := 0
	for tailStart > headEnd && tailRows+rows[tailStart-1] <= tailBudget {
		tailStart--
		tailRows += rows[tailStart]
	}
	additional := len(lines) - headEnd - (len(lines) - tailStart)
	if omittedHint != nil && additional > 0 {
		additional--
	}
	ellipsis = ellipsisText(baseOmitted + additional)
	out := append([]string(nil), lines[:headEnd]...)
	out = append(out, ellipsis)
	out = append(out, lines[tailStart:]...)
	return out
}

func ansiWrap(code string, text string) string {
	if text == "" {
		return ""
	}
	return code + text + ansiReset
}

func FormatUnifiedExecInteraction(command []string, input string) string {
	commandDisplay := formatUnifiedExecInteractionCommand(command)
	if input != "" {
		return "Interacted with `" + commandDisplay + "`, sent `" + SummarizeInteractionInput(input) + "`"
	}
	return "Waited for `" + commandDisplay + "`"
}

func SummarizeInteractionInput(input string) string {
	singleLine := strings.ReplaceAll(input, "\n", "\\n")
	sanitized := strings.ReplaceAll(singleLine, "`", "\\`")
	runes := []rune(sanitized)
	if len(runes) <= maxInteractionPreview {
		return sanitized
	}
	return string(runes[:maxInteractionPreview]) + "..."
}

// OutputEllipsisText renders the hidden-output marker together with the
// configured `open_transcript` hint (Rust #48761); an unbound action drops the
// parenthetical entirely.
func OutputEllipsisText(omitted int) string {
	return outputEllipsisText(omitted, tui.TranscriptDisclosureHint())
}

func outputEllipsisText(omitted int, hint string) string {
	base := "… +" + tui.FormatInt(int64(omitted)) + " lines"
	if hint == "" {
		return base
	}
	return base + " (" + hint + ")"
}

func StripShellCommand(command []string) string {
	return shell.StripShellCommandAndEscape(command)
}

func formatUnifiedExecInteractionCommand(command []string) string {
	if _, script, ok := shell.ExtractPOSIXShellCommand(command); ok {
		return script
	}
	return strings.Join(command, " ")
}

func parsedDisplay(parsed ParsedCommand) (string, string) {
	switch parsed.Kind {
	case ParsedRead:
		return "Read", parsed.Name
	case ParsedListFiles:
		if parsed.Path != "" {
			return "List", parsed.Path
		}
		return "List", parsed.Cmd
	case ParsedSearch:
		if parsed.Query != "" && parsed.Path != "" {
			return "Search", parsed.Query + " in " + parsed.Path
		}
		if parsed.Query != "" {
			return "Search", parsed.Query
		}
		return "Search", parsed.Cmd
	default:
		return "Run", parsed.Cmd
	}
}

func outputPrefix(index int, params OutputLinesParams) string {
	if !params.IncludePrefix {
		return ""
	}
	if index == 0 && params.IncludeAnglePipe {
		return "  └ "
	}
	return "    "
}

func splitCommandOutputLines(output string) []string {
	output = strings.TrimRight(output, "\r\n")
	if output == "" {
		return nil
	}
	lines := strings.Split(output, "\n")
	// Resolve progress redraws inside each row before layout (Rust #63278).
	for index := range lines {
		lines[index] = CommandOutputLine(lines[index])
	}
	return lines
}
