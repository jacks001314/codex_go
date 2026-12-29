package tea

import (
	"strings"
	"testing"

	codextui "codex_go/tui"
	"codex_go/utils"
)

func turnDetailToolMessage(id string, text string) codextui.Message {
	return codextui.Message{
		Role:        codextui.RoleHistory,
		Text:        text,
		RawText:     text,
		ActivityIDs: []string{id},
	}
}

// TestCollapseTurnDetailsSummarizesCompletedTurnLikeRust covers Rust
// #60554/#60556: consecutive tool activity inside a completed turn becomes one
// disclosure row that carries invocation labels only, never output.
func TestCollapseTurnDetailsSummarizesCompletedTurnLikeRust(t *testing.T) {
	messages := []codextui.Message{
		{Role: codextui.RoleUser, Text: "please inspect the repo"},
		turnDetailToolMessage("exec-1", "Ran ls\n  \u2514 a.go"),
		turnDetailToolMessage("exec-2", "Ran go vet\n  \u2514 clean"),
		turnDetailToolMessage("exec-3", "Ran go build\n  \u2514 ok"),
		{Role: codextui.RoleAssistant, Text: "done"},
	}
	collapsed := CollapseTurnDetails(messages, nil)
	if collapsed == nil {
		t.Fatal("completed turn activity was not collapsed")
	}
	if len(collapsed) != len(messages) {
		t.Fatalf("collapsed slice keeps positions: got %d messages, want %d", len(collapsed), len(messages))
	}
	if !collapsed[1].TurnDetailSummary {
		t.Fatalf("first tool row is not a summary: %#v", collapsed[1])
	}
	if got, want := collapsed[1].Text, "\u25b8 Ran 3 commands"; got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
	if strings.Contains(collapsed[1].Text, "a.go") || strings.Contains(collapsed[1].Text, "ok") {
		t.Fatalf("summary leaked tool output: %q", collapsed[1].Text)
	}
	for _, index := range []int{2, 3} {
		if strings.TrimSpace(collapsed[index].Text) != "" || len(collapsed[index].ActivityIDs) != 0 {
			t.Fatalf("absorbed row %d was not blanked: %#v", index, collapsed[index])
		}
	}
	if collapsed[0].Text != "please inspect the repo" || collapsed[4].Text != "done" {
		t.Fatalf("prompt or answer changed: %#v", collapsed)
	}
}

// TestTurnDetailSummaryLabelMixLikeRust covers Rust's ToolGroup::label counts:
// reads and searches count as exploring, everything else as running.
func TestTurnDetailSummaryLabelMixLikeRust(t *testing.T) {
	if got, want := TurnDetailSummaryLabel([]string{"Read a.go", "Ran go build"}), "Explored files \u00b7 ran 1 command"; got != want {
		t.Fatalf("mixed label = %q, want %q", got, want)
	}
	if got, want := TurnDetailSummaryLabel([]string{"Read a.go", "Searching for foo"}), "Explored files"; got != want {
		t.Fatalf("explore label = %q, want %q", got, want)
	}
	if got, want := TurnDetailSummaryLabel([]string{"Read a.go"}), "Read a.go"; got != want {
		t.Fatalf("single label = %q, want %q", got, want)
	}
}

// TestCollapseTurnDetailsKeepsActiveTurnLikeRust covers Rust #60557's
// completion rule: the live tail keeps its activity until the turn settles.
func TestCollapseTurnDetailsKeepsActiveTurnLikeRust(t *testing.T) {
	active := []codextui.Message{
		{Role: codextui.RoleUser, Text: "run it"},
		turnDetailToolMessage("exec-1", "Ran ls"),
		turnDetailToolMessage("exec-2", "Ran pwd"),
	}
	if collapsed := CollapseTurnDetails(active, nil); collapsed != nil {
		t.Fatalf("active turn was collapsed: %#v", collapsed)
	}

	commentaryOnly := []codextui.Message{
		{Role: codextui.RoleUser, Text: "run it"},
		turnDetailToolMessage("exec-1", "Ran ls"),
		{Role: codextui.RoleAssistant, Text: "working on it", Phase: "commentary"},
	}
	if collapsed := CollapseTurnDetails(commentaryOnly, nil); collapsed != nil {
		t.Fatalf("turn with only commentary was collapsed: %#v", collapsed)
	}
}

