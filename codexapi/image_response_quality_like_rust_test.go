package codexapi

import (
	"encoding/json"
	"strings"
	"testing"
)

// Rust #67077: the image backend can report quality values outside the set the
// client can request, so `ImageResponse` no longer carries a quality at all and
// an unfamiliar value cannot cost the caller its images.
func TestImageResponseAcceptsUnknownQualityLikeRust(t *testing.T) {
	body := `{
		"created": 1,
		"background": "opaque",
		"data": [{"b64_json": "REDACT"}],
		"output_format": "png",
		"quality": "future-quality",
		"size": "1024x1536"
	}`
	var response ImageResponse
	if err := json.Unmarshal([]byte(body), &response); err != nil {
		t.Fatalf("unknown quality must not fail the response: %v", err)
	}
	if len(response.Data) != 1 || response.Data[0].B64JSON != "REDACT" {
		t.Fatalf("data = %#v, want the single returned image", response.Data)
	}
	if response.Background == nil || *response.Background != ImageBackgroundOpaque {
		t.Fatalf("background = %#v, want %q", response.Background, ImageBackgroundOpaque)
	}
	if response.Size == nil || *response.Size != "1024x1536" {
		t.Fatalf("size = %#v, want 1024x1536", response.Size)
	}

	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "quality") {
		t.Fatalf("re-encoded response leaked a quality: %s", encoded)
	}
}
