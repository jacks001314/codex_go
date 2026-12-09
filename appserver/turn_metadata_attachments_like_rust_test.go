package appserver

// Mirrors Rust #66597 `turn_metadata_extractors/attachments_tests.rs`: the
// opening prompt records supplied image paths as attachments, and a steer emits
// one record per supported input with its original content index, leaving
// data-URL image bytes addressable from the input instead of the metadata.

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestSuppliedImagesKeepPathsAndOriginalPreviewIndexesLikeRust(t *testing.T) {
	prompt := marshalTurnMetadataItem(t, map[string]any{
		"type": "userMessage",
		"id":   "prompt",
		"content": []any{
			map[string]any{"type": "localImage", "path": "photo.png"},
		},
	})
	records, supported := extractTurnMetadataFacts(prompt, true)
	if !supported {
		t.Fatal("prompt extract() = unsupported, want the supplied image recorded")
	}
	assertTurnMetadataRecords(t, records, `[{"type":"attachment","path":"photo.png"}]`)

	steer := marshalTurnMetadataItem(t, map[string]any{
		"type":     "userMessage",
		"id":       "steer",
		"clientId": "voice-1",
		"content": []any{
			map[string]any{"type": "text", "text": "Compare"},
			map[string]any{"type": "image", "url": "DATA:image/png;base64,private"},
		},
	})
	records, supported = extractTurnMetadataFacts(steer, false)
	if !supported {
		t.Fatal("steer extract() = unsupported, want the steering inputs recorded")
	}
	assertTurnMetadataRecords(t, records, `[`+
		`{"type":"steer","contentIndex":0,"clientId":"voice-1",`+
		`"input":{"type":"text","text":"Compare","text_elements":[]}},`+
		`{"type":"steerInlineImage","contentIndex":1}]`)
}

func TestSuppliedAudioLeavesTheTurnUnavailableLikeRust(t *testing.T) {
	for _, inputType := range []string{"audio", "localAudio"} {
		item := marshalTurnMetadataItem(t, map[string]any{
			"type": "userMessage",
			"id":   "prompt",
			"content": []any{
				map[string]any{"type": inputType},
			},
		})
		if _, supported := extractTurnMetadataFacts(item, false); supported {
			t.Fatalf("%s extract() = supported, want the turn left unavailable", inputType)
		}
	}
}

// A summary prompt skips inputs it cannot represent, while a steer records them.
func TestSuppliedInputsSkipUnrepresentedSummaryEntriesLikeRust(t *testing.T) {
	item := marshalTurnMetadataItem(t, map[string]any{
		"type": "userMessage",
		"id":   "prompt",
		"content": []any{
			map[string]any{"type": "text", "text": "Plan the work"},
			map[string]any{"type": "localImage", "path": "diagram.png"},
			map[string]any{"type": "image", "url": "data:image/png;base64,inline"},
		},
	})
	records, supported := extractTurnMetadataFacts(item, true)
	if !supported {
		t.Fatal("summary extract() = unsupported, want the supplied image recorded")
	}
	assertTurnMetadataRecords(t, records, `[{"type":"attachment","path":"diagram.png"}]`)

	records, supported = extractTurnMetadataFacts(item, false)
	if !supported {
		t.Fatal("steer extract() = unsupported, want every input recorded")
	}
	assertTurnMetadataRecords(t, records, `[`+
		`{"type":"steer","contentIndex":0,"input":{"type":"text","text":"Plan the work","text_elements":[]}},`+
		`{"type":"steer","contentIndex":1,"input":{"type":"localImage","path":"diagram.png"}},`+
		`{"type":"steerInlineImage","contentIndex":2}]`)
}

// The cache stores records as JSON and the reader serves them again, so every
// variant must round-trip unchanged.
func TestSuppliedRecordVariantsRoundTripThroughTheCacheLikeRust(t *testing.T) {
	steer := marshalTurnMetadataItem(t, map[string]any{
		"type":     "userMessage",
		"id":       "steer",
		"clientId": "voice-9",
		"content": []any{
			map[string]any{"type": "image", "url": "data:image/png;base64,private"},
			map[string]any{"type": "text", "text": "Then summarize"},
		},
	})
	records, supported := extractTurnMetadataFacts(steer, false)
	if !supported {
		t.Fatal("steer extract() = unsupported, want the steering inputs recorded")
	}
	encoded, err := json.Marshal(records)
	if err != nil {
		t.Fatalf("marshal records: %v", err)
	}
	var decoded []ThreadTurnMetadataRecord
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode records: %v", err)
	}
	assertTurnMetadataRecords(t, decoded, string(encoded))
	if decoded[0].SteerInlineImage == nil || decoded[0].SteerInlineImage.ClientID == nil ||
		*decoded[0].SteerInlineImage.ClientID != "voice-9" {
		t.Fatalf("decoded inline image = %+v, want the client ID kept on the first record", decoded[0].SteerInlineImage)
	}
	if decoded[1].Steer == nil || decoded[1].Steer.ClientID != nil {
		t.Fatalf("decoded steer = %+v, want the client ID only on the first record", decoded[1].Steer)
	}
}

func marshalTurnMetadataItem(t *testing.T, item map[string]any) []byte {
	t.Helper()
	payload, err := json.Marshal(item)
	if err != nil {
		t.Fatalf("marshal item: %v", err)
	}
	return payload
}

// assertTurnMetadataRecords compares the records with Rust's expected shape.
// The comparison is over decoded JSON: the steer record carries the client's own
// input entry, and Go marshals its members in map order, which no client can
// observe because JSON objects are unordered.
func assertTurnMetadataRecords(t *testing.T, records []ThreadTurnMetadataRecord, want string) {
	t.Helper()
	encoded, err := json.Marshal(records)
	if err != nil {
		t.Fatalf("marshal records: %v", err)
	}
	var gotDecoded, wantDecoded any
	if err := json.Unmarshal(encoded, &gotDecoded); err != nil {
		t.Fatalf("decode records: %v", err)
	}
	if err := json.Unmarshal([]byte(want), &wantDecoded); err != nil {
		t.Fatalf("decode expected records: %v", err)
	}
	if !reflect.DeepEqual(gotDecoded, wantDecoded) {
		t.Fatalf("records = %s, want %s", encoded, want)
	}
}