// TestCollapseTurnDetailsKeepsExpandedGroupLikeRust covers the disclosure
// control: expanding a group restores the original cells.
func TestCollapseTurnDetailsKeepsExpandedGroupLikeRust(t *testing.T) {
	messages := []codextui.Message{
		{Role: codextui.RoleUser, Text: "run it"},
		turnDetailToolMessage("exec-1", "Ran ls\n  \u2514 a.go"),
		turnDetailToolMessage("exec-2", "Ran pwd"),
		{Role: codextui.RoleAssistant, Text: "done"},
	}
	expanded := func(index int) bool { return index == 2 }
	if collapsed := CollapseTurnDetails(messages, expanded); collapsed != nil {
		t.Fatalf("expanded group was collapsed: %#v", collapsed)
	}
}

// TestCollapseTurnDetailsIgnoresNonToolHistoryLikeRust keeps notices and other
// history cells out of the summary.
func TestCollapseTurnDetailsIgnoresNonToolHistoryLikeRust(t *testing.T) {
	messages := []codextui.Message{
		{Role: codextui.RoleUser, Text: "run it"},
		{Role: codextui.RoleHistory, Text: "Warning: sandbox unavailable"},
		turnDetailToolMessage("exec-1", "Ran ls"),
		turnDetailToolMessage("exec-2", "Ran pwd"),
		{Role: codextui.RoleAssistant, Text: "done"},
	}
	collapsed := CollapseTurnDetails(messages, nil)
	if collapsed == nil {
		t.Fatal("tool activity after a notice was not collapsed")
	}
	if collapsed[1].Text != "Warning: sandbox unavailable" {
		t.Fatalf("notice was rewritten: %#v", collapsed[1])
	}
	if !collapsed[2].TurnDetailSummary || strings.TrimSpace(collapsed[3].Text) != "" {
		t.Fatalf("tool run after a notice did not fold: %#v", collapsed)
	}
}

// TestCollapseTurnDetailsSingleCallKeepsItsLabelLikeRust keeps a lone call's own
// invocation label instead of counts.
func TestCollapseTurnDetailsSingleCallKeepsItsLabelLikeRust(t *testing.T) {
	messages := []codextui.Message{
		{Role: codextui.RoleUser, Text: "run it"},
		turnDetailToolMessage("exec-1", "Ran go test ./...\n  \u2514 ok"),
		{Role: codextui.RoleAssistant, Text: "done"},
	}
	collapsed := CollapseTurnDetails(messages, nil)
	if collapsed == nil {
		t.Fatal("single call was not summarized")
	}
	if got, want := collapsed[1].Text, "\u25b8 Ran go test ./..."; got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
}

// TestTranscriptOverlayCollapsesCompletedTurnActivityLikeRust exercises the
// wired full-screen path: the pager shows the summary row and hides output until
// the group is expanded.
func TestTranscriptOverlayCollapsesCompletedTurnActivityLikeRust(t *testing.T) {
	enabled := true
	state := codextui.NewState(nil)
	state.AddMessage(codextui.RoleUser, "inspect the repo")
	state.AddHistoryMessage(turnDetailToolMessage("exec-1", "Ran ls\n  \u2514 tool-output-one"))
	state.AddHistoryMessage(turnDetailToolMessage("exec-2", "Ran pwd\n  \u2514 tool-output-two"))
	state.AddMessage(codextui.RoleAssistant, "finished")
	model := NewModel(state, Options{Width: 80, Height: 20, CollapseTurnDetails: &enabled})
	content := utils.StripANSI(model.renderTranscriptOverlayCached())
	if !strings.Contains(content, "\u25b8 Ran 2 commands") {
		t.Fatalf("full-screen transcript lost the summary row:\n%s", content)
	}
	if strings.Contains(content, "tool-output-one") || strings.Contains(content, "tool-output-two") {
		t.Fatalf("full-screen transcript kept folded output:\n%s", content)
	}
	index := model.transcriptActivityMessageForIDs([]string{"exec-1"})
	if index < 0 {
		t.Fatalf("activity row is not addressable")
	}
	model.activityFocus.expanded = map[string]bool{}
	for _, key := range model.transcriptActivityKeys(index) {
		model.activityFocus.expanded[key] = true
	}
	expanded := utils.StripANSI(model.renderTranscriptOverlayCached())
	if !strings.Contains(expanded, "tool-output-one") || strings.Contains(expanded, "\u25b8 Ran 2 commands") {
		t.Fatalf("expanded transcript did not restore the details:\n%s", expanded)
	}
}

