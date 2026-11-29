package tea

import (
	"os"
	"path/filepath"
	"testing"

	"codex_go/tui/pets"
	"codex_go/tui/transcript_image"
)

func TestTranscriptImageCacheKeepsMarkdownFailuresLikeRust(t *testing.T) {
	var cache transcriptImageCache
	missing := filepath.Join(t.TempDir(), "missing.png")
	if image := cache.load(missing, 40, pets.ImageProtocolKitty, transcript_image.CellSize{}, true, false); image != nil {
		t.Fatalf("missing image loaded: %#v", image)
	}
	if len(cache.entries) != 1 || len(cache.order) != 1 {
		t.Fatalf("missing failure was not cached: entries=%d order=%d", len(cache.entries), len(cache.order))
	}

	invalid := filepath.Join(t.TempDir(), "invalid.png")
	if err := os.WriteFile(invalid, []byte("not an image"), 0o600); err != nil {
		t.Fatalf("write invalid image: %v", err)
	}
	if image := cache.load(invalid, 40, pets.ImageProtocolKitty, transcript_image.CellSize{}, true, false); image != nil {
		t.Fatalf("invalid image loaded: %#v", image)
	}
	if len(cache.entries) != 2 || len(cache.order) != 2 {
		t.Fatalf("decode failure was not cached: entries=%d order=%d", len(cache.entries), len(cache.order))
	}
}

func TestTranscriptImageCacheBoundsMarkdownFailuresAtThirtyTwoLikeRust(t *testing.T) {
	var cache transcriptImageCache
	dir := t.TempDir()
	for index := 0; index < 33; index++ {
		path := filepath.Join(dir, "missing-"+string(rune('a'+index))+".png")
		cache.load(path, 40, pets.ImageProtocolKitty, transcript_image.CellSize{}, true, false)
	}
	if len(cache.entries) != 32 || len(cache.order) != 32 {
		t.Fatalf("failure cache size = entries %d, order %d; want 32", len(cache.entries), len(cache.order))
	}
}

func TestTranscriptImageCacheRetriesChangedMarkdownFailuresLikeRust(t *testing.T) {
	var cache transcriptImageCache
	dir := t.TempDir()
	cell := transcript_image.CellSize{Width: 8, Height: 16}

	missing := filepath.Join(dir, "later.png")
	if image := cache.load(missing, 40, pets.ImageProtocolKitty, cell, true, false); image != nil {
		t.Fatalf("missing image loaded: %#v", image)
	}
	writeTranscriptTestPNGFile(t, missing, 24, 16)
	if image := cache.load(missing, 40, pets.ImageProtocolKitty, cell, true, false); image == nil {
		t.Fatal("created image remained hidden by its negative cache entry")
	}

	invalid := filepath.Join(dir, "replaced.png")
	if err := os.WriteFile(invalid, []byte("not an image"), 0o600); err != nil {
		t.Fatalf("write invalid image: %v", err)
	}
	if image := cache.load(invalid, 40, pets.ImageProtocolKitty, cell, true, false); image != nil {
		t.Fatalf("invalid image loaded: %#v", image)
	}
	writeTranscriptTestPNGFile(t, invalid, 32, 20)
	if image := cache.load(invalid, 40, pets.ImageProtocolKitty, cell, true, false); image == nil {
		t.Fatal("replaced image remained hidden by its decode-failure cache entry")
	}
	if len(cache.order) != 2 {
		t.Fatalf("cache order contains duplicate retries: %#v", cache.order)
	}
}
