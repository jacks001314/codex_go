package appserver

// Mirrors Rust #69723 `turn_metadata/cache_tests.rs`
// (`image_facts_keep_public_attachment_coordinates_without_pixels`): inline
// image records carry the public coordinates of their image without its pixels,
// and an oversized client ID suppresses references while preserving the records.

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTurnMetadataImageFactsKeepPublicAttachmentCoordinatesWithoutPixelsLikeRust(t *testing.T) {
	png := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+j7n8AAAAASUVORK5CYII="
	dataURL := "data:image/png;base64," + png
	items := []turnMetadataItem{
		{ordinal: 1, itemID: "steer", payload: marshalTurnMetadataItem(t, map[string]any{
			"type": "userMessage", "id": "steer", "clientId": "upload",
			"content": []any{
				map[string]any{"type": "text", "text": "Compare"},
				map[string]any{"type": "image", "fileId": "first"},
				map[string]any{"type": "image", "url": dataURL, "detail": "high"},
			},
		})},
		{ordinal: 2, itemID: "generated", payload: marshalTurnMetadataItem(t, map[string]any{
			"type": "imageGeneration", "id": "generated", "status": "completed", "result": png,
		})},
		{ordinal: 3, itemID: "long-client-id", payload: marshalTurnMetadataItem(t, map[string]any{
			"type": "userMessage", "id": "long-client-id", "clientId": strings.Repeat("x", 257),
			"content": []any{
				map[string]any{"type": "image", "url": dataURL},
				map[string]any{"type": "image", "url": dataURL},
			},
		})},
	}
	facts := extractTurnMetadataItems(items, "turn")
	if len(facts) != 3 {
		t.Fatalf("contributions = %d, want 3", len(facts))
	}

	// An oversized client ID suppresses references without dropping the records.
	var legacy []map[string]any
	if err := json.Unmarshal([]byte(facts[2].records), &legacy); err != nil {
		t.Fatalf("decode legacy records: %v", err)
	}
	if len(legacy) != 2 {
		t.Fatalf("legacy records = %d, want 2", len(legacy))
	}
	for _, record := range legacy {
		if record["type"] != ThreadTurnMetadataSteerInlineImageRecordType {
			t.Fatalf("legacy record type = %v, want steerInlineImage", record["type"])
		}
		if value, ok := record["imageRef"]; ok {
			t.Fatalf("legacy record imageRef = %v, want an unset reference", value)
		}
	}

	// The steer keeps its attachment index in sourceKey; the generated image has
	// no source key. Neither record retains the inline pixels.
	for _, testCase := range []struct {
		contribution turnMetadataContribution
		index        int
		sourceKey    *string
	}{
		{facts[0], 2, stringPtr("upload:1")},
		{facts[1], 0, nil},
	} {
		if strings.Contains(testCase.contribution.records, png) {
			t.Fatalf("records retain inline pixels: %s", testCase.contribution.records)
		}
		var records []map[string]any
		if err := json.Unmarshal([]byte(testCase.contribution.records), &records); err != nil {
			t.Fatalf("decode records: %v", err)
		}
		ref, ok := records[testCase.index]["imageRef"].(map[string]any)
		if !ok {
			t.Fatalf("records[%d] carries no imageRef: %s", testCase.index, testCase.contribution.records)
		}
		want := map[string]any{
			"turnId": "turn", "itemId": testCase.contribution.itemID, "index": float64(testCase.index),
			"width": float64(1), "height": float64(1), "sourceKey": nil,
		}
		if testCase.sourceKey != nil {
			want["sourceKey"] = *testCase.sourceKey
		}
		encodedWant, err := json.Marshal(want)
		if err != nil {
			t.Fatalf("marshal expected reference: %v", err)
		}
		encodedGot, err := json.Marshal(ref)
		if err != nil {
			t.Fatalf("marshal reference: %v", err)
		}
		if string(encodedGot) != string(encodedWant) {
			t.Fatalf("imageRef = %s, want %s", encodedGot, encodedWant)
		}
	}

	// The inline image record keeps the client's detail beside its reference.
	var steer []map[string]any
	if err := json.Unmarshal([]byte(facts[0].records), &steer); err != nil {
		t.Fatalf("decode steer records: %v", err)
	}
	if steer[2]["detail"] != "high" {
		t.Fatalf("steer detail = %v, want high", steer[2]["detail"])
	}

	// The cache stores records as JSON and the reader serves them again, so the
	// new image reference and detail fields must survive a decode.
	var restored []ThreadTurnMetadataRecord
	if err := json.Unmarshal([]byte(facts[0].records), &restored); err != nil {
		t.Fatalf("decode restored records: %v", err)
	}
	inline := restored[2].SteerInlineImage
	if inline == nil || inline.ImageRef == nil || inline.ImageRef.SourceKey == nil ||
		*inline.ImageRef.SourceKey != "upload:1" || inline.Detail == nil || *inline.Detail != "high" {
		t.Fatalf("restored inline image = %+v, want the reference and detail kept", inline)
	}
}

// The generated-image record now also carries the backend's generation ID and
// the environment-qualified saved path, serialized like Rust's record fields.
func TestGeneratedImageMetadataKeepsGenerationIDAndSavedPathURILikeRust(t *testing.T) {
	item := map[string]any{
		"type": "imageGeneration", "id": "image", "status": "completed",
		"result": "private pixels", "generationId": "gen",
		"savedPathUri": "env://build/work/image.png",
	}
	records, supported := extractTurnMetadataFacts(marshalTurnMetadataItem(t, item), true)
	if !supported || len(records) != 1 || records[0].GeneratedImage == nil {
		t.Fatalf("records = %v, want one generated-image record", records)
	}
	encoded, err := json.Marshal(records)
	if err != nil {
		t.Fatalf("marshal records: %v", err)
	}
	want := `[{"type":"generatedImage","generationId":"gen","status":"completed","fileId":null,` +
		`"savedPath":null,"savedPathUri":"env://build/work/image.png","hasPanoramaPrompt":null,` +
		`"failure":null,"transparentBackground":null}]`
	if string(encoded) != want {
		t.Fatalf("records = %s, want %s", encoded, want)
	}
	if strings.Contains(string(encoded), "private pixels") {
		t.Fatalf("records = %s, want no inline pixels", encoded)
	}
}
