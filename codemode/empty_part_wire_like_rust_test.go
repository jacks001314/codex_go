package codemode

import (
	"encoding/json"
	"testing"
)

// Rust's code-mode protocol declares its content items as enum variants:
// InputText { text } without skip_serializing_if, InputImage { image_url,
// detail }, InputAudio { audio_url }. Go's flat struct used omitempty, so an
// empty tool-output text became a payload-less {"type":"input_text"} part. A
// provider answers that body with HTTP 200 and then closes the stream before
// response.completed (sdktests command-empty-output), while the Rust baseline
// sends {"type":"input_text","text":""} for the same turn.
func TestContentItemWireShapeMatchesRustVariants(t *testing.T) {
	empty, err := json.Marshal(InputText(""))
	if err != nil {
		t.Fatalf("marshal empty input text: %v", err)
	}
	if got, want := string(empty), `{"type":"input_text","text":""}`; got != want {
		t.Fatalf("empty input text = %s, want %s", got, want)
	}

	text, err := json.Marshal(InputText("ok"))
	if err != nil {
		t.Fatalf("marshal input text: %v", err)
	}
	if got, want := string(text), `{"type":"input_text","text":"ok"}`; got != want {
		t.Fatalf("input text = %s, want %s", got, want)
	}

	image, err := json.Marshal(InputImage("data:image/png;base64,AAAA", nil))
	if err != nil {
		t.Fatalf("marshal input image: %v", err)
	}
	if got, want := string(image), `{"type":"input_image","image_url":"data:image/png;base64,AAAA"}`; got != want {
		t.Fatalf("input image = %s, want %s", got, want)
	}

	high := ImageDetailHigh
	detailed, err := json.Marshal(InputImage("data:image/png;base64,AAAA", &high))
	if err != nil {
		t.Fatalf("marshal detailed input image: %v", err)
	}
	if got, want := string(detailed), `{"type":"input_image","image_url":"data:image/png;base64,AAAA","detail":"high"}`; got != want {
		t.Fatalf("detailed input image = %s, want %s", got, want)
	}

	audio, err := json.Marshal(InputAudio("data:audio/wav;base64,AAAA"))
	if err != nil {
		t.Fatalf("marshal input audio: %v", err)
	}
	if got, want := string(audio), `{"type":"input_audio","audio_url":"data:audio/wav;base64,AAAA"}`; got != want {
		t.Fatalf("input audio = %s, want %s", got, want)
	}
}

// The recorded Rust baseline for sdktests command-empty-output wrote this exact
// tool-output body. The Go side must reproduce it byte for byte, including the
// empty second part.
func TestContentItemMatchesRecordedRustToolOutputBody(t *testing.T) {
	body := []ContentItem{
		InputText("Script completed\nWall time 0.5 seconds\nOutput:\n"),
		InputText(""),
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	want := `[{"type":"input_text","text":"Script completed\nWall time 0.5 seconds\nOutput:\n"},{"type":"input_text","text":""}]`
	if string(encoded) != want {
		t.Fatalf("body = %s, want %s", encoded, want)
	}
}
