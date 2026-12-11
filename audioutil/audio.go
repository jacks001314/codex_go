// Package audioutil prepares model-input audio: it canonicalizes data URLs,
// replaces unusable inputs with text placeholders, and estimates token counts
// from decoded duration. It mirrors the Rust codex-utils-audio crate.
package audioutil

import (
	"container/list"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
)

// MaxPromptAudioInputBytes bounds one decoded audio payload (50 MiB), matching
// Rust MAX_PROMPT_AUDIO_INPUT_BYTES.
const MaxPromptAudioInputBytes = 50 * 1024 * 1024

// maxPromptAudioBase64Bytes bounds the encoded payload so a data URL cannot
// exceed the decoded limit by more than base64 expansion.
const maxPromptAudioBase64Bytes = (MaxPromptAudioInputBytes + 2) / 3 * 4

// tokensPerSecond is the audio token estimate rate (Rust AUDIO_TOKENS_PER_SECOND).
const tokensPerSecond = 10.0

// tokensPerSecondInt is the integer rate Rust #59268 uses for uploaded file
// audio, where the estimate is duration_nanos * 10 rounded up.
const tokensPerSecondInt = 10

// MaxFileAudioDurationSeconds is the longest recording Responses accepts (20
// minutes). Longer or unmeasured uploads reserve this whole budget.
const MaxFileAudioDurationSeconds = 20 * 60

// MaxFileAudioTokens mirrors Rust FILE_AUDIO_TOKENS_ESTIMATE: the 20-minute
// maximum at 10 tokens per second.
const MaxFileAudioTokens = MaxFileAudioDurationSeconds * tokensPerSecondInt

// tokenEstimateCacheSize bounds the duration-estimate cache.
const tokenEstimateCacheSize = 32

// Placeholder texts substituted for audio that cannot be sent to the model.
const (
	PlaceholderProcessingError = "audio content omitted because it could not be processed"
	PlaceholderTooLarge        = "audio content omitted because it exceeded the supported size limit; use a smaller audio file"
	PlaceholderUnsupported     = "audio content omitted because its format is not supported; use wav, mp3, m4a, webm, or ogg"
)

// ErrInvalidDataURL reports an audio URL that is not a usable data URL.
var ErrInvalidDataURL = errors.New("invalid audio data URL")

// ErrUnsupportedFormat reports a media type outside the supported set.
var ErrUnsupportedFormat = errors.New("unsupported audio format")

// ErrAudioTooLarge reports a payload beyond the supported size.
var ErrAudioTooLarge = errors.New("audio input is too large")

// Placeholder returns the user-visible text for a preparation error.
func Placeholder(err error) string {
	switch {
	case errors.Is(err, ErrUnsupportedFormat):
		return PlaceholderUnsupported
	case errors.Is(err, ErrAudioTooLarge):
		return PlaceholderTooLarge
	default:
		return PlaceholderProcessingError
	}
}

// CanonicalAudioMIME maps a media type to the canonical form the model accepts.
func CanonicalAudioMIME(mime string) (string, bool) {
	switch {
	case equalFoldAny(mime, "audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wave"):
		return "audio/wav", true
	case equalFoldAny(mime, "audio/mpeg", "audio/mp3"):
		return "audio/mpeg", true
	case equalFoldAny(mime, "audio/mp4", "audio/m4a", "audio/x-m4a"):
		return "audio/mp4", true
	case strings.EqualFold(mime, "audio/webm"):
		return "audio/webm", true
	case strings.EqualFold(mime, "audio/ogg"):
		return "audio/ogg", true
	default:
		return "", false
	}
}

func equalFoldAny(value string, candidates ...string) bool {
	for _, candidate := range candidates {
		if strings.EqualFold(value, candidate) {
			return true
		}
	}
	return false
}

// IsDataURL reports whether the audio URL uses the data: scheme.
func IsDataURL(audioURL string) bool {
	if len(audioURL) < len("data:") {
		return false
	}
	return strings.EqualFold(audioURL[:len("data:")], "data:")
}

// PrepareAudioURL validates and canonicalizes one audio data URL. On success it
// returns the canonical `data:<mime>;base64,<payload>` form.
func PrepareAudioURL(audioURL string) (string, error) {
	mime, data, err := DecodeAudioURL(audioURL)
	if err != nil {
		return "", err
	}
	return AudioDataURL(mime, data), nil
}

