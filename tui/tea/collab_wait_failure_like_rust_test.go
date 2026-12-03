package tea

import (
	"strings"
	"testing"

	"codex_go/protocol"
	codextui "codex_go/tui"
)

// Rust #65287 renders a failed wait as an error and keeps a target the wait never
// observed out of the completed list shown in the transcript.
func TestCollabWaitFailureRendersErrorTitleLikeRust(t *testing.T) {
	model := NewModel(codextui.NewState(nil), Options{Width: 80, Height: 24})
	states := map[string]protocol.CollabAgentState{
		"thread-child":   {Status: "completed", Message: stringPointerForTest("done")},
		"thread-foreign": {Status: "not_found"},
	}
	item := protocol.CollabToolCallItem(
		"wait-failed",
		"wait",
		"/root",
		[]string{"thread-child", "thread-foreign"},
		nil,
		states,
		"failed",
	)
	model.applyItemCompleted(&item)

	text := collabTranscriptText(model)
	if !strings.Contains(text, "Finished waiting with an error") {
		t.Fatalf("failed wait transcript = %q, want the error title", text)
	}
	if strings.Contains(text, "thread-foreign") {
		t.Fatalf("failed wait transcript listed the missing target: %q", text)
	}
	if !strings.Contains(text, "thread-child") {
		t.Fatalf("failed wait transcript dropped the observed target: %q", text)
	}
}

func stringPointerForTest(value string) *string { return &value }
