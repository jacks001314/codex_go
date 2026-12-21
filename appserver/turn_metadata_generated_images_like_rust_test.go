package appserver

// Mirrors Rust #66631 `turn_metadata_extractors/images_tests.rs`: a generated
// image keeps its status and lookup details, and only whether the revised prompt
// asks for a panorama — never the prompt text or the inline pixels.

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGeneratedImagePreservesPromptPresenceWithoutPromptOrPixelsLikeRust(t *testing.T) {
	for _, testCase := range []struct {
		item   map[string]any
		record string
	}{
		{
			item:   map[string]any{"type": "imageGeneration", "id": "image", "status": "completed", "result": "private pixels", "generationId": "gen"},
			record: `{"type":"generatedImage","generationId":"gen","status":"completed","fileId":null,"savedPath":null,"savedPathUri":null,"hasPanoramaPrompt":null,"failure":null,"transparentBackground":null}`,
		},
		{
			item: map[string]any{"type": "imageGeneration", "id": "image", "status": "completed", "result": "private pixels",
				"generationId": "gen", "revisedPrompt": "Blue square"},
			record: `{"type":"generatedImage","generationId":"gen","status":"completed","fileId":null,"savedPath":null,"savedPathUri":null,"hasPanoramaPrompt":false,"failure":null,"transparentBackground":null}`,
		},
		{
			item: map[string]any{"type": "imageGeneration", "id": "image", "status": "completed", "result": "private pixels",
				"generationId": "gen", "revisedPrompt": "EQUIRECTANGULAR landscape"},
			record: `{"type":"generatedImage","generationId":"gen","status":"completed","fileId":null,"savedPath":null,"savedPathUri":null,"hasPanoramaPrompt":true,"failure":null,"transparentBackground":null}`,
		},
	} {
		records, supported := extractTurnMetadataFacts(marshalTurnMetadataItem(t, testCase.item), false)
		if !supported {
			t.Fatalf("extract(%v) = unsupported, want the generated image recorded", testCase.item["revisedPrompt"])
		}
		if len(records) != 1 {
			t.Fatalf("records = %d, want one generated-image record", len(records))
		}
		encoded, err := json.Marshal(records)
		if err != nil {
			t.Fatalf("marshal records: %v", err)
		}
		if want := "[" + testCase.record + "]"; string(encoded) != want {
			t.Fatalf("records = %s, want %s", encoded, want)
		}
		if strings.Contains(string(encoded), "private pixels") || strings.Contains(string(encoded), "landscape") {
			t.Fatalf("records = %s, want no prompt text or inline pixels", encoded)
		}
	}
}

// A file-backed image and a saved path are lookup details clients need, so they
// are carried through with the failure and transparency facts.
func TestGeneratedImageKeepsLookupDetailsLikeRust(t *testing.T) {
	item := map[string]any{
		"type": "imageGeneration", "id": "image", "status": "failed",
		"fileId": "file-1", "savedPath": "/tmp/image.png", "transparentBackground": true,
		"failure": map[string]any{"type": "usageLimitExceeded", "limitId": "imagegen", "resetsAt": int64(60)},
	}
	records, supported := extractTurnMetadataFacts(marshalTurnMetadataItem(t, item), false)
	if !supported || len(records) != 1 {
		t.Fatalf("records = %v, want one generated-image record", records)
	}
	image := records[0].GeneratedImage
	if image == nil || image.FileID == nil || *image.FileID != "file-1" ||
		image.SavedPath == nil || *image.SavedPath != "/tmp/image.png" {
		t.Fatalf("generated image = %+v, want the file reference and saved path", image)
	}
	if image.TransparentBackground == nil || !*image.TransparentBackground || image.HasPanoramaPrompt != nil {
		t.Fatalf("generated image = %+v, want transparency kept and no panorama prompt", image)
	}

	encoded, err := json.Marshal(records)
	if err != nil {
		t.Fatalf("marshal records: %v", err)
	}
	var decoded []ThreadTurnMetadataRecord
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode records: %v", err)
	}
	if got, err := json.Marshal(decoded); err != nil || string(got) != string(encoded) {
		t.Fatalf("round trip = %s (err %v), want %s", got, err, encoded)
	}
	if !strings.Contains(string(encoded), `"failure":{"limitId":"imagegen","resetsAt":60,"type":"usageLimitExceeded"}`) {
		t.Fatalf("records = %s, want the structured failure carried through", encoded)
	}
}