// TestTurnDetailCollapsedSummaryKeepsOnlyNewestCellLabelLikeRust covers
// Rust #68927: count every call, classify only completed successful ExecCells,
// and keep just the newest cell's final chronological label.
func TestTurnDetailCollapsedSummaryKeepsOnlyNewestCellLabelLikeRust(t *testing.T) {
	messages := []codextui.Message{
		{Role: codextui.RoleUser, Text: "inspect and run"},
		{Role: codextui.RoleHistory, Text: "Ran # older", ToolCallLabels: []string{"Ran # older"}, ToolCallLabelsKnown: true},
		{Role: codextui.RoleHistory, Text: "Searching for a\nb", ToolCallLabels: []string{"Read file", "Searching for a\nb"}, ToolCallLabelsKnown: true},
		{Role: codextui.RoleAssistant, Text: "done"},
	}
	collapsed := CollapseTurnDetails(messages, nil)
	if collapsed == nil || collapsed[1].Text != "\u25b8 3 tool calls · Searching for a …" {
		t.Fatalf("multi-line newest label = %#v", collapsed)
	}

	messages[2].Text = "Searching for"
	messages[2].ToolCallLabels = []string{"Read file", ""}
	collapsed = CollapseTurnDetails(messages, nil)
	if collapsed == nil || collapsed[1].Text != "\u25b8 3 tool calls · " {
		t.Fatalf("empty newest label = %#v", collapsed)
	}
}

// TestTurnDetailSummaryUsesCellClassificationLikeRust ensures a failed command
// keeps the generic call count and latest label instead of the command summary.
func TestTurnDetailSummaryUsesCellClassificationLikeRust(t *testing.T) {
	messages := []codextui.Message{
		{Role: codextui.RoleUser, Text: "run"},
		{Role: codextui.RoleHistory, Text: "Ran old", ToolCallLabels: []string{"Ran old"}, ToolCallLabelsKnown: true, ToolCallSummaryClass: codextui.ToolCallSummaryRan},
		{Role: codextui.RoleHistory, Text: "Ran failing", ToolCallLabels: []string{"Ran failing (exit 1)"}, ToolCallLabelsKnown: true},
		{Role: codextui.RoleAssistant, Text: "done"},
	}
	collapsed := CollapseTurnDetails(messages, nil)
	if collapsed == nil || collapsed[1].Text != "\u25b8 2 tool calls · Ran failing (exit 1)" {
		t.Fatalf("failed command summary = %#v", collapsed)
	}
}

// TestTurnDetailSummaryKeepsExplicitLabelLessCellsOutLikeRust covers generated
// artifacts that belong to the answer and therefore report no tool labels.
func TestTurnDetailSummaryKeepsExplicitLabelLessCellsOutLikeRust(t *testing.T) {
	messages := []codextui.Message{
		{Role: codextui.RoleUser, Text: "draw"},
		{Role: codextui.RoleHistory, Text: "Generated Image:\n  └ prompt", ToolCallLabels: []string{}, ToolCallLabelsKnown: true},
		{Role: codextui.RoleAssistant, Text: "done"},
	}
	if collapsed := CollapseTurnDetails(messages, nil); collapsed != nil {
		t.Fatalf("label-less generated artifact was collapsed: %#v", collapsed)
	}
}