// DecodeAudioURL validates one audio data URL and returns its canonical media
// type with the decoded payload bytes (Rust `decode_audio`).
func DecodeAudioURL(audioURL string) (string, []byte, error) {
	if !IsDataURL(audioURL) {
		return "", nil, fmt.Errorf("%w: audio input must be a data URL", ErrInvalidDataURL)
	}
	metadata, payload, ok := strings.Cut(audioURL, ",")
	if !ok {
		return "", nil, fmt.Errorf("%w: missing payload separator", ErrInvalidDataURL)
	}
	if len(metadata) < len("data:") {
		return "", nil, fmt.Errorf("%w: missing data URL prefix", ErrInvalidDataURL)
	}
	metadata = metadata[len("data:"):]
	parts := strings.Split(metadata, ";")
	mime := strings.TrimSpace(parts[0])
	if mime == "" {
		return "", nil, fmt.Errorf("%w: missing media type", ErrInvalidDataURL)
	}
	canonicalMIME, ok := CanonicalAudioMIME(mime)
	if !ok {
		return "", nil, ErrUnsupportedFormat
	}
	base64Encoded := false
	for _, part := range parts[1:] {
		if strings.EqualFold(strings.TrimSpace(part), "base64") {
			base64Encoded = true
		}
	}
	if !base64Encoded {
		return "", nil, fmt.Errorf("%w: audio payload is not base64 encoded", ErrInvalidDataURL)
	}
	if len(payload) > maxPromptAudioBase64Bytes {
		return "", nil, fmt.Errorf("%w (%d bytes; max %d bytes)", ErrAudioTooLarge, len(payload), MaxPromptAudioInputBytes)
	}
	decoded, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return "", nil, fmt.Errorf("%w: invalid base64 payload", ErrInvalidDataURL)
	}
	if len(decoded) == 0 {
		return "", nil, fmt.Errorf("%w: audio payload is empty", ErrInvalidDataURL)
	}
	if len(decoded) > MaxPromptAudioInputBytes {
		return "", nil, fmt.Errorf("%w (%d bytes; max %d bytes)", ErrAudioTooLarge, len(decoded), MaxPromptAudioInputBytes)
	}
	return canonicalMIME, decoded, nil
}

// PrepareAndMeasureInlineAudio validates the data URL and measures its decoded
// duration in one pass, returning the canonical URL and its token estimate
// (Rust `prepare_and_measure_inline_audio`).
func PrepareAndMeasureInlineAudio(audioURL string) (string, int, error) {
	prepared, err := PrepareInlineAudio(audioURL)
	if err != nil {
		return "", 0, err
	}
	return prepared.URL, prepared.TokenCount(), nil
}

// InlineAudio is one validated recording. The decoded bytes are kept so a
// measurement and a later transcription share one decode (Rust `PreparedAudio`).
type InlineAudio struct {
	MIME string
	Data []byte
	// URL is the canonical `data:<mime>;base64,<payload>` form of Data.
	URL string
}

// PrepareInlineAudio validates one inline recording and keeps its decoded
// bytes (Rust `prepare_inline_audio`).
func PrepareInlineAudio(audioURL string) (InlineAudio, error) {
	mime, data, err := DecodeAudioURL(audioURL)
	if err != nil {
		return InlineAudio{}, err
	}
	return InlineAudio{MIME: mime, Data: data, URL: AudioDataURL(mime, data)}, nil
}

// TokenCount returns the recording's token charge, reusing the validated bytes.
func (a InlineAudio) TokenCount() int {
	return DecodedAudioTokenCount(a.MIME, a.Data, a.URL)
}

// AudioDataURL builds the canonical inline representation of decoded audio.
func AudioDataURL(mime string, data []byte) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// DecodedAudioTokenCount charges decoded audio by container duration, falling
// back to the canonical URL's byte approximation when the duration is unknown.
func DecodedAudioTokenCount(mime string, data []byte, fallbackURL string) int {
	if seconds, ok := durationForMIME(mime, data); ok {
		tokens := seconds * tokensPerSecond
		if tokens >= float64(maxInt) {
			return maxInt
		}
		return int(ceil(tokens))
	}
	return approxTokenCount(fallbackURL)
}

