package audioutil

import (
	"encoding/base64"
	"encoding/binary"
	"testing"
)

// streamedWAVBytes builds the FFmpeg-on-a-pipe shape: the RIFF and data lengths
// stay unknown while the format and frame layout are internally consistent.
func streamedWAVBytes(sampleRate uint32, channels uint16, bits uint16, encoding uint16, blockAlign uint16, byteRate uint32, payload int) []byte {
	buffer := make([]byte, 0, 64+payload)
	buffer = append(buffer, "RIFF"...)
	buffer = appendUint32LE(buffer, ^uint32(0))
	buffer = append(buffer, "WAVE"...)
	// Odd-sized metadata chunk, padded to an even boundary.
	buffer = append(buffer, "LIST"...)
	buffer = appendUint32LE(buffer, 3)
	buffer = append(buffer, 'a', 'b', 'c', 0)
	buffer = append(buffer, "fmt "...)
	buffer = appendUint32LE(buffer, 16)
	buffer = appendUint16LE(buffer, encoding)
	buffer = appendUint16LE(buffer, channels)
	buffer = appendUint32LE(buffer, sampleRate)
	buffer = appendUint32LE(buffer, byteRate)
	buffer = appendUint16LE(buffer, blockAlign)
	buffer = appendUint16LE(buffer, bits)
	buffer = append(buffer, "data"...)
	buffer = appendUint32LE(buffer, ^uint32(0))
	buffer = append(buffer, make([]byte, payload)...)
	return buffer
}

// Rust #67275: a WAV written to a pipe declares no lengths, so the duration has
// to come from the complete frames that actually arrived.
func TestWAVDurationFromCompleteFramesLikeRust(t *testing.T) {
	data := streamedWAVBytes(8000, 1, 16, 1, 2, 16000, 4*16000)
	if got, ok := WAVDurationSeconds(data); !ok || got != 4 {
		t.Fatalf("WAVDurationSeconds() = %v, %v; want 4 seconds", got, ok)
	}
	audioURL := "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(data)
	seconds, ok := DurationSeconds(audioURL)
	if !ok || seconds != 4 {
		t.Fatalf("DurationSeconds() = %v, %v; want 4 seconds", seconds, ok)
	}
	// Four seconds at ten tokens per second.
	if got := EstimateInlineAudioContextTokens(audioURL); got != 40 {
		t.Fatalf("inline estimate = %d, want 40 tokens", got)
	}
}

// Rust #67275: the streamed inference only applies to a consistent frame
// layout, so an inconsistent header cannot invent a duration.
func TestWAVStreamedRejectsInconsistentFramesLikeRust(t *testing.T) {
	cases := map[string][]byte{
		"block align disagrees with channels and bits": streamedWAVBytes(8000, 1, 16, 1, 4, 32000, 4*16000),
		"byte rate disagrees with the sample rate":     streamedWAVBytes(8000, 1, 16, 1, 2, 32000, 4*16000),
		"iec float width is unsupported":               streamedWAVBytes(8000, 1, 16, 3, 2, 16000, 4*16000),
	}
	for name, data := range cases {
		if seconds, ok := DurationSeconds("data:audio/wav;base64," + base64.StdEncoding.EncodeToString(data)); ok {
			t.Fatalf("%s: DurationSeconds() = %v, want an unreadable clip", name, seconds)
		}
		// The available-frames measurement still reports what is present; only
		// the streamed inference enforces the frame-layout contract.
		if seconds, ok := WAVDurationSeconds(data); !ok || seconds <= 0 {
			t.Fatalf("%s: WAVDurationSeconds() = %v, %v; want the frames present", name, seconds, ok)
		}
	}
}

// Rust #67275: Code Mode's short-audio check shares the audio utility parser
// instead of keeping its own copy.
func TestWAVDurationMatchesSharedParserLikeRust(t *testing.T) {
	pcm := streamedWAVBytes(8000, 1, 16, 1, 2, 16000, 8)
	if got, ok := WAVDurationSeconds(pcm); !ok || got != 0.0005 {
		t.Fatalf("WAVDurationSeconds() = %v, %v; want 0.0005 seconds", got, ok)
	}
	// A declared-length payload keeps measuring the frames present even when a
	// writer understates the RIFF size by four bytes.
	declared := wavBytes(16000, 32000)
	shortSize := uint32(len(declared) - 12)
	binary.LittleEndian.PutUint32(declared[4:8], shortSize)
	if got, ok := WAVDurationSeconds(declared); !ok || got != 2 {
		t.Fatalf("short RIFF: WAVDurationSeconds() = %v, %v; want 2 seconds", got, ok)
	}
}
