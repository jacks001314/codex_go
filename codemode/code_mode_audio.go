package codemode

import (
	"encoding/base64"
	"strings"

	"codex_go/audioutil"

	"github.com/grafana/sobek"
)

const (
	audioHelperExpectsMessage = "audio expects a non-empty audio URL string, an object with audio_url, or a raw MCP audio block"
	invalidAudioURLMessage    = "Tool call failed: invalid audio output. Pass a base64 data URI instead"
	shortAudioOmissionText    = "Audio output omitted because the clip is shorter than 25 ms; use a longer clip."
)

// normalizeSobekAudio mirrors Rust's normalize_output_audio: non-data URLs are
// rejected, and WAV clips shorter than 25 ms become text instead of audio.
// Unknown or malformed audio formats retain the existing passthrough behavior.
func normalizeSobekAudio(value sobek.Value) (ContentItem, string) {
	audioURL := ""
	if _, ok := value.Export().(string); ok {
		audioURL = value.String()
	} else {
		object, ok := value.Export().(map[string]any)
		if !ok {
			return ContentItem{}, audioHelperExpectsMessage
		}
		if raw, exists := object["audio_url"]; exists {
			var valid bool
			audioURL, valid = raw.(string)
			if !valid {
				return ContentItem{}, audioHelperExpectsMessage
			}
		} else {
			itemType, ok := object["type"].(string)
			if !ok {
				return ContentItem{}, audioHelperExpectsMessage
			}
			if itemType != "audio" {
				return ContentItem{}, `audio only accepts MCP audio blocks, got "` + itemType + `"`
			}
			data, ok := object["data"].(string)
			if !ok || data == "" {
				return ContentItem{}, "audio expected MCP audio data"
			}
			if strings.HasPrefix(strings.ToLower(data), "data:") {
				audioURL = data
			} else {
				mimeType, _ := object["mimeType"].(string)
				if mimeType == "" {
					mimeType, _ = object["mime_type"].(string)
				}
				if mimeType == "" {
					mimeType = "application/octet-stream"
				}
				audioURL = "data:" + mimeType + ";base64," + data
			}
		}
	}
	if audioURL == "" {
		return ContentItem{}, audioHelperExpectsMessage
	}
	if !audioutil.IsDataURL(audioURL) {
		return ContentItem{}, invalidAudioURLMessage
	}
	return audioOutputItem(audioURL), ""
}

// wavDurationSeconds measures the audio bytes actually present, using the WAV
// sample rate and block alignment. Unknown WAV encodings and malformed or
// oversized payloads return false so callers preserve the original audio. The
// parser is shared with the inline audio token estimate (Rust #67275).
func wavDurationSeconds(audioURL string) (float64, bool) {
	metadata, payload, ok := strings.Cut(audioURL, ",")
	if !ok {
		return 0, false
	}
	base64Encoded := false
	for _, part := range strings.Split(metadata, ";")[1:] {
		if strings.EqualFold(part, "base64") {
			base64Encoded = true
			break
		}
	}
	maxPayloadBytes := (audioutil.MaxPromptAudioInputBytes + 2) / 3 * 4
	if !base64Encoded || len(payload) > maxPayloadBytes {
		return 0, false
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return 0, false
	}
	return audioutil.WAVDurationSeconds(data)
}

// audioOutputItem applies the short-clip omission used by audio() and by
// content() when an MCP audio block is forwarded (Rust #60665).
func audioOutputItem(audioURL string) ContentItem {
	if duration, ok := wavDurationSeconds(audioURL); ok && duration < 0.025 {
		return InputText(shortAudioOmissionText)
	}
	return InputAudio(audioURL)
}
