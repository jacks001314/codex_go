package tea

import (
	"strings"

	codextui "codex_go/tui"
)

// Turn details in the full-screen transcript mirror Rust #60554/#60556
// (transcript_view/turn_details.rs): consecutive tool activity of one turn is
// summarized on a single disclosure row, and the detailed cells stay available
// when the row is expanded. Collection, search and the raw view keep the
// original cells; only the collapsed presentation is rewritten here.

// transcriptToolActivity reports whether a message is a tool invocation the
// summary may absorb. Rust summarizes cells that report activity IDs and a
// tool-call label; notices, reasoning blocks and generated summaries stay
// untouched.
func transcriptToolActivity(message codextui.Message) bool {
	if message.Role != codextui.RoleHistory {
		return false
	}
	if message.ToolCallLabelsKnown && len(message.ToolCallLabels) == 0 {
		return false
	}
	// Rust #60555: restored tool cells (MCP, dynamic, patch, image, agent)
	// report no activity ids, so the summary label alone identifies the row.
	if len(message.ActivityIDs) == 0 && !message.ToolActivity && len(message.ToolCallLabels) == 0 {
		return false
	}
	if message.TranscriptOnly || message.StartupTip || message.Recap || message.TurnDetailSummary {
		return false
	}
	return strings.TrimSpace(message.Text) != "" || strings.TrimSpace(message.TranscriptText) != ""
}

// transcriptToolActivityLabel returns the display text fallback for legacy
// messages that predate explicit cell labels. Rust's real tool_call_labels()
// come from the producing cell and are supplied through Message.ToolCallLabels.
// Display output must stay out of the label: only its first line is used.
func transcriptToolActivityLabel(message codextui.Message) string {
	text := message.Text
	if text == "" {
		text = message.TranscriptText
	}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	return sanitizeTurnDetailControl(strings.TrimSuffix(lines[0], "\r"))
}

// transcriptToolActivityLabels returns a cell's chronological labels. A known
// empty slice is authoritative; nil marks an old message needing the display
// fallback. This distinguishes a multi-line display from a multi-line label.
func transcriptToolActivityLabels(message codextui.Message) []string {
	if message.ToolCallLabelsKnown {
		return append([]string(nil), message.ToolCallLabels...)
	}
	return []string{transcriptToolActivityLabel(message)}
}

// turnDetailLatestLabel mirrors ToolGroup::label's final-line treatment of the
// newest invocation label: control characters become spaces and a label with a
// second line gets an ellipsis. Empty is preserved as Some("") in Rust.
func turnDetailLatestLabel(labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(labels[len(labels)-1], "\r\n", "\n"), "\n")
	label := sanitizeTurnDetailControl(strings.TrimSuffix(lines[0], "\r"))
	if len(lines) > 1 {
		label += " …"
	}
	return label
}

