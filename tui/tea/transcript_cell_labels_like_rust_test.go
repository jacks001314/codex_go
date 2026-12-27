package tea

import (
	"reflect"
	"testing"
	"time"

	codextui "codex_go/tui"
	"codex_go/tui/exec_cell"
	historycell "codex_go/tui/history_cell"
)

// TestHistoryMessageFromCellCarriesOutputFreeToolLabelsLikeRust verifies the
// cell-to-message boundary used by both live and restored transcript entries.
func TestHistoryMessageFromCellCarriesOutputFreeToolLabelsLikeRust(t *testing.T) {
	prompt := "private prompt\nsecond output line"
	cell := historycell.NewImageGenerationCall("img-1", "failed", prompt, "")
	message := historyMessageFromCell(cell, 80)
	if !message.ToolCallLabelsKnown || !reflect.DeepEqual(message.ToolCallLabels, []string{"Image generation failed"}) {
		t.Fatalf("failed image labels = %#v (known %v)", message.ToolCallLabels, message.ToolCallLabelsKnown)
	}
	if message.ToolCallLabels[0] == message.Text || message.Text == message.ToolCallLabels[0] {
		t.Fatalf("rendered output and tool label were conflated: %#v", message)
	}

	completed := historyMessageFromCell(historycell.NewImageGenerationCall("img-2", "completed", prompt, "out.png"), 80)
	if !completed.ToolCallLabelsKnown || len(completed.ToolCallLabels) != 0 {
		t.Fatalf("completed image should report no invocation labels: %#v", completed)
	}
	if collapsed := CollapseTurnDetails([]codextui.Message{
		{Role: codextui.RoleUser, Text: "draw"},
		completed,
		{Role: codextui.RoleAssistant, Text: "done"},
	}, nil); collapsed != nil {
		t.Fatalf("completed generated image was folded: %#v", collapsed)
	}
}

// TestThreadViewUpsertPreservesToolLabelsLikeRust exercises the in-place live
// update path and its output-free labels after the command completes.
func TestThreadViewUpsertPreservesToolLabelsLikeRust(t *testing.T) {
	model := newThreadViewTestModel()
	cell := historycell.NewImageGenerationCall("img-live", "failed", "prompt\noutput", "")
	index := model.upsertHistoryCell(-1, cell, 80)
	if index != 0 {
		t.Fatalf("upsert index = %d, want 0", index)
	}
	message := model.State.Messages[0]
	if !message.ToolCallLabelsKnown || !reflect.DeepEqual(message.ToolCallLabels, []string{"Image generation failed"}) {
		t.Fatalf("retained labels = %#v", message.ToolCallLabels)
	}
}

// TestExecCellToolLabelsStayOutputFreeLikeRust tests an exploring group with
// two calls and output: the labels remain chronological Read/Search labels,
// and the summary chooses only the final one while retaining the call count.
func TestExecCellToolLabelsStayOutputFreeLikeRust(t *testing.T) {
	duration := time.Second
	cell := execcell.ExecCell{Calls: []execcell.ExecCall{
		{
			CallID:   "call-read",
			Command:  []string{"cat", "a.go"},
			Parsed:   []execcell.ParsedCommand{{Kind: execcell.ParsedRead, Name: "a.go"}},
			Output:   ptrOutput(execcell.NewCommandOutput(0, "private output one")),
			Duration: &duration,
			Source:   execcell.ExecSourceAgent,
		},
		{
			CallID:   "call-search",
			Command:  []string{"rg", "needle"},
			Parsed:   []execcell.ParsedCommand{{Kind: execcell.ParsedSearch, Query: "needle", Path: "a.go"}},
			Output:   ptrOutput(execcell.NewCommandOutput(0, "private output two")),
			Duration: &duration,
			Source:   execcell.ExecSourceAgent,
		},
	}}
	if got, want := cell.ToolCallLabels(), []string{"Read a.go", "Searched for needle in a.go"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("labels = %#v, want %#v", got, want)
	}
	message := historyMessageFromCell(cell, 80)
	if message.Text == "Read a.go" || message.ToolCallLabelsKnown != true || len(message.ToolCallLabels) != 2 {
		t.Fatalf("cell message = %#v", message)
	}
	collapsed := CollapseTurnDetails([]codextui.Message{
		{Role: codextui.RoleUser, Text: "inspect"},
		message,
		{Role: codextui.RoleAssistant, Text: "done"},
	}, nil)
	if collapsed == nil || collapsed[1].Text != "\u25b8 Explored files" {
		t.Fatalf("collapsed exploring group = %#v", collapsed)
	}
}

func ptrOutput(output execcell.CommandOutput) *execcell.CommandOutput { return &output }

func TestHistoryMessageCarriesDeclinedCountLikeRust(t *testing.T) {
	cell := execcell.ExecCell{Calls: []execcell.ExecCall{
		{CallID: "declined", Declined: true, Command: []string{"bash", "-lc", "cat a.txt"}, Parsed: []execcell.ParsedCommand{{Kind: execcell.ParsedRead, Name: "a.txt"}}, Source: execcell.ExecSourceAgent},
	}}
	message := historyMessageFromCell(cell, 80)
	if message.ToolCallDeclinedCount != 1 || len(message.ToolCallLabels) != 1 || message.ToolCallLabels[0] != "Declined cat a.txt" {
		t.Fatalf("declined history message = %#v", message)
	}
	model := newThreadViewTestModel()
	index := model.upsertHistoryCell(-1, cell, 80)
	got := model.State.Messages[index]
	if got.ToolCallDeclinedCount != 1 || len(got.ToolCallLabels) != 1 || got.ToolCallLabels[0] != "Declined cat a.txt" {
		t.Fatalf("upserted declined message = %#v", got)
	}
}
