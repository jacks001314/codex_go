package appserver

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseInjectedItemsChecksImagesBeforeRetentionLikeRust(t *testing.T) {
	raw := json.RawMessage(`{"item":{"type":"message","role":"user","content":[{"type":"input_image","image_url":"https://example.com/image.png"}]},"retention":"always"}`)
	_, err := parseInjectedItems([]json.RawMessage{raw})
	if err == nil || !strings.Contains(err.Error(), "remote image URL") {
		t.Fatalf("parseInjectedItems() error = %v, want remote image rejection", err)
	}
}