// turnDetailExplored reports whether a label describes reading or searching
// rather than running a command (Rust's explored counter).
func turnDetailExplored(label string) bool {
	lower := strings.ToLower(label)
	for _, prefix := range []string{"read", "search", "list", "explored", "reading", "searching", "listing"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// sanitizeTurnDetailControl matches Rust's replace(char::is_control, " "):
// control characters become spaces while meaningful leading whitespace stays.
func sanitizeTurnDetailControl(label string) string {
	var builder strings.Builder
	for _, r := range label {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			builder.WriteByte(' ')
			continue
		}
		builder.WriteRune(r)
	}
	return builder.String()
}

// turnDetailCollapsedLabel mirrors ToolGroup's call_count/last_call summary.
// Counts are accumulated per call while only the newest cell's final label is
// retained. A cell can explicitly report zero labels and contribute no calls.
func turnDetailCollapsedLabel(messages []codextui.Message, start, end int) string {
	count, explored, ran, declined := 0, 0, 0, 0
	var latest []string
	for index := start; index <= end; index++ {
		message := messages[index]
		labels := transcriptToolActivityLabels(message)
		if message.ToolCallLabelsKnown && len(labels) == 0 {
			continue
		}
		count += len(labels)
		declined += message.ToolCallDeclinedCount
		if message.ToolCallLabelsKnown {
			if message.ToolCallSummaryClass == codextui.ToolCallSummaryExplored {
				explored += len(labels)
			} else if message.ToolCallSummaryClass == codextui.ToolCallSummaryRan {
				ran += len(labels)
			}
		} else {
			for _, label := range labels {
				if turnDetailExplored(label) {
					explored++
				} else {
					ran++
				}
			}
		}
		if len(labels) > 0 {
			latest = labels
		}
	}
	if count == 0 {
		return ""
	}
	if count > 1 && explored+ran == count {
		return turnDetailSummaryLabelCounts(explored, ran)
	}
	if count > 1 && declined == count {
		return "Declined " + itoaTurnDetail(count) + " commands"
	}
	label := turnDetailLatestLabel(latest)
	if count > 1 && declined > 0 {
		label = itoaTurnDetail(declined) + " declined · " + label
	}
	if count > 1 {
		return itoaTurnDetail(count) + " tool calls · " + label
	}
	return label
}

func turnDetailSummaryLabelCounts(explored, ran int) string {
	if explored+ran <= 1 {
		return ""
	}
	noun := "commands"
	if ran == 1 {
		noun = "command"
	}
	switch {
	case ran == 0:
		return "Explored files"
	case explored == 0:
		return "Ran " + itoaTurnDetail(ran) + " " + noun
	default:
		return "Explored files · ran " + itoaTurnDetail(ran) + " " + noun
	}
}

// TurnDetailSummaryLabel mirrors Rust's ToolGroup::label(): multiple calls
// collapse into counts ("Ran 3 commands", "Explored files · ran 1 command"),
// while a single call keeps its own label.
func TurnDetailSummaryLabel(labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	if len(labels) == 1 {
		return labels[0]
	}
	explored, ran := 0, 0
	for _, label := range labels {
		if turnDetailExplored(label) {
			explored++
			continue
		}
		ran++
	}
	if explored+ran == len(labels) {
		noun := "commands"
		if ran == 1 {
			noun = "command"
		}
		switch {
		case ran == 0:
			return "Explored files"
		case explored == 0:
			return "Ran " + itoaTurnDetail(ran) + " " + noun
		default:
			return "Explored files · ran " + itoaTurnDetail(ran) + " " + noun
		}
	}
	last := labels[len(labels)-1]
	return itoaTurnDetail(len(labels)) + " tool calls · " + last
}

func itoaTurnDetail(value int) string {
	if value == 0 {
		return "0"
	}
	var digits [20]byte
	index := len(digits)
	for value > 0 {
		index--
		digits[index] = byte('0' + value%10)
		value /= 10
	}
	return string(digits[index:])
}

// turnDetailCompletes reports whether the turn owning the activity run finished
// before the next prompt. Rust #60557 only folds completed turns: the live tail
// keeps its activity until the turn settles.
func turnDetailCompletes(messages []codextui.Message, from int) bool {
	for index := from; index < len(messages); index++ {
		message := messages[index]
		switch message.Role {
		case codextui.RoleUser:
			return false
		case codextui.RoleAssistant:
			phase := strings.ToLower(strings.TrimSpace(message.Phase))
			if phase == "" || phase == "final" || phase == messagePhaseFinalAnswer {
				return true
			}
		}
	}
	return false
}

// CollapseTurnDetailsPreview rewrites a cached Cloud preview that has no turn
// metadata (Rust #70209). An explicit final answer closes the progress and
// commentary before it while ongoing work stays visible. Partial answers and
// commentary are never treated as completion markers.
func CollapseTurnDetailsPreview(messages []codextui.Message, expanded func(index int) bool) []codextui.Message {
	if len(messages) == 0 {
		return nil
	}
	collapsed := make([]codextui.Message, len(messages))
	copy(collapsed, messages)
	changed := false
	for index := len(messages) - 1; index >= 0; index-- {
		message := messages[index]
		if message.Role != codextui.RoleAssistant {
			continue
		}
		if strings.ToLower(strings.TrimSpace(message.Phase)) != messagePhaseFinalAnswer {
			continue
		}
		for progress := index - 1; progress >= 0; progress-- {
			candidate := messages[progress]
			if candidate.Role == codextui.RoleUser {
				break
			}
			if candidate.Role != codextui.RoleAssistant {
				continue
			}
			phase := strings.ToLower(strings.TrimSpace(candidate.Phase))
			if phase == messagePhasePartialAnswer || phase == messagePhaseFinalAnswer {
				continue
			}
			if expanded != nil && expanded(progress) {
				continue
			}
			// Progress/commentary emitted before the final answer belongs to
			// the completed turn and is folded while the final answer remains.
			collapsed[progress] = codextui.Message{}
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return collapsed
}

// CollapseTurnDetails rewrites a conversation for the full-screen transcript so
// each completed turn's consecutive tool activity becomes one disclosure row
// (Rust #60554/#60556/#60557). The returned slice keeps the original message
// positions: absorbed cells become empty placeholders that render no rows, so
// per-message expansion state and highlight ranges stay aligned with the source
// conversation. Expanded groups keep their original cells unchanged.
//
// It returns nil when nothing collapses, so the caller can keep its normal
// rendering path.
func CollapseTurnDetails(messages []codextui.Message, expanded func(index int) bool) []codextui.Message {
	if len(messages) == 0 {
		return nil
	}
	collapsed := make([]codextui.Message, len(messages))
	copy(collapsed, messages)
	changed := false
	for index := 0; index < len(messages); index++ {
		if !transcriptToolActivity(messages[index]) {
			continue
		}
		end := index
		for end+1 < len(messages) && transcriptToolActivity(messages[end+1]) {
			end++
		}
		groupExpanded := false
		if expanded != nil {
			for member := index; member <= end; member++ {
				if expanded(member) {
					groupExpanded = true
					break
				}
			}
		}
		if groupExpanded || !turnDetailCompletes(messages, end+1) {
			index = end
			continue
		}
		ids := make([]string, 0, end-index+1)
		for member := index; member <= end; member++ {
			ids = append(ids, messages[member].ActivityIDs...)
		}
		summary := messages[index]
		summary.Text = "\u25b8 " + turnDetailCollapsedLabel(messages, index, end)
		summary.RawText = ""
		summary.TranscriptText = ""
		summary.ActivityIDs = ids
		if len(ids) == 0 {
			// Rust #60555 gives every summary a stable disclosure identity even
			// when the cells it stands for report none (Rust work:{key}).
			summary.ActivityIDs = []string{"summary:" + itoaTurnDetail(index)}
		}
		summary.TurnDetailSummary = true
		collapsed[index] = summary
		for member := index + 1; member <= end; member++ {
			collapsed[member] = codextui.Message{}
		}
		changed = true
		index = end
	}
	if !changed {
		return nil
	}
	return collapsed
}
