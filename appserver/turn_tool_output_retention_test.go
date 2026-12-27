package appserver

import (
	"reflect"
	"testing"

	"codex_go/session"
	"codex_go/turn"
)

// TestStandaloneToolOutputRetentionAnnotationLikeRust mirrors Rust #61344
// `pending_turn_input`: a retained, named client tool output carries an
// explicit `retain_across_windows` decision, while an ordinary output stays
// unmarked.
func TestStandaloneToolOutputRetentionAnnotationLikeRust(t *testing.T) {
	retained := standaloneToolOutputInputItem(&turn.TurnToolOutput{
		Name:      "inspect",
		Namespace: "example",
		Output:    turn.ToolOutputText("Inspect the failing tests."),
		Retain:    true,
	}, true)
	want := map[string]any{
		"type":      "function_call_output",
		"name":      "inspect",
		"namespace": "example",
		"output":    "Inspect the failing tests.",
	}
	if !reflect.DeepEqual(retained, want) {
		t.Fatalf("model input = %#v, want %#v without harness metadata", retained, want)
	}

	ordinary := standaloneToolOutputInputItem(&turn.TurnToolOutput{Name: "inspect", Output: turn.ToolOutputText("done")}, true)
	object, _ := ordinary.(map[string]any)
	if _, marked := object["harness_metadata"]; marked {
		t.Fatalf("ordinary output carries retention metadata: %#v", ordinary)
	}

	// The retention decision lives on the persisted display item's harness
	// sidecar instead of the model request body.
	item := standaloneToolOutputSessionItem("turn-1", &turn.TurnToolOutput{
		Name: "inspect", Namespace: "example", Output: turn.ToolOutputText("Inspect the failing tests."), Retain: true,
	}, "fco_0195f4a6-2f7e-7c35-9f0b-1a2b3c4d5e6f", true, fixedTime())
	metadata := session.ItemHarnessMetadata(&item)
	if metadata["retain_across_windows"] != true {
		t.Fatalf("persisted harness metadata = %#v, want retain_across_windows", metadata)
	}
	unretained := standaloneToolOutputSessionItem("turn-1", &turn.TurnToolOutput{Name: "inspect", Output: turn.ToolOutputText("done")}, "fco_0195f4a6-2f7e-7c35-9f0b-1a2b3c4d5e6f", true, fixedTime())
	if _, marked := session.ItemHarnessMetadata(&unretained)["retain_across_windows"]; marked {
		t.Fatalf("ordinary persisted output carries retention metadata: %#v", unretained)
	}
}
