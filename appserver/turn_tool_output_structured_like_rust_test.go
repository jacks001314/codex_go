package appserver

import (
	"encoding/json"
	"testing"

	"codex_go/session"
	"codex_go/turn"
)

// Rust #41002 emits a structured FunctionCallOutputBody unchanged so inline
// images survive into the model request, while a text body stays a plain string.
func TestStandaloneToolOutputInputItemStructuredLikeRust(t *testing.T) {
	structured := standaloneToolOutputInputItem(&turn.TurnToolOutput{
		Name: "screenshot",
		Output: turn.ToolOutputContentItems(
			turn.FunctionCallOutputContentItem{Type: "input_text", Text: "Captured."},
			turn.FunctionCallOutputContentItem{Type: "input_image", ImageURL: "data:image/png;base64,AAAA"},
		),
	}, false)
	item, ok := structured.(map[string]any)
	if !ok {
		t.Fatalf("standalone tool output = %#v, want a map", structured)
	}
	body, ok := item["output"].([]turn.FunctionCallOutputContentItem)
	if !ok || len(body) != 2 {
		t.Fatalf("structured output body = %#v, want two content items", item["output"])
	}
	if body[1].ImageURL != "data:image/png;base64,AAAA" {
		t.Fatalf("structured output image = %#v", body[1])
	}

	text := standaloneToolOutputInputItem(&turn.TurnToolOutput{Name: "inspect", Output: turn.ToolOutputText("done")}, false)
	if got := text.(map[string]any)["output"]; got != "done" {
		t.Fatalf("text output body = %#v, want the plain string", got)
	}
}

func TestStandaloneToolOutputModelInputCarriesOnlyWireFieldsLikeRust(t *testing.T) {
	input := standaloneToolOutputInputItemWithID(&turn.TurnToolOutput{
		Name:      "send_message_to_thread",
		Namespace: "codex_app",
		Output:    turn.ToolOutputText("Start a delegated turn."),
		Kind:      "delegation",
		Retain:    true,
	}, "fco_0195f4a6-2f7e-7c35-9f0b-1a2b3c4d5e6f")
	encoded, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("marshal tool output: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode tool output: %v", err)
	}
	want := map[string]any{
		"id":        "fco_0195f4a6-2f7e-7c35-9f0b-1a2b3c4d5e6f",
		"type":      "function_call_output",
		"name":      "send_message_to_thread",
		"namespace": "codex_app",
		"output":    "Start a delegated turn.",
	}
	if len(decoded) != len(want) {
		t.Fatalf("model input = %#v, want exactly %#v", decoded, want)
	}
	for key, value := range want {
		if decoded[key] != value {
			t.Fatalf("model input %s = %#v, want %#v", key, decoded[key], value)
		}
	}
	for _, forbidden := range []string{"kind", "is_steer", "isSteer", "retain", "harness_metadata", "call_id"} {
		if _, present := decoded[forbidden]; present {
			t.Fatalf("model input leaked %s: %#v", forbidden, decoded)
		}
	}
}

func TestStandaloneToolOutputSessionItemKeepsSidecarAndStructuredReplayLikeRust(t *testing.T) {
	structured := turn.TurnToolOutput{
		Name:      "screenshot",
		Namespace: "tools",
		Output: turn.ToolOutputContentItems(
			turn.FunctionCallOutputContentItem{Type: "input_text", Text: "Captured."},
			turn.FunctionCallOutputContentItem{Type: "input_image", ImageURL: "data:image/png;base64,AAAA"},
		),
		Kind:   "toolResult",
		Retain: true,
	}
	item := standaloneToolOutputSessionItem("turn-1", &structured, "fco_0195f4a6-2f7e-7c35-9f0b-1a2b3c4d5e6f", true, fixedTime())
	if item.ID != "fco_0195f4a6-2f7e-7c35-9f0b-1a2b3c4d5e6f" || item.ResponseItemID != item.ID {
		t.Fatalf("item ids = %q/%q, want the same fco id", item.ID, item.ResponseItemID)
	}
	if item.Type != "function_call_output" || item.Name != "screenshot" || item.Namespace != "tools" || item.Text != "Captured." {
		t.Fatalf("session item = %#v", item)
	}
	if item.Data["kind"] != "toolResult" {
		t.Fatalf("display kind = %#v", item.Data["kind"])
	}
	metadata := session.ItemHarnessMetadata(&item)
	if metadata["retain_across_windows"] != true {
		t.Fatalf("harness metadata = %#v", metadata)
	}
	var raw map[string]any
	if err := json.Unmarshal(item.Raw, &raw); err != nil {
		t.Fatalf("decode raw: %v", err)
	}
	if raw["id"] != item.ID {
		t.Fatalf("raw id = %#v, want %s", raw["id"], item.ID)
	}
	for _, forbidden := range []string{"kind", "is_steer", "isSteer", "retain", "harness_metadata", "call_id"} {
		if _, present := raw[forbidden]; present {
			t.Fatalf("response item leaked %s: %#v", forbidden, raw)
		}
	}
	body, ok := raw["output"].([]any)
	if !ok || len(body) != 2 {
		t.Fatalf("response item output = %#v, want the structured content list", raw["output"])
	}

	threadItem := BuildThreadItem(item)
	encoded, err := json.Marshal(&threadItem)
	if err != nil {
		t.Fatalf("marshal thread item: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode thread item: %v", err)
	}
	if decoded["kind"] != "toolResult" {
		t.Fatalf("thread item kind = %#v", decoded["kind"])
	}
	output, ok := decoded["output"].([]any)
	if !ok || len(output) != 2 {
		t.Fatalf("thread item output = %#v, want the structured content list", decoded["output"])
	}
	if threadItemIsDeliveredPrompt(threadItem) {
		t.Fatalf("structured tool result was classified as a delivered prompt: %#v", decoded)
	}
}
