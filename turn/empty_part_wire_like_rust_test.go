package turn

import (
	"encoding/json"
	"testing"
)

// Rust's FunctionCallOutputContentItem enum serializes only the fields of the
// active variant, and InputText has no skip_serializing_if, so an empty text
// part is {"type":"input_text","text":""}. Go dropped the empty field, sent a
// payload-less part, and the provider closed the stream before
// response.completed (sdktests command-empty-output).
func TestFunctionCallOutputContentItemWireShapeMatchesRust(t *testing.T) {
	payload := NewFunctionCallOutputPayload([]FunctionCallOutputContentItem{{Type: "input_text"}}, nil)
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if got, want := string(encoded), `[{"type":"input_text","text":""}]`; got != want {
		t.Fatalf("empty text part = %s, want %s", got, want)
	}

	inlineImage := NewFunctionCallOutputPayload([]FunctionCallOutputContentItem{
		{Type: "input_text", Text: "Captured."},
		{Type: "input_image", ImageURL: "data:image/png;base64,AAAA"},
	}, nil)
	encoded, err = json.Marshal(inlineImage)
	if err != nil {
		t.Fatalf("marshal inline image payload: %v", err)
	}
	if got, want := string(encoded), `[{"type":"input_text","text":"Captured."},{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]`; got != want {
		t.Fatalf("inline image payload = %s, want %s", got, want)
	}

	fileImage := NewFunctionCallOutputPayload([]FunctionCallOutputContentItem{
		{Type: "input_image", FileID: "file-123"},
	}, nil)
	encoded, err = json.Marshal(fileImage)
	if err != nil {
		t.Fatalf("marshal file image payload: %v", err)
	}
	if got, want := string(encoded), `[{"type":"input_image","file_id":"file-123"}]`; got != want {
		t.Fatalf("file image payload = %s, want %s", got, want)
	}

	detail := "high"
	detailed := NewFunctionCallOutputPayload([]FunctionCallOutputContentItem{
		{Type: "input_image", ImageURL: "data:image/png;base64,AAAA", Detail: &detail},
	}, nil)
	encoded, err = json.Marshal(detailed)
	if err != nil {
		t.Fatalf("marshal detailed image payload: %v", err)
	}
	if got, want := string(encoded), `[{"type":"input_image","image_url":"data:image/png;base64,AAAA","detail":"high"}]`; got != want {
		t.Fatalf("detailed image payload = %s, want %s", got, want)
	}
}