func TestTurnDetailDeclinedCountsLikeRust(t *testing.T) {
	messages := []codextui.Message{
		{Role: codextui.RoleUser, Text: "inspect"},
		{Role: codextui.RoleHistory, Text: "Declined cat a.txt", ToolCallLabels: []string{"Declined cat a.txt"}, ToolCallLabelsKnown: true, ToolCallDeclinedCount: 1},
		{Role: codextui.RoleHistory, Text: "Declined cat b.txt", ToolCallLabels: []string{"Declined cat b.txt"}, ToolCallLabelsKnown: true, ToolCallDeclinedCount: 1},
		{Role: codextui.RoleAssistant, Text: "done"},
	}
	collapsed := CollapseTurnDetails(messages, nil)
	if collapsed == nil || collapsed[1].Text != "\u25b8 Declined 2 commands" {
		t.Fatalf("all-declined summary = %#v", collapsed)
	}

	mixed := messages
	mixed[2] = codextui.Message{Role: codextui.RoleHistory, Text: "Ran go test ./...", ToolCallLabels: []string{"Ran go test ./..."}, ToolCallLabelsKnown: true}
	collapsed = CollapseTurnDetails(mixed, nil)
	if collapsed == nil || collapsed[1].Text != "\u25b8 2 tool calls \u00b7 1 declined \u00b7 Ran go test ./..." {
		t.Fatalf("mixed declined summary = %#v", collapsed)
	}
}

// TestTurnDetailFinalAnswerPhaseClosesCompletedTurnLikeRust ensures a restored
// Cloud final_answer phase can close the preceding tool run without a plain
// assistant completion message.
func TestTurnDetailFinalAnswerPhaseClosesCompletedTurnLikeRust(t *testing.T) {
	messages := []codextui.Message{
		{Role: codextui.RoleUser, Text: "check the build"},
		turnDetailToolMessage("exec-1", "Ran go test\n  └ ok"),
		{Role: codextui.RoleAssistant, Text: "all checks passed", Phase: messagePhaseFinalAnswer},
	}
	collapsed := CollapseTurnDetails(messages, nil)
	if collapsed == nil {
		t.Fatal("final_answer phase did not close the completed tool run")
	}
	if !collapsed[1].TurnDetailSummary || collapsed[1].Text != "▸ Ran go test" {
		t.Fatalf("final_answer turn summary = %#v", collapsed[1])
	}
}

// TestCollapseTurnDetailsPreviewUsesExplicitFinalAnswerLikeRust covers the
// cached-preview completion rule: an explicit final answer folds earlier
// progress, keeps partial/final answers, stops at the next prompt, and never
// treats commentary or partial_answer alone as completion.
func TestCollapseTurnDetailsPreviewUsesExplicitFinalAnswerLikeRust(t *testing.T) {
	messages := []codextui.Message{
		{Role: codextui.RoleUser, Text: "first"},
		{Role: codextui.RoleAssistant, Text: "earlier progress", Phase: "commentary"},
		{Role: codextui.RoleAssistant, Text: "partial answer", Phase: messagePhasePartialAnswer},
		{Role: codextui.RoleAssistant, Text: "saved response", Phase: messagePhaseFinalAnswer},
		{Role: codextui.RoleUser, Text: "next"},
		{Role: codextui.RoleAssistant, Text: "live progress", Phase: "commentary"},
	}
	collapsed := CollapseTurnDetailsPreview(messages, nil)
	if collapsed == nil {
		t.Fatal("explicit final answer did not fold earlier progress")
	}
	if strings.TrimSpace(collapsed[1].Text) != "" {
		t.Fatalf("earlier progress was not folded: %#v", collapsed[1])
	}
	if collapsed[2].Text != "partial answer" || collapsed[3].Text != "saved response" {
		t.Fatalf("partial/final answers changed: %#v", collapsed)
	}
	if collapsed[4].Text != "next" || collapsed[5].Text != "live progress" {
		t.Fatalf("next prompt or live progress changed: %#v", collapsed)
	}

	noPreviewFinal := []codextui.Message{
		{Role: codextui.RoleUser, Text: "first"},
		{Role: codextui.RoleAssistant, Text: "working", Phase: "commentary"},
		{Role: codextui.RoleAssistant, Text: "partial", Phase: messagePhasePartialAnswer},
	}
	if got := CollapseTurnDetailsPreview(noPreviewFinal, nil); got != nil {
		t.Fatalf("preview without explicit final answer was folded: %#v", got)
	}

	withTwoProgress := []codextui.Message{
		{Role: codextui.RoleUser, Text: "first"},
		{Role: codextui.RoleAssistant, Text: "keep this progress", Phase: "commentary"},
		{Role: codextui.RoleAssistant, Text: "fold this progress", Phase: "commentary"},
		{Role: codextui.RoleAssistant, Text: "saved response", Phase: messagePhaseFinalAnswer},
	}
	expanded := map[int]bool{1: true}
	kept := CollapseTurnDetailsPreview(withTwoProgress, func(index int) bool { return expanded[index] })
	if kept == nil || kept[1].Text != "keep this progress" || strings.TrimSpace(kept[2].Text) != "" {
		t.Fatalf("expanded preview progress was not preserved selectively: %#v", kept)
	}
}

