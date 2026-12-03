package codemode

import (
	"encoding/json"
	"testing"
)

// Rust's code-mode protocol declares content items as enum variants and its
// InputText variant has no skip_serializing_if, so an empty tool-output text is
// part of the wire body. The remote provider used to drop the empty field, which
// left a payload-less part in the custom tool call output: the provider answered
// that request with HTTP 200 and then closed the stream before
// response.completed, so the turn failed for a reason no event explained
// (sdktests command-empty-output).
func TestRemoteResponseContentItemsKeepEmptyTextLikeRust(t *testing.T) {
	high := ImageDetailHigh
	response := publicRemoteResponseForGeneration(RuntimeResponse{
		Variant: "Result",
		CellID:  CellID("cell-1"),
		ContentItems: []ContentItem{
			InputText(""),
			InputText("ok"),
			InputImage("data:image/png;base64,AAAA", &high),
			InputAudio("data:audio/wav;base64,AAAA"),
		},
	}, 1)

	encoded, err := json.Marshal(response.ContentItems)
	if err != nil {
		t.Fatalf("marshal content items: %v", err)
	}
	want := `[{"text":"","type":"input_text"},{"text":"ok","type":"input_text"},{"detail":"high","image_url":"data:image/png;base64,AAAA","type":"input_image"},{"audio_url":"data:audio/wav;base64,AAAA","type":"input_audio"}]`
	if string(encoded) != want {
		t.Fatalf("content items = %s, want %s", encoded, want)
	}
}

// The recorded Rust baseline for sdktests command-empty-output sent this exact
// custom tool call output body, empty second part included. The remote provider
// path must reproduce it.
func TestRemoteResponseMatchesRecordedEmptyToolOutputBody(t *testing.T) {
	response := publicRemoteResponseForGeneration(RuntimeResponse{
		Variant: "Result",
		CellID:  CellID("cell-1"),
		ContentItems: []ContentItem{
			InputText("Script completed\nWall time 0.5 seconds\nOutput:\n"),
			InputText(""),
		},
	}, 1)

	encoded, err := json.Marshal(response.ContentItems)
	if err != nil {
		t.Fatalf("marshal content items: %v", err)
	}
	want := `[{"text":"Script completed\nWall time 0.5 seconds\nOutput:\n","type":"input_text"},{"text":"","type":"input_text"}]`
	if string(encoded) != want {
		t.Fatalf("content items = %s, want %s", encoded, want)
	}
}
