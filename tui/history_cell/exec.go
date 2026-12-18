package historycell

import (
	"strings"

	"codex_go/tui"

	"github.com/rivo/uniseg"
)

// Rust parity: codex-rs/tui/src/history_cell/exec.rs.

type UnifiedExecInteractionCell struct {
	CommandDisplay string
	Stdin          string
}

func NewUnifiedExecInteraction(commandDisplay string, stdin string) UnifiedExecInteractionCell {
	return UnifiedExecInteractionCell{CommandDisplay: commandDisplay, Stdin: stdin}
}

// ToolCallLabels returns the background-terminal action without stdin.
func (c UnifiedExecInteractionCell) ToolCallLabels() []string {
	action := "Waited for terminal"
	if c.Stdin != "" {
		action = "Sent terminal input"
	}
	if c.CommandDisplay != "" {
		action += " · " + c.CommandDisplay
	}
	return []string{action}
}

func (c UnifiedExecInteractionCell) DisplayLines(width int) []string {
	if width <= 0 {
		return nil
	}
	header, waitedOnly := c.interactionHeader()
	lines := tui.AdaptiveWrapLine(header, tui.WrapOptions{Width: width, BreakWords: true})
	if waitedOnly {
		return lines
	}
	wrapped := tui.WrapLines(rawLinesFromSource(c.Stdin), tui.WrapOptions{
		Width:            width,
		InitialIndent:    "  \u2514 ",
		SubsequentIndent: "    ",
		BreakWords:       true,
	})
	lines = append(lines, wrapped...)
	return lines
}

// TranscriptLines renders the same complete input as the inline history cell.
func (c UnifiedExecInteractionCell) TranscriptLines(width int) []string {
	return c.DisplayLines(width)
}

func (c UnifiedExecInteractionCell) interactionHeader() (string, bool) {
	waitedOnly := c.Stdin == ""
	header := "\u2022 Waited for background terminal"
	if !waitedOnly {
		header = "\u21ab Interacted with background terminal"
	}
	if c.CommandDisplay != "" {
		header += " \u00b7 " + c.CommandDisplay
	}
	return header, waitedOnly
}

func (c UnifiedExecInteractionCell) RawLines() []string {
	if c.Stdin == "" {
		if c.CommandDisplay != "" {
			return []string{"Waited for background terminal: " + c.CommandDisplay}
		}
		return []string{"Waited for background terminal"}
	}
	lines := []string{"Interacted with background terminal"}
	if c.CommandDisplay != "" {
		lines[0] += ": " + c.CommandDisplay
	}
	lines = append(lines, rawLinesFromSource(c.Stdin)...)
	return lines
}

type UnifiedExecProcessDetails struct {
	CommandDisplay string
	RecentChunks   []string
}

type UnifiedExecProcessesCell struct {
	Processes []UnifiedExecProcessDetails
}

func NewUnifiedExecProcessesOutput(processes []UnifiedExecProcessDetails) CompositeHistoryCell {
	parts := []HistoryCell{
		NewPlainHistoryCell([]string{"/ps"}),
		UnifiedExecProcessesCell{Processes: append([]UnifiedExecProcessDetails(nil), processes...)},
	}
	return NewCompositeHistoryCell(parts)
}

func (c UnifiedExecProcessesCell) DisplayLines(width int) []string {
	if width <= 0 {
		return nil
	}
	lines := []string{"Background terminals", ""}
	if len(c.Processes) == 0 {
		return append(lines, "  \u2022 No background terminals running.")
	}
	maxProcesses := 16
	shown := 0
	processPrefix := "  \u2022 "
	processPrefixWidth := tui.DisplayWidth(processPrefix)
	for _, process := range c.Processes {
		if shown >= maxProcesses {
			break
		}
		if width <= processPrefixWidth {
			lines = append(lines, processPrefix)
			shown++
			continue
		}
		snippet, needsSuffix := processCommandSnippet(process.CommandDisplay)
		command := truncateHistoryLine(snippet, width-processPrefixWidth, needsSuffix)
		lines = append(lines, processPrefix+command)
		for index, chunk := range process.RecentChunks {
			prefix := "    \u21b3 "
			if index > 0 {
				prefix = "      "
			}
			prefixWidth := tui.DisplayWidth(prefix)
			if width <= prefixWidth {
				lines = append(lines, prefix)
				continue
			}
			lines = append(lines, prefix+truncateHistoryLine(chunk, width-prefixWidth, false))
		}
		shown++
	}
	if remaining := len(c.Processes) - shown; remaining > 0 {
		more := "... and " + tui.FormatInt(int64(remaining)) + " more running"
		if width <= processPrefixWidth {
			lines = append(lines, processPrefix)
		} else {
			lines = append(lines, processPrefix+tui.TruncateToWidth(more, width-processPrefixWidth))
		}
	}
	return lines
}

func (c UnifiedExecProcessesCell) RawLines() []string {
	return c.DisplayLines(1 << 15)
}

func firstLine(text string) string {
	line, _ := splitFirstLine(text)
	return line
}

func splitFirstLine(text string) (string, bool) {
	for i, r := range text {
		if r == '\n' || r == '\r' {
			return text[:i], true
		}
	}
	return text, false
}

func processCommandSnippet(command string) (string, bool) {
	// Rust #48101: the preview shows the command's first 80 graphemes with line
	// breaks rendered as ↵, so a command that begins with an opening parenthesis
	// still reveals what it does; the truncation marker is reserved for a command
	// that actually exceeds the limit.
	const maxGraphemes = 80
	graphemes := uniseg.NewGraphemes(command)
	var builder strings.Builder
	count := 0
	for graphemes.Next() {
		if count == maxGraphemes {
			return builder.String(), true
		}
		cluster := graphemes.Str()
		if cluster == "\n" || cluster == "\r\n" {
			cluster = "\u21b5"
		}
		builder.WriteString(cluster)
		count++
	}
	return builder.String(), false
}

func truncateHistoryLine(text string, width int, forceSuffix bool) string {
	if width <= 0 {
		return ""
	}
	if !forceSuffix && tui.DisplayWidth(text) <= width {
		return text
	}
	const suffix = " [...]"
	suffixWidth := tui.DisplayWidth(suffix)
	if width > suffixWidth {
		return tui.TruncateToWidth(text, width-suffixWidth) + suffix
	}
	return tui.TruncateToWidth(text, width)
}
