package appserver

// Fresh inline recordings are transcribed for Guardian review only on threads
// that enabled `guardian_audio_transcription` and reach the first-party backend
// with ChatGPT credentials (Rust #66512
// `app-server/src/extensions/audio_transcripts.rs`). The backend client and its
// credentials are scoped to one item batch and never retained for replay.

import (
	"context"
	"errors"
	"strings"
	"time"

	"codex_go/config"
	"codex_go/features"
	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

// inlineAudioTranscriptionTimeout bounds one authorisation plus every clip of
// the batch it was resolved for (Rust TRANSCRIPTION_TIMEOUT).
const inlineAudioTranscriptionTimeout = 30 * time.Second

// inlineAudioTranscriberFor resolves the transcriber one thread uses for fresh
// inline recordings. The bool reports whether the host is eligible at all: an
// eligible host that could not reach the backend still returns a transcriber
// which leaves every slot empty, so Guardian learns the speech is missing
// instead of the prompt being rejected as if the feature were off.
func (r *RuntimeRouter) inlineAudioTranscriberFor(threadID string, cfg *config.Config) (session.InlineAudioTranscriber, bool) {
	if r == nil {
		return nil, false
	}
	settings := map[string]bool(nil)
	if cfg != nil {
		settings = cfg.FeatureSettings()
	}
	// Per-app, link and tool overrides can still invoke Guardian on a manual
	// turn, so eligibility is decided per item rather than only at thread start.
	if !features.Enabled(settings, "guardian_approval") ||
		!features.Enabled(settings, "guardian_audio_transcription") {
		return nil, false
	}
	if !providerUsesFirstPartyAuthPath(providerInfoForConfig(cfg)) {
		return nil, false
	}
	// One deadline covers authorization and all clips. A timeout is a failure,
	// while a backend without ChatGPT credentials is ineligible for capture.
	deadline := time.Now().Add(inlineAudioTranscriptionTimeout)
	resolved, err := r.resolveAuthWithLoginRestrictions(r.codexHomeForRollout())
	if err != nil {
		return unavailableInlineAudioTranscriber(), true
	}
	if resolved == nil || (resolved.Auth.Mode() != "chatgpt" && resolved.Auth.Mode() != "chatgptAuthTokens") {
		return nil, false
	}
	if !time.Now().Before(deadline) {
		return unavailableInlineAudioTranscriber(), true
	}
	client, err := r.accountBackendClient(&resolved.Auth)
	if err != nil || client == nil {
		return unavailableInlineAudioTranscriber(), true
	}
	return func(ctx context.Context, clips []session.InlineAudioClip) []*string {
		slots := make([]*string, len(clips))
		for index, clip := range clips {
			if !time.Now().Before(deadline) {
				break
			}
			attempt, cancel := context.WithDeadline(ctx, deadline)
			// Backend errors can carry audio or speech, so they are never logged.
			text, err := client.TranscribeAudio(attempt, clip.MIME, clip.Data)
			timedOut := errors.Is(attempt.Err(), context.DeadlineExceeded)
			cancel()
			if err != nil {
				if timedOut {
					// A timeout ends the batch; later recordings stay
					// unavailable and earlier results are already filled in.
					break
				}
				continue
			}
			transcribed := text
			slots[index] = &transcribed
		}
		return slots
	}, true
}

// inlineAudioTranscriberForThread is inlineAudioTranscriberFor for a call site
// that only has the thread identity.
func (r *RuntimeRouter) inlineAudioTranscriberForThread(threadID string) (session.InlineAudioTranscriber, bool) {
	var cfg *config.Config
	if resolved, err := r.effectiveConfigForTurn(&turn.TurnStartParams{ThreadID: threadID}); err == nil && resolved != nil {
		cfg = resolved
	}
	return r.inlineAudioTranscriberFor(threadID, cfg)
}

// unavailableInlineAudioTranscriber reports every recording as untranscribed.
// Core keeps the accepted input and marks the evidence gap for Guardian.
func unavailableInlineAudioTranscriber() session.InlineAudioTranscriber {
	return func(context.Context, []session.InlineAudioClip) []*string {
		return nil
	}
}

// providerUsesFirstPartyAuthPath mirrors Rust
// `provider_uses_first_party_auth_path`: the provider authenticates solely
// through the first-party OpenAI login.
func providerUsesFirstPartyAuthPath(info *model.ProviderInfo) bool {
	if info == nil {
		return false
	}
	return info.RequiresOpenAIAuth &&
		strings.TrimSpace(info.EnvKey) == "" &&
		strings.TrimSpace(info.ExperimentalBearerToken) == "" &&
		info.Auth == nil && info.AWS == nil
}

// providerInfoForConfig resolves the effective provider selection for a turn
// without resolving credentials.
func providerInfoForConfig(cfg *config.Config) *model.ProviderInfo {
	if cfg == nil || cfg.Values == nil {
		return nil
	}
	providerID := strings.TrimSpace(stringFromMap(cfg.Values, "model_provider"))
	info, err := model.ProviderForConfigID(cfg.Values, providerID, strings.TrimSpace(stringFromMap(cfg.Values, "openai_base_url")))
	if err != nil {
		return nil
	}
	return info
}
