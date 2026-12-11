package compact

import (
	"strings"
	"testing"

	"codex_go/audioutil"
)

// Rust #66775: a tool output replay charges inline audio by duration, and an
// unreadable clip is capped at one full-length recording instead of its base64
// size, so a short recording with a large payload cannot dominate the context.
func TestInlineAudioHistoryBytesAreCappedLikeRust(t *testing.T) {
	url := "data:audio/wav;base64," + strings.Repeat("A", 100_000)
	item := Item{Type: "function_call_output", CallID: "clip", Content: []ContentPart{
		{Type: "input_audio", AudioURL: url},
	}}
	got := functionCallOutputModelVisibleBytes(&item)
	want := len("clip") + audioutil.MaxFileAudioTokens*4
	if got != want {
		t.Fatalf("model-visible bytes = %d, want %d", got, want)
	}
	if rawApprox := (len(url) + 3) / 4 * 4; got >= rawApprox {
		t.Fatalf("model-visible bytes = %d, want less than the raw payload cost %d", got, rawApprox)
	}

	// A measured recording keeps its duration charge.
	measured := Item{Type: "function_call_output", CallID: "clip", Content: []ContentPart{
		{Type: "input_audio", AudioURL: compactWavDataURL(t)},
	}}
	if got, want := functionCallOutputModelVisibleBytes(&measured), len("clip")+20*4; got != want {
		t.Fatalf("measured model-visible bytes = %d, want %d", got, want)
	}
}