// TestWiredTranscriptCollapsesAndFindRevealsCompletedTurnLikeRust exercises the
// owned main transcript: collapsed rows are summarized, expansion restores the
// tool output, and Find temporarily reveals the matched folded message.
func TestWiredTranscriptCollapsesAndFindRevealsCompletedTurnLikeRust(t *testing.T) {
	enabled := true
	state := codextui.NewState(nil)
	state.SetThreadID("thread-collapse-main")
	state.AddMessage(codextui.RoleUser, "inspect the repo")
	state.AddHistoryMessage(turnDetailToolMessage("exec-1", "Ran ls\n  └ tool-output-one"))
	state.AddHistoryMessage(turnDetailToolMessage("exec-2", "Ran pwd\n  └ tool-output-two"))
	state.AddMessage(codextui.RoleAssistant, "all done")
	state.Messages[len(state.Messages)-1].Phase = messagePhaseFinalAnswer
	model := NewModel(state, Options{Width: 80, Height: 20, CollapseTurnDetails: &enabled})
	model.refreshTranscript()
	content := strings.Join(model.transcript.lines, "\n")
	if !strings.Contains(content, "▸ Ran 2 commands") {
		t.Fatalf("main transcript lost the turn summary:\n%s", content)
	}
	if strings.Contains(content, "tool-output-one") || strings.Contains(content, "tool-output-two") {
		t.Fatalf("main transcript kept folded tool output:\n%s", content)
	}
	index := model.transcriptActivityMessageForIDs([]string{"exec-1"})
	if index < 0 {
		t.Fatal("collapsed activity row is not addressable")
	}
	model.activityFocus.expanded = map[string]bool{}
	for _, key := range model.transcriptActivityKeys(index) {
		model.activityFocus.expanded[key] = true
	}
	model.refreshTranscript()
	expanded := strings.Join(model.transcript.lines, "\n")
	if !strings.Contains(expanded, "tool-output-one") || strings.Contains(expanded, "▸ Ran 2 commands") {
		t.Fatalf("expanded main transcript did not restore details:\n%s", expanded)
	}

	// Find relies on a temporary per-message expansion map. It must reveal a
	// matched tool row without mutating the disclosure state.
	model.activityFocus.expanded = nil
	model.mainFind = mainTranscriptFind{
		accepted:        true,
		query:           "tool-output-two",
		matches:         []transcriptFindMatch{{message: 2, line: 1}},
		index:           0,
		matchesRevision: model.State.MessagesRevision,
		matchesWidth:    firstPositive(model.transcript.Width, model.width),
	}
	findContent, _ := model.renderMainTranscriptFindContent()
	findStrip := utils.StripANSI(findContent)
	if !strings.Contains(findStrip, "tool-output-two") {
		t.Fatalf("Find did not reveal the folded matched message:\n%s", findStrip)
	}
	if strings.Contains(findStrip, "▸ Ran 2 commands") {
		t.Fatalf("Find left the matched tool group collapsed:\n%s", findStrip)
	}
}
