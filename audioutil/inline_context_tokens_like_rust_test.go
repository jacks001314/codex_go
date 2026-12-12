package audioutil

import (
	"encoding/base64"
	"strings"
	"testing"
)

// Rust #66775: an inline clip whose duration cannot be read is charged at most
// one full-length recording instead of its base64 size.
func TestEstimateInlineAudioContextTokensCapsUnreadableClipLikeRust(t *testing.T) {
	payload := strings.Repeat("A", 100_000)
	audioURL := "data:audio/wav;base64," + payload
	if approx := (len(audioURL) + 3) / 4; approx <= MaxFileAudioTokens {
		t.Fatalf("fixture is too small: %d", approx)
	}
	if got := EstimateInlineAudioContextTokens(audioURL); got != MaxFileAudioTokens {
		t.Fatalf("estimate = %d, want the %d-token cap", got, MaxFileAudioTokens)
	}
	// Tool admission and replay keep the encoded-size fallback.
	if got := EstimateAudioTokenCountUncached(audioURL); got <= MaxFileAudioTokens {
		t.Fatalf("tool estimate = %d, want the encoded-size fallback above the cap", got)
	}
}

// A short recording is charged by duration even when its RIFF size is four bytes
// short, because the data chunk is complete.
func TestEstimateInlineAudioContextTokensUsesRecoveredDurationLikeRust(t *testing.T) {
	// wavBytes writes an 8000 Hz mono 16-bit header, so a consistent byte
	// rate is 16000; four seconds is four byte-rate payloads.
	const byteRate = 8_000 * 2
	data := wavBytes(byteRate, 4*byteRate)
	if len(data) < 12 {
		t.Fatalf("fixture = %d bytes", len(data))
	}
	shortSize := uint32(len(data) - 12)
	data[4] = byte(shortSize)
	data[5] = byte(shortSize >> 8)
	data[6] = byte(shortSize >> 16)
	data[7] = byte(shortSize >> 24)
	audioURL := "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(data)
	// Four seconds at ten tokens per second.
	if got := EstimateInlineAudioContextTokens(audioURL); got != 40 {
		t.Fatalf("estimate = %d, want 40 tokens for a four second clip", got)
	}
	if got := EstimateAudioTokenCountUncached(audioURL); got != 40 {
		t.Fatalf("tool estimate = %d, want the same duration charge", got)
	}
}

// An unreadable clip that is smaller than the cap keeps its encoded-size cost.
func TestEstimateInlineAudioContextTokensKeepsSmallUnreadableCostLikeRust(t *testing.T) {
	audioURL := "data:audio/wav;base64," + strings.Repeat("A", 400)
	if got, want := EstimateInlineAudioContextTokens(audioURL), (len(audioURL)+3)/4; got != want {
		t.Fatalf("estimate = %d, want the encoded-size cost %d", got, want)
	}
}
