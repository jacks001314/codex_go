package context

import (
	"testing"

	"codex_go/eventmap"
)

// Rust #66639 `strip_unsupported_media`: one pass replaces every media part the
// model cannot take, keeps the message annotations aligned, rewrites structured
// tool outputs in place, and clears image generation results only when images are
// unsupported.
func TestStripUnsupportedMediaReplacesBothModalitiesInOnePassLikeRust(t *testing.T) {
	items := []HistoryItem{
		{
			Kind: eventmap.ResponseMessage,
			Role: "user",
			ID:   "mixed",
			Content: []eventmap.ContentItem{
				{Kind: eventmap.ContentInputText, Text: "before"},
				{Kind: eventmap.ContentInputImage, ImageURL: "data:image/png;base64,AAA"},
				{Kind: eventmap.ContentInputAudio, Text: "audio"},
			},
			ContentItemKinds: []string{"user.text", "user.image", "user.audio"},
		},
		{
			Kind:            eventmap.ResponseOther,
			ID:              "call-1",
			WebSearchAction: "function_call_output",
			Content: []eventmap.ContentItem{
				{Kind: eventmap.ContentInputImage, ImageURL: "data:image/png;base64,BBB"},
				{Kind: eventmap.ContentInputText, Text: "kept"},
			},
			ContentItemKinds: []string{"tool.image", "tool.text"},
		},
		{Kind: eventmap.ResponseImageGeneration, ID: "image-1", ImageResult: "base64"},
	}

	StripUnsupportedMedia(&items, false, false)

	if len(items[0].Content) != 3 {
		t.Fatalf("content parts = %#v, want three aligned parts", items[0].Content)
	}
	if items[0].Content[0].Text != "before" {
		t.Fatalf("text part = %#v", items[0].Content[0])
	}
	if items[0].Content[1].Text != ImageOmittedPlaceholder || items[0].Content[2].Text != AudioOmittedPlaceholder {
		t.Fatalf("media placeholders = %#v", items[0].Content)
	}
	if items[0].ContentItemKinds[1] != UnsupportedImageKind || items[0].ContentItemKinds[2] != UnsupportedAudioKind {
		t.Fatalf("annotations = %#v", items[0].ContentItemKinds)
	}
	if items[1].Content[0].Text != ImageOmittedPlaceholder || items[1].Content[1].Text != "kept" {
		t.Fatalf("tool output = %#v", items[1].Content)
	}
	if items[1].ContentItemKinds[0] != UnsupportedImageKind || items[1].ContentItemKinds[1] != "tool.text" {
		t.Fatalf("tool output annotations = %#v", items[1].ContentItemKinds)
	}
	if items[2].ImageResult != "" {
		t.Fatalf("image generation result = %q, want it cleared", items[2].ImageResult)
	}
}

func TestStripUnsupportedMediaKeepsSupportedModalitiesLikeRust(t *testing.T) {
	newItems := func() []HistoryItem {
		return []HistoryItem{
			{
				Kind: eventmap.ResponseMessage,
				Role: "user",
				ID:   "mixed",
				Content: []eventmap.ContentItem{
					{Kind: eventmap.ContentInputImage, ImageURL: "data:image/png;base64,AAA"},
					{Kind: eventmap.ContentInputAudio, Text: "audio"},
				},
				ContentItemKinds: []string{"user.image", "user.audio"},
			},
			{Kind: eventmap.ResponseImageGeneration, ID: "image-1", ImageResult: "base64"},
		}
	}

	both := newItems()
	StripUnsupportedMedia(&both, true, true)
	if both[0].Content[0].Kind != eventmap.ContentInputImage || both[0].Content[1].Kind != eventmap.ContentInputAudio {
		t.Fatalf("supported media was rewritten: %#v", both[0].Content)
	}
	if both[1].ImageResult != "base64" {
		t.Fatalf("image generation result = %q, want it kept", both[1].ImageResult)
	}

	audioOnly := newItems()
	StripUnsupportedMedia(&audioOnly, true, false)
	if audioOnly[0].Content[0].Kind != eventmap.ContentInputImage {
		t.Fatalf("supported image was rewritten: %#v", audioOnly[0].Content[0])
	}
	if audioOnly[0].Content[1].Text != AudioOmittedPlaceholder {
		t.Fatalf("unsupported audio = %#v", audioOnly[0].Content[1])
	}
	if audioOnly[1].ImageResult != "base64" {
		t.Fatalf("image generation result = %q, want it kept without image stripping", audioOnly[1].ImageResult)
	}
}
