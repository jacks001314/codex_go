package memories

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"codex_go/config"
	contextfrag "codex_go/context"
)

func writeMemoryInstructionsSummary(t *testing.T, home string, version config.MemoryVersion, summary string) {
	t.Helper()
	root := RootForVersion(home, version)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", root, err)
	}
	if err := os.WriteFile(filepath.Join(root, MemorySummaryFilename), []byte(summary), 0o600); err != nil {
		t.Fatalf("WriteFile summary: %v", err)
	}
}

func fragmentTexts(fragments []contextfrag.Fragment) []string {
	texts := make([]string, 0, len(fragments))
	for _, fragment := range fragments {
		texts = append(texts, fragment.Body())
	}
	return texts
}

// TestBuildMemoryToolDeveloperInstructionsFragmentsV1LikeRust mirrors Rust
// #70557: V1 memory instructions stay in a single developer-policy fragment
// carrying the memories.instructions kind, with no chunking or byte cap.
func TestBuildMemoryToolDeveloperInstructionsFragmentsV1LikeRust(t *testing.T) {
	home := t.TempDir()
	writeMemoryInstructionsSummary(t, home, config.MemoryVersionV1, "v1\n\nproject conventions: use tabs\n")

	fragments := BuildMemoryToolDeveloperInstructionsFragmentsForVersion(home, config.MemoryVersionV1)
	if len(fragments) != 1 {
		t.Fatalf("V1 fragments = %d, want 1", len(fragments))
	}
	fragment := fragments[0]
	if fragment.Role() != contextfrag.RoleDeveloper {
		t.Fatalf("V1 fragment role = %q, want developer", fragment.Role())
	}
	if open, close := fragment.Markers(); open != "" || close != "" {
		t.Fatalf("V1 fragment markers = %q,%q, want empty", open, close)
	}
	if fragment.ContentKind() != contextfrag.MemoryReadInstructionsKind {
		t.Fatalf("V1 fragment kind = %q, want %q", fragment.ContentKind(), contextfrag.MemoryReadInstructionsKind)
	}
	complete := BuildMemoryToolDeveloperInstructionsForVersion(home, config.MemoryVersionV1)
	if fragment.Body() != complete {
		t.Fatalf("V1 fragment body differs from complete instructions: got %d bytes, want %d", len(fragment.Body()), len(complete))
	}
}

// TestBuildMemoryToolDeveloperInstructionsFragmentsV1IsNotTruncatedLikeRust
// pins that even an oversized V1 instruction string stays a single fragment:
// Rust V1 has no 8,900-byte fragment cap (that cap is V2 only).
func TestBuildMemoryToolDeveloperInstructionsFragmentsV1IsNotTruncatedLikeRust(t *testing.T) {
	home := t.TempDir()
	// Long enough that the rendered template (already ~7.4KB) exceeds 8,900
	// bytes even after the 2,500-token summary cap.
	summary := "v1\n" + strings.Repeat("line with long content\n", 2_000)
	writeMemoryInstructionsSummary(t, home, config.MemoryVersionV1, summary)
	complete := BuildMemoryToolDeveloperInstructionsForVersion(home, config.MemoryVersionV1)
	if len(complete) <= MemoryContextFragmentChunkBytes {
		t.Fatalf("test precondition: complete instructions = %d bytes, want > %d", len(complete), MemoryContextFragmentChunkBytes)
	}
	fragments := BuildMemoryToolDeveloperInstructionsFragmentsForVersion(home, config.MemoryVersionV1)
	if len(fragments) != 1 {
		t.Fatalf("V1 fragments = %d, want 1 (no V2 chunking)", len(fragments))
	}
	if fragments[0].Body() != complete {
		t.Fatalf("V1 fragment body was truncated: got %d bytes, want %d", len(fragments[0].Body()), len(complete))
	}
}

// TestBuildMemoryToolDeveloperInstructionsFragmentsV2PreservesEmojiSummaryLikeRust
// mirrors Rust's v2_prompt_preserves_the_summary_across_utf8_fragment_boundaries:
// a long emoji summary produces multiple typed fragments, each within the
// 8,900-byte cap, and joining every fragment restores the complete summary.
func TestBuildMemoryToolDeveloperInstructionsFragmentsV2PreservesEmojiSummaryLikeRust(t *testing.T) {
	home := t.TempDir()
	summary := strings.Repeat("📚", 2_200)
	writeMemoryInstructionsSummary(t, home, config.MemoryVersionV2, summary)

	fragments := BuildMemoryToolDeveloperInstructionsFragmentsForVersion(home, config.MemoryVersionV2)
	if len(fragments) <= 1 {
		t.Fatalf("V2 fragments = %d, want > 1", len(fragments))
	}
	var rendered strings.Builder
	for i, fragment := range fragments {
		if fragment.Role() != contextfrag.RoleDeveloper {
			t.Fatalf("fragment %d role = %q, want developer", i, fragment.Role())
		}
		if fragment.ContentKind() != contextfrag.MemoryReadInstructionsKind {
			t.Fatalf("fragment %d kind = %q, want %q", i, fragment.ContentKind(), contextfrag.MemoryReadInstructionsKind)
		}
		if len(fragment.Body()) > MemoryContextFragmentChunkBytes {
			t.Fatalf("fragment %d size = %d bytes, want <= %d", i, len(fragment.Body()), MemoryContextFragmentChunkBytes)
		}
		if !utf8.ValidString(fragment.Body()) {
			t.Fatalf("fragment %d is not valid UTF-8", i)
		}
		rendered.WriteString(fragment.Body())
	}
	complete := BuildMemoryToolDeveloperInstructionsForVersion(home, config.MemoryVersionV2)
	if rendered.String() != complete {
		t.Fatalf("joined fragments differ from complete V2 instructions: got %d bytes, want %d", rendered.Len(), len(complete))
	}
	// The complete rendered summary (as embedded in the V2 template) survives.
	// The summary is truncated at 2,500 tokens by the shared prompt builder; the
	// test asserts the joined fragments carry whatever the complete prompt
	// carries, including a long emoji run.
	if !strings.Contains(rendered.String(), strings.Repeat("📚", 100)) {
		t.Fatalf("joined V2 fragments lost the emoji summary")
	}
}

// TestBuildMemoryToolDeveloperInstructionsFragmentsGatesLikeRust pins the
// negative gates: missing or blank summary contributes no fragments.
func TestBuildMemoryToolDeveloperInstructionsFragmentsGatesLikeRust(t *testing.T) {
	missing := t.TempDir()
	if got := BuildMemoryToolDeveloperInstructionsFragmentsForVersion(missing, config.MemoryVersionV2); len(got) != 0 {
		t.Fatalf("missing summary fragments = %d, want 0", len(got))
	}
	blank := t.TempDir()
	writeMemoryInstructionsSummary(t, blank, config.MemoryVersionV2, "  \n\t\n")
	if got := BuildMemoryToolDeveloperInstructionsFragmentsForVersion(blank, config.MemoryVersionV2); len(got) != 0 {
		t.Fatalf("blank summary fragments = %d, want 0", len(got))
	}
}
