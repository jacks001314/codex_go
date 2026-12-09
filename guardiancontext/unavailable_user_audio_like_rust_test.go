package guardiancontext

// Mirrors Rust #66512 `AudioTranscript::UnavailableUserInput`: a mixed prompt
// whose recording sits outside the host's transcription scope becomes explicit
// evidence instead of disappearing from the review.

import "testing"

func TestUnavailableUserAudioTranscriptKeepsTurnEvidenceLikeRust(t *testing.T) {
	entry := CollectAudioTranscript(
		AudioTranscript{Source: AudioTranscriptUnavailableUserInput, TurnID: "turn-7"},
		ConversationTranscriptOptions{IncludeToolOutputs: true},
	)
	if entry == nil {
		t.Fatal("the evidence gap was dropped")
	}
	if got, want := entry.Kind.Role(), `audio unavailable (recording submitted on user turn "turn-7")`; got != want {
		t.Fatalf("role = %q, want %q", got, want)
	}
	if entry.Text != "At least one recording on this turn has no transcript." {
		t.Fatalf("text = %q", entry.Text)
	}
	if entry.OriginalBytes != len(entry.Text) {
		t.Fatalf("original bytes = %d, want %d", entry.OriginalBytes, len(entry.Text))
	}
	if entry.Kind.Kind != ConversationTranscriptUserAudio {
		t.Fatalf("kind = %v, want the user-audio pool", entry.Kind.Kind)
	}
}
