package compact

// Mirrors Rust #66512: compaction drops inline transcript slots when it rebuilds
// a message without its media, and prefix truncation forgets only the slots of
// the recordings that left.

import "testing"

func inlineTranscriptSlotItem(t *testing.T, slots []any) Item {
	t.Helper()
	item := Item{
		ID:   "msg-1",
		Type: "message",
		Role: "user",
		Content: []ContentPart{
			{Type: "input_text", Text: "Listen"},
			{Type: "input_audio", AudioURL: "data:audio/wav;base64,AAAA"},
		},
		Data: map[string]any{},
	}
	writeItemHarnessMetadata(&item, map[string]any{
		FileAudioTranscriptsMetadataKey:   map[string]any{"file-1": "uploaded words"},
		InlineAudioTranscriptsMetadataKey: slots,
	})
	return item
}

func TestClearAudioTranscriptsDropsBothSidecarsLikeRust(t *testing.T) {
	item := inlineTranscriptSlotItem(t, []any{"inline words"})
	ClearAudioTranscripts(&item)
	metadata := itemHarnessMetadata(item)
	if _, ok := metadata[FileAudioTranscriptsMetadataKey]; ok {
		t.Fatal("uploaded transcripts survived a rebuilt message")
	}
	if _, ok := metadata[InlineAudioTranscriptsMetadataKey]; ok {
		t.Fatal("inline slots survived a rebuilt message")
	}
	if ItemHasInlineAudioTranscripts(&item) {
		t.Fatal("ItemHasInlineAudioTranscripts() = true after the clear")
	}
}

func TestItemWithoutAudioTranscriptsStripsInlineSlotsLikeRust(t *testing.T) {
	item := inlineTranscriptSlotItem(t, []any{"inline words"})
	cleaned := ItemWithoutAudioTranscripts(item)
	if ItemHasInlineAudioTranscripts(&cleaned) || ItemHasFileAudioTranscripts(&cleaned) {
		t.Fatalf("cleaned metadata = %#v", itemHarnessMetadata(cleaned))
	}
	if !ItemHasInlineAudioTranscripts(&item) {
		t.Fatal("the source item was mutated")
	}
}

func TestPrefixTruncationDropsOnlyDiscardedInlineSlotsLikeRust(t *testing.T) {
	item := inlineTranscriptSlotItem(t, []any{"first words", "second words"})
	DropDiscardedInlineAudioTranscripts(&item, []ContentPart{
		{Type: "input_audio", AudioURL: "data:audio/wav;base64,AAAA"},
	})
	slots, ok := inlineAudioTranscriptSlots(itemHarnessMetadata(item)[InlineAudioTranscriptsMetadataKey])
	if !ok || len(slots) != 1 || slots[0] != "second words" {
		t.Fatalf("slots = %#v, want only the retained recording", slots)
	}

	// A discarded uploaded clip carries no inline slot, so nothing is dropped.
	uploaded := inlineTranscriptSlotItem(t, []any{"first words", "second words"})
	DropDiscardedInlineAudioTranscripts(&uploaded, []ContentPart{{Type: "input_audio", FileID: "file-9"}})
	if slots, ok := inlineAudioTranscriptSlots(itemHarnessMetadata(uploaded)[InlineAudioTranscriptsMetadataKey]); !ok || len(slots) != 2 {
		t.Fatalf("slots = %#v, want both retained", slots)
	}

	// Dropping every slot removes the key so a rebuilt item carries no stale
	// positional evidence.
	all := inlineTranscriptSlotItem(t, []any{"only words"})
	DropDiscardedInlineAudioTranscripts(&all, []ContentPart{{Type: "input_audio", AudioURL: "data:audio/wav;base64,AAAA"}})
	if _, ok := itemHarnessMetadata(all)[InlineAudioTranscriptsMetadataKey]; ok {
		t.Fatal("an emptied slot list survived")
	}
}

// Media truncation reaches the slot alignment through the retained-history
// rewrite, not only through the helper: recordings that leave with the
// discarded prefix take their positional transcript with them.
func TestMediaTruncationAlignsInlineSlotsThroughTheRetainedRewriteLikeRust(t *testing.T) {
	item := inlineTranscriptSlotItem(t, []any{"first words", "second words"})
	item.Content = []ContentPart{
		{Type: "input_audio", AudioURL: "data:audio/wav;base64,AAAA"},
		{Type: "input_audio", AudioURL: "data:audio/wav;base64,BBBB"},
		{Type: "input_text", Text: "kept tail text long enough that the budget runs out before the recordings"},
	}
	truncated, ok := truncateRetainedMessageWithMedia(item, 1, false, nil)
	if !ok {
		t.Fatal("truncateRetainedMessageWithMedia() = not retained, want the tail text")
	}
	for _, part := range truncated.Content {
		if retainedContentPartKind(part) == "input_audio" {
			t.Fatalf("retained content = %#v, want the recordings truncated away", truncated.Content)
		}
	}
	if ItemHasInlineAudioTranscripts(&truncated) {
		t.Fatalf("metadata = %#v, want the discarded recordings' slots dropped", itemHarnessMetadata(truncated))
	}
}