// EstimateAudioTokenCount returns the model token estimate for an audio URL:
// duration-based when the container can be read, otherwise a byte-size
// approximation. Results are cached by URL.
func EstimateAudioTokenCount(audioURL string) int {
	if cached, ok := audioTokenCache.get(audioURL); ok {
		return cached
	}
	estimate := EstimateAudioTokenCountUncached(audioURL)
	audioTokenCache.put(audioURL, estimate)
	return estimate
}

// EstimateAudioTokenCountUncached applies the same duration-based estimate
// without touching the cache. Bounded Code Mode output renders on a current
// thread and must not share the client's cache (Rust
// `estimate_audio_token_count_without_cache`, #57870).
func EstimateAudioTokenCountUncached(audioURL string) int {
	estimate := approxTokenCount(audioURL)
	if seconds, ok := DurationSeconds(audioURL); ok {
		tokens := seconds * tokensPerSecond
		if tokens >= float64(maxInt) {
			estimate = maxInt
		} else {
			estimate = int(ceil(tokens))
		}
	}
	return estimate
}

// EstimateInlineAudioContextTokens mirrors Rust #66775's
// `estimate_inline_audio_context_tokens`: an inline clip already in history is
// charged by its decoded duration, and an unreadable clip is capped at one
// full-length recording instead of its base64 size. Tool admission and replay
// keep using EstimateAudioTokenCount's encoded-size fallback.
func EstimateInlineAudioContextTokens(audioURL string) int {
	if seconds, ok := DurationSeconds(audioURL); ok {
		return tokensForDurationSeconds(seconds)
	}
	if approx := approxTokenCount(audioURL); approx < MaxFileAudioTokens {
		return approx
	}
	return MaxFileAudioTokens
}

func tokensForDurationSeconds(seconds float64) int {
	tokens := seconds * tokensPerSecond
	if tokens >= float64(maxInt) {
		return maxInt
	}
	return int(ceil(tokens))
}

const maxInt = int(^uint(0) >> 1)

func ceil(value float64) float64 {
	truncated := float64(int64(value))
	if value > truncated {
		return truncated + 1
	}
	return truncated
}

// approxTokenCount mirrors Rust codex-utils-string: ceil(bytes / 4).
func approxTokenCount(text string) int {
	return (len(text) + 3) / 4
}

// audioTokenCache is a fixed-size LRU keyed by audio URL.
var audioTokenCache = newLRU(tokenEstimateCacheSize)

type lruCache struct {
	mu      sync.Mutex
	limit   int
	order   *list.List
	entries map[string]*list.Element
}

type lruEntry struct {
	key   string
	value int
}

func newLRU(limit int) *lruCache {
	if limit <= 0 {
		limit = 1
	}
	return &lruCache{limit: limit, order: list.New(), entries: map[string]*list.Element{}}
}

func (c *lruCache) get(key string) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	element, ok := c.entries[key]
	if !ok {
		return 0, false
	}
	c.order.MoveToFront(element)
	return element.Value.(*lruEntry).value, true
}

func (c *lruCache) put(key string, value int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if element, ok := c.entries[key]; ok {
		element.Value.(*lruEntry).value = value
		c.order.MoveToFront(element)
		return
	}
	element := c.order.PushFront(&lruEntry{key: key, value: value})
	c.entries[key] = element
	for c.order.Len() > c.limit {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		c.order.Remove(oldest)
		delete(c.entries, oldest.Value.(*lruEntry).key)
	}
}

// EstimateFileAudioTokens mirrors Rust estimate_file_audio_tokens (#59268):
// a measured uploaded-file duration rounds up at 10 tokens per second and is
// capped at the Responses maximum. A missing or zero measurement reserves the
// full 20-minute budget, because admission belongs to Responses.
func EstimateFileAudioTokens(durationSeconds *float64) int {
	seconds := float64(MaxFileAudioDurationSeconds)
	if durationSeconds != nil && *durationSeconds > 0 {
		seconds = math.Min(*durationSeconds, float64(MaxFileAudioDurationSeconds))
	}
	tokens := ceil(seconds * float64(tokensPerSecondInt))
	if tokens >= float64(maxInt) {
		return maxInt
	}
	return int(tokens)
}
