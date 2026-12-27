package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"codex_go/auth"
	"codex_go/codexapi"
	"codex_go/config"
	"codex_go/features"
	"codex_go/model"
	"codex_go/prompt"
	"codex_go/realtime"
	"codex_go/rollout"
	"codex_go/runtimeauth"
	"codex_go/session"
	"codex_go/state"
	"codex_go/turn"
)

func (r *RuntimeRouter) startRealtimeConversationAsync(params realtime.StartParams) {
	r.enqueueRealtimeOperation(params.ThreadID, func(ctx context.Context) {
		// Rust #62288 restores durable speech before the new transport can
		// stream, so frames captured right after a reconnect cannot be cleared
		// by the recovery itself.
		r.recoverRealtimeUnconsumedFrames(params.ThreadID, realtimeRequestedSessionID(params))
		options, err := r.realtimeStartOptions(&params)
		if err == nil {
			if options == nil {
				options = &realtime.StartOptions{}
			}
			options.Context = ctx
			_, notifications, startErr := r.requireRealtime().StartWithOptions(&params, options)
			err = startErr
			if err == nil {
				r.clearVoiceSessionFailure(params.ThreadID)
				// A new session starts with a fresh handoff gate even if the
				// previous one was retired by a misalignment violation.
				r.clearVoiceHandoffsRetired(params.ThreadID)
				r.recordVoiceMetric(voiceSessionStartMetric, 1)
				// Rust #62299: a reattached call restores speech that a previous
				// call saved at hangup, before any newly captured speech.
				r.restoreRealtimeSessionEndSpeech(params.ThreadID)
				r.notifyRealtime(notifications)
				return
			}
		}
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			return
		}
		r.recordVoiceSessionFailure(params.ThreadID, "backend", "starting")
		r.notifyRealtime([]realtime.Notification{{
			Method: realtime.NotificationError,
			Params: realtime.ErrorNotification{ThreadID: strings.TrimSpace(params.ThreadID), Message: err.Error()},
		}})
	})
}

const realtimeOperationQueueCapacity = 256

// Voice session lifecycle counters. The Go port reports product counters from
// the app-server, which owns the realtime session; the TUI layer has no metric
// sink. The Rust TUI names are reused so both implementations agree.
const (
	voiceSessionStartMetric    = "codex.voice.session.start"
	voiceSessionEndedMetric    = "codex.voice.session.ended"
	voiceSessionFailureMetric  = "codex.voice.session.failure"
	voiceSessionDurationMetric = "codex.voice.session.duration"
)

// recordVoiceMetric emits one voice lifecycle counter when a sink is wired.
func (r *RuntimeRouter) recordVoiceMetric(name string, inc int) {
	if r == nil || r.services.VoiceMetrics == nil {
		return
	}
	r.services.VoiceMetrics.Counter(name, inc, nil)
}

// voiceFailureCauses mirrors Rust's bounded RealtimeFailureCause wire values.
var voiceFailureCauses = map[string]struct{}{
	"app_server_disconnect": {}, "app_server_request": {}, "audio_controls": {},
	"audio_devices": {}, "audio_session": {}, "backend": {},
	"connection_unknown": {}, "helper_startup": {}, "negotiation_timed_out": {},
	"local_request": {}, "runtime_initialization": {}, "shutdown": {},
	"speech_delivery": {}, "transport": {}, "transport_closed": {}, "unknown_close": {},
}

// recordVoiceSessionFailure emits Rust #52756's failure counter with bounded
// cause and lifecycle phase values, at most once per session.
func (r *RuntimeRouter) recordVoiceSessionFailure(threadID, cause, phase string) {
	if r == nil || r.services.VoiceMetrics == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	cause = strings.TrimSpace(cause)
	if _, ok := voiceFailureCauses[cause]; !ok {
		cause = "connection_unknown"
	}
	switch strings.TrimSpace(phase) {
	case "starting", "active", "stopping":
	default:
		// Inactive sessions are not failures (Rust returns before recording).
		return
	}
	r.realtimeEventMu.Lock()
	if r.voiceFailureThreads == nil {
		r.voiceFailureThreads = map[string]bool{}
	}
	if r.voiceFailureThreads[threadID] {
		r.realtimeEventMu.Unlock()
		return
	}
	r.voiceFailureThreads[threadID] = true
	r.realtimeEventMu.Unlock()
	r.services.VoiceMetrics.Counter(voiceSessionFailureMetric, 1, map[string]string{
		"cause": cause,
		"phase": strings.TrimSpace(phase),
	})
}

func (r *RuntimeRouter) voiceSessionFailed(threadID string) bool {
	if r == nil {
		return false
	}
	r.realtimeEventMu.Lock()
	defer r.realtimeEventMu.Unlock()
	return r.voiceFailureThreads[strings.TrimSpace(threadID)]
}

func (r *RuntimeRouter) clearVoiceSessionFailure(threadID string) {
	if r == nil {
		return
	}
	r.realtimeEventMu.Lock()
	delete(r.voiceFailureThreads, strings.TrimSpace(threadID))
	r.realtimeEventMu.Unlock()
}

// retireVoiceHandoffsForMisalignment blocks handoffs still arriving from the
// voice session that produced a misalignment policy violation, so a queued
// handoff cannot start another turn (Rust #43581).
func (r *RuntimeRouter) retireVoiceHandoffsForMisalignment(threadID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	r.realtimeEventMu.Lock()
	if r.voiceRetiredHandoffs == nil {
		r.voiceRetiredHandoffs = map[string]bool{}
	}
	r.voiceRetiredHandoffs[threadID] = true
	r.realtimeEventMu.Unlock()
}

// voiceHandoffsRetired reports whether the thread's current voice session may
// no longer hand off into a turn.
func (r *RuntimeRouter) voiceHandoffsRetired(threadID string) bool {
	if r == nil {
		return false
	}
	r.realtimeEventMu.Lock()
	defer r.realtimeEventMu.Unlock()
	return r.voiceRetiredHandoffs[strings.TrimSpace(threadID)]
}

// clearVoiceHandoffsRetired lets a newly started session hand off again.
func (r *RuntimeRouter) clearVoiceHandoffsRetired(threadID string) {
	if r == nil {
		return
	}
	r.realtimeEventMu.Lock()
	delete(r.voiceRetiredHandoffs, strings.TrimSpace(threadID))
	r.realtimeEventMu.Unlock()
}

// recordVoiceSessionDuration reports how long a voice session lasted. The
// duration is available once the session is closed, so it is recorded when the
// closed notification is forwarded and only once per thread.
func (r *RuntimeRouter) recordVoiceSessionDuration(notification *realtime.Notification) {
	if r == nil || r.services.VoiceMetrics == nil || r.services.Realtime == nil || notification == nil {
		return
	}
	params, ok := notification.Params.(realtime.ClosedNotification)
	if !ok {
		if ptr, ok := notification.Params.(*realtime.ClosedNotification); ok && ptr != nil {
			params = *ptr
		} else {
			return
		}
	}
	threadID := strings.TrimSpace(params.ThreadID)
	if threadID == "" {
		return
	}
	state, ok := r.services.Realtime.State(threadID)
	if !ok || state == nil || state.ClosedAt == nil {
		return
	}
	duration := state.ClosedAt.Sub(state.StartedAt)
	if duration < 0 || !r.claimVoiceDuration(threadID, state.StartedAt) {
		return
	}
	r.services.VoiceMetrics.RecordDuration(voiceSessionDurationMetric, duration, r.voiceDurationTags(threadID))
	r.clearVoiceSessionFailure(threadID)
}

// voiceDurationTags reports the terminal outcome for the duration metric:
// failure when this session already recorded a bounded failure, success
// otherwise (Rust #52756).
func (r *RuntimeRouter) voiceDurationTags(threadID string) map[string]string {
	if r != nil && r.voiceSessionFailed(threadID) {
		return map[string]string{"outcome": "failure"}
	}
	return map[string]string{"outcome": "success"}
}

// claimVoiceDuration reports whether this thread's duration has still to be
// recorded.
func (r *RuntimeRouter) claimVoiceDuration(threadID string, startedAt time.Time) bool {
	r.realtimeEventMu.Lock()
	defer r.realtimeEventMu.Unlock()
	if r.voiceDurationRecorded == nil {
		r.voiceDurationRecorded = map[string]time.Time{}
	}
	if previous, ok := r.voiceDurationRecorded[threadID]; ok && previous.Equal(startedAt) {
		return false
	}
	r.voiceDurationRecorded[threadID] = startedAt
	return true
}

func (r *RuntimeRouter) enqueueRealtimeOperation(threadID string, operation func(context.Context)) bool {
	ctx, queue, ok := r.realtimeOperationQueue(threadID, operation)
	if !ok {
		return false
	}
	select {
	case queue <- operation:
		return true
	case <-ctx.Done():
		return false
	}
}

func (r *RuntimeRouter) tryEnqueueRealtimeOperation(threadID string, operation func(context.Context)) bool {
	ctx, queue, ok := r.realtimeOperationQueue(threadID, operation)
	if !ok {
		return false
	}
	select {
	case queue <- operation:
		return true
	case <-ctx.Done():
		return false
	default:
		return false
	}
}

func (r *RuntimeRouter) realtimeOperationQueue(threadID string, operation func(context.Context)) (context.Context, chan func(context.Context), bool) {
	if r == nil || operation == nil {
		return nil, nil, false
	}
	threadID = strings.TrimSpace(threadID)
	r.realtimeOpsMu.Lock()
	if r.realtimeOpsClosing {
		r.realtimeOpsMu.Unlock()
		return nil, nil, false
	}
	ctx := r.realtimeOpsCtx
	if ctx == nil {
		ctx = context.Background()
	}
	queue := r.realtimeOpsQueues[threadID]
	if queue == nil {
		queue = make(chan func(context.Context), realtimeOperationQueueCapacity)
		r.realtimeOpsQueues[threadID] = queue
		r.realtimeOpsWG.Add(1)
		go r.runRealtimeOperationQueue(ctx, queue)
	}
	r.realtimeOpsMu.Unlock()
	return ctx, queue, true
}

func (r *RuntimeRouter) runRealtimeOperationQueue(ctx context.Context, queue <-chan func(context.Context)) {
	defer r.realtimeOpsWG.Done()
	for {
		if ctx.Err() != nil {
			return
		}
		select {
		case operation := <-queue:
			if operation != nil {
				operation(ctx)
			}
		case <-ctx.Done():
			return
		}
	}
}

func (r *RuntimeRouter) appendRealtimeAudioAsync(params realtime.AppendAudioParams) {
	r.tryEnqueueRealtimeOperation(params.ThreadID, func(ctx context.Context) {
		if ctx.Err() != nil {
			return
		}
		_, err := r.requireRealtime().AppendAudio(&params)
		r.notifyRealtimeOperationError(params.ThreadID, err)
	})
}

func (r *RuntimeRouter) appendRealtimeTextAsync(params realtime.AppendTextParams) {
	r.enqueueRealtimeOperation(params.ThreadID, func(ctx context.Context) {
		if ctx.Err() != nil {
			return
		}
		_, err := r.requireRealtime().AppendText(&params)
		r.notifyRealtimeOperationError(params.ThreadID, err)
	})
}

func (r *RuntimeRouter) appendRealtimeSpeechAsync(params realtime.AppendSpeechParams) {
	r.enqueueRealtimeOperation(params.ThreadID, func(ctx context.Context) {
		if ctx.Err() != nil {
			return
		}
		_, err := r.requireRealtime().AppendSpeech(&params)
		r.notifyRealtimeOperationError(params.ThreadID, err)
	})
}

func (r *RuntimeRouter) stopRealtimeConversationAsync(params realtime.StopParams) {
	r.enqueueRealtimeOperation(params.ThreadID, func(ctx context.Context) {
		if ctx.Err() != nil {
			return
		}
		_, notification, err := r.requireRealtime().Stop(&params, "requested")
		switch {
		case errors.Is(err, realtime.ErrRealtimeSessionMismatch):
			// Rust #51539: a delayed detach issued for a replaced conversation
			// must leave the replacement connected and report nothing.
			return
		case errors.Is(err, realtime.ErrRealtimeNotRunning):
			// Rust #62299: a call that outlived its transport can be ended from
			// persisted history after a reload.
			r.endPersistedRealtimeSession(params.ThreadID)
			notification = []realtime.Notification{realtime.NewClosedNotification(params.ThreadID, "requested")}
			err = nil
		}
		if err != nil {
			r.recordVoiceSessionFailure(params.ThreadID, "app_server_request", "stopping")
			r.notifyRealtimeOperationError(params.ThreadID, err)
			return
		}
		r.recordVoiceMetric(voiceSessionEndedMetric, 1)
		r.notifyRealtime(notification)
	})
}

func (r *RuntimeRouter) notifyRealtimeOperationError(threadID string, err error) {
	if r == nil || err == nil {
		return
	}
	if errors.Is(err, realtime.ErrRealtimeNotRunning) {
		r.notify(NotificationError, &ErrorNotification{
			Error: TurnError{
				Message:        "conversation is not running",
				CodexErrorInfo: CodexErrorInfo("badRequest"),
			},
			ThreadID: strings.TrimSpace(threadID),
		})
		return
	}
	r.notifyRealtime([]realtime.Notification{{
		Method: realtime.NotificationError,
		Params: realtime.ErrorNotification{ThreadID: strings.TrimSpace(threadID), Message: err.Error()},
	}})
}

func (r *RuntimeRouter) realtimeStartOptions(params *realtime.StartParams) (*realtime.StartOptions, error) {
	if r == nil || params == nil || r.services.Config == nil {
		return nil, nil
	}
	cfg, record, err := r.effectiveRealtimeThreadConfig(params)
	if err != nil {
		return nil, err
	}

	turnParams := realtimeTurnStartParams(record)
	providerConfig, err := r.appTurnModelProviderConfig(cfg, turnParams)
	if err != nil {
		return nil, err
	}
	providerInfo, err := model.ProviderForConfigID(configValues(cfg), providerConfig.ProviderID, stringConfigValue(cfg, "openai_base_url"))
	if err != nil {
		return nil, err
	}
	snapshot, err := r.realtimeAuthSnapshot(providerInfo)
	if err != nil {
		return nil, err
	}

	websocketProvider, err := providerInfo.ToAPIProvider("api-key")
	if err != nil {
		return nil, err
	}
	websocketProvider.ApplyManagedResidency(managedResidencyForConfig(cfg))
	transportType := "websocket"
	if params.Transport != nil && strings.TrimSpace(params.Transport.Type) != "" {
		transportType = strings.TrimSpace(params.Transport.Type)
	}
	// Rust #57178: a FedRAMP API key selects the government WebSocket host
	// unless an explicit realtime endpoint overrides it. Routing and the
	// Authorization header must come from this same key.
	apiKey := ""
	if transportType == "websocket" {
		resolvedKey, keyErr := realtimeAPIKey(snapshot, providerInfo)
		if keyErr != nil {
			return nil, keyErr
		}
		apiKey = resolvedKey
		if baseURL := stringConfigValue(cfg, "experimental_realtime_ws_base_url"); baseURL != "" {
			websocketProvider.BaseURL = baseURL
		} else {
			realtimeAuth := auth.FromAPIKey(apiKey)
			resolved, resolveErr := model.ResolveAPIProvider(*providerInfo, &realtimeAuth)
			if resolveErr != nil {
				return nil, resolveErr
			}
			websocketProvider.BaseURL = resolved.BaseURL
		}
	}
	sidebandBaseURL := "https://api.openai.com/v1"
	if baseURL := stringConfigValue(cfg, "experimental_realtime_ws_base_url"); baseURL != "" {
		sidebandBaseURL = baseURL
	}

	runtimeProvider := model.CreateRuntimeProviderWithResidency(providerConfig.ProviderID, *providerInfo, snapshot, managedResidencyForConfig(cfg))
	callProvider, err := runtimeProvider.APIProvider()
	if err != nil {
		return nil, err
	}
	if baseURL := stringConfigValue(cfg, "experimental_realtime_webrtc_call_base_url"); baseURL != "" {
		callProvider, err = providerInfo.ToAPIProvider("api-key")
		if err != nil {
			return nil, err
		}
		callProvider.ApplyManagedResidency(managedResidencyForConfig(cfg))
		callProvider.BaseURL = baseURL
	}
	callAuth, err := runtimeProvider.APIAuth()
	if err != nil {
		return nil, err
	}

	headers := websocketProvider.Headers.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	commonHeaders := realtimeThreadHeaders(record, params.ThreadID)
	mergeHTTPHeaders(headers, commonHeaders)
	if transportType == "websocket" {
		headers.Set("Authorization", "Bearer "+apiKey)
		if auth.IsFedrampAPIKey(apiKey) {
			headers.Set("X-OpenAI-Fedramp", "true")
		}
	} else {
		headers.Del("Authorization")
	}
	callHeaders := callProvider.Headers.Clone()
	if callHeaders == nil {
		callHeaders = make(http.Header)
	}
	mergeHTTPHeaders(callHeaders, commonHeaders)
	mergeHTTPHeaders(callHeaders, callAuth.Headers)

	// The realtime transport dials WebSockets with the client itself, so the
	// application network policy is enforced by the client's transport (Rust
	// guards WebSocket setup with the same permit).
	client := r.policyHTTPClientForConfig(cfg)
	// Rust #60003: every handshake - including sideband retries and reconnects
	// - resolves the runtime credential for the destination it is dialing. The
	// hook stays nil when runtime auth is off or the provider supplies its own
	// credential, which keeps the static snapshot below unchanged.
	runtimeAuthHeaders := r.realtimeRuntimeAuthHeaders(cfg)
	backend := &realtime.TransportBackendConfig{
		WebsocketBaseURL:  websocketProvider.BaseURL,
		WebRTCCallBaseURL: callProvider.BaseURL,
		SidebandBaseURL:   sidebandBaseURL,
		HTTPClient:        client,
		Headers:           headers,
		CallHeaders:       callHeaders,
		QueryParams:       cloneRealtimeStringMap(websocketProvider.QueryParams),
		PrepareCall: func(ctx context.Context, request *http.Request, body []byte) error {
			return callAuth.Apply(ctx, request, body)
		},
		RuntimeAuthHeaders: runtimeAuthHeaders,
	}

	instructions := r.realtimeInstructions(cfg, record, params)
	// Rust #65370: only a host that attests the media connection makes its tool
	// calls attributable to a voice conversation.
	var attachment *realtime.AttachmentOptions
	if params.AttestRealtimeOrigin {
		attachment = &realtime.AttachmentOptions{AttestRealtimeOrigin: true}
	}
	return &realtime.StartOptions{
		Backend:        backend,
		DefaultModel:   stringConfigValue(cfg, "experimental_realtime_ws_model"),
		DefaultVersion: realtimeVersionFromConfig(cfg),
		DefaultVoice:   "",
		SessionMode:    realtimeSessionModeFromConfig(cfg),
		Instructions:   &instructions,
		Attachment:     attachment,
	}, nil
}

// realtimeRuntimeAuthHeaders returns the per-handshake runtime credential resolver
// for a realtime thread, or nil when the feature is off or the selected provider
// supplies an explicit credential (Rust #60003). The provider is built once per
// start; the credentials themselves are re-selected on every dial.
func (r *RuntimeRouter) realtimeRuntimeAuthHeaders(cfg *config.Config) func(ctx context.Context, endpoint string) (http.Header, error) {
	if r == nil || cfg == nil {
		return nil
	}
	provider := runtimeauth.ProviderForHarness(r.codexHomeForRollout(), cfg.Values, cfg.FeatureSettings(), cfg.ChatGPTBaseURL(), "codex-go")
	if provider == nil {
		return nil
	}
	return provider.HeadersForDestination
}

func (r *RuntimeRouter) effectiveRealtimeThreadConfig(start *realtime.StartParams) (*config.Config, *session.Record, error) {
	threadID := strings.TrimSpace(start.ThreadID)
	var record *session.Record
	var err error
	if r != nil && r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil && threadID != "" {
		record, err = r.threadRecord(session.ThreadID(threadID), false, true)
		if err != nil {
			return nil, nil, err
		}
	}
	params := realtimeTurnStartParams(record)
	if params == nil {
		params = &turn.TurnStartParams{ThreadID: threadID}
	}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil {
		return nil, nil, err
	}
	return cfg, record, nil
}

func realtimeTurnStartParams(record *session.Record) *turn.TurnStartParams {
	if record == nil {
		return nil
	}
	params := &turn.TurnStartParams{
		ThreadID:   string(record.ID),
		CWD:        strings.TrimSpace(record.Metadata.CWD),
		Model:      strings.TrimSpace(record.Metadata.Model),
		Originator: strings.TrimSpace(record.Metadata.Originator),
		// Rust #40665: turns started by a realtime handoff are classified with a
		// "realtime" turn trigger in the Responses request metadata.
		TurnTrigger: "realtime",
		Config:      threadRecordConfigOverrides(record),
	}
	if providerID := strings.TrimSpace(record.Metadata.ModelProvider); providerID != "" {
		if params.Config == nil {
			params.Config = map[string]any{}
		}
		params.Config["model_provider"] = providerID
	}
	return params
}

func (r *RuntimeRouter) realtimeAuthSnapshot(_ *model.ProviderInfo) (*auth.AuthDotJSON, error) {
	resolved, err := r.resolveAuthWithLoginRestrictions(r.codexHomeForRollout())
	if err != nil {
		return nil, err
	}
	if resolved == nil {
		return nil, nil
	}
	return &resolved.Auth, nil
}

func realtimeAPIKey(snapshot *auth.AuthDotJSON, provider *model.ProviderInfo) (string, error) {
	if provider == nil {
		return "", jsonRPCInvalidRequest("realtime conversation requires API key auth")
	}
	if key, err := provider.APIKey(); err != nil {
		return "", err
	} else if strings.TrimSpace(key) != "" {
		return strings.TrimSpace(key), nil
	}
	if token := strings.TrimSpace(provider.ExperimentalBearerToken); token != "" {
		return token, nil
	}
	if snapshot != nil && snapshot.Mode() == "api-key" && strings.TrimSpace(snapshot.OpenAIAPIKey) != "" {
		return strings.TrimSpace(snapshot.OpenAIAPIKey), nil
	}
	if provider.IsOpenAI() {
		if key := strings.TrimSpace(os.Getenv("OPENAI_API_KEY")); key != "" {
			return key, nil
		}
	}
	return "", jsonRPCInvalidRequest("realtime conversation requires API key auth")
}

func (r *RuntimeRouter) realtimeInstructions(cfg *config.Config, record *session.Record, params *realtime.StartParams) string {
	var requestPrompt *prompt.RealtimeRequestPrompt
	if params != nil && params.Prompt.Set {
		requestPrompt = &prompt.RealtimeRequestPrompt{Set: true, Value: params.Prompt.Value}
	}
	instructions := prompt.PrepareRealtime(requestPrompt, stringConfigValue(cfg, "experimental_realtime_ws_backend_prompt"))
	if params == nil || params.IncludeStartupContext == nil || *params.IncludeStartupContext {
		if startupContext, ok := configStringValue(cfg, "experimental_realtime_ws_startup_context"); ok {
			instructions = joinRealtimeInstructions(instructions, startupContext)
		} else {
			instructions = joinRealtimeInstructions(instructions, r.buildRealtimeStartupContext(record))
		}
	}
	return instructions
}

func joinRealtimeInstructions(promptText, startupContext string) string {
	switch {
	case promptText == "":
		return startupContext
	case startupContext == "":
		return promptText
	default:
		return promptText + "\n\n" + startupContext
	}
}

func realtimeVersionFromConfig(cfg *config.Config) realtime.Version {
	value := strings.TrimSpace(realtimeConfigString(cfg, "version"))
	switch realtime.Version(value) {
	case realtime.VersionV1, realtime.VersionV2, realtime.VersionV3:
		return realtime.Version(value)
	default:
		return realtime.VersionV2
	}
}

// realtimeVoiceFromConfig remains for compatibility with internal callers and
// tests; new app-server start requests do not use local realtime.voice.
func realtimeVoiceFromConfig(cfg *config.Config) realtime.Voice {
	return realtime.Voice(strings.TrimSpace(realtimeConfigString(cfg, "voice")))
}

func realtimeSessionModeFromConfig(cfg *config.Config) realtime.SessionMode {
	value := strings.TrimSpace(realtimeConfigString(cfg, "type"))
	if value == string(realtime.SessionModeTranscription) {
		return realtime.SessionModeTranscription
	}
	return realtime.SessionModeConversational
}

func realtimeConfigString(cfg *config.Config, key string) string {
	if cfg == nil || cfg.Values == nil {
		return ""
	}
	values, _ := cfg.Values["realtime"].(map[string]any)
	value, _ := values[key].(string)
	return value
}

func configStringValue(cfg *config.Config, key string) (string, bool) {
	if cfg == nil || cfg.Values == nil {
		return "", false
	}
	value, ok := cfg.Values[key]
	if !ok {
		return "", false
	}
	text, ok := value.(string)
	return text, ok
}

func realtimeThreadHeaders(record *session.Record, threadID string) http.Header {
	headers := make(http.Header)
	threadID = strings.TrimSpace(threadID)
	sessionID := threadID
	originator := defaultInitializeOriginator
	threadSource := ""
	if record != nil {
		sessionID = firstNonEmpty(strings.TrimSpace(record.SessionID), sessionID)
		originator = firstNonEmpty(strings.TrimSpace(record.Metadata.Originator), originator)
		threadSource = strings.TrimSpace(record.Metadata.ThreadSource)
	}
	if sessionID != "" {
		headers.Set("session-id", sessionID)
	}
	if threadID != "" {
		headers.Set("thread-id", threadID)
	}
	if originator != "" {
		headers.Set("originator", originator)
	}
	// Rust #41250: voice calls span zero or many backing turns, so include the
	// saved thread source (header-safe ASCII JSON) up to the byte limit.
	if threadSource != "" && len(threadSource) <= realtimeThreadSourceMaxBytes {
		if metadata, ok := asciiJSONHeaderString(map[string]string{turnMetadataThreadSourceKey: threadSource}); ok {
			headers.Set(codexapi.ClientCodexTurnMetadataHeader, metadata)
		}
	}
	return headers
}

const realtimeThreadSourceMaxBytes = 256
const turnMetadataThreadSourceKey = "thread_source"

// asciiJSONHeaderString encodes value as ASCII-only JSON so it can be used as an
// HTTP header value; non-ASCII runes are escaped to \uXXXX (Rust
// to_ascii_json_string, #41250).
func asciiJSONHeaderString(value any) (string, bool) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", false
	}
	var b strings.Builder
	for _, r := range string(data) {
		if r >= 0x20 && r < 0x7f {
			b.WriteRune(r)
		} else {
			fmt.Fprintf(&b, "\\u%04x", r)
		}
	}
	return b.String(), true
}

func mergeHTTPHeaders(destination http.Header, source http.Header) {
	for key, values := range source {
		destination.Del(key)
		for _, value := range values {
			destination.Add(key, value)
		}
	}
}

func cloneRealtimeStringMap(values map[string]string) map[string]string {
	if len(values) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(values))
	for key, value := range values {
		cloned[key] = value
	}
	return cloned
}

func (r *RuntimeRouter) handleRealtimeEvent(threadID string, event realtime.Event) {
	if r == nil {
		return
	}
	if len(event.CompletedTranscript) == 0 && event.Type != "handoff.requested" && event.Type != "transcript_tail.flush" {
		return
	}
	eventLock := r.realtimeEventLock(threadID)
	eventLock.Lock()
	defer eventLock.Unlock()
	// Rust #62288: a thread whose transcript write could not be confirmed must
	// reload before another input can advance its history.
	if r.realtimeHistoryRecoveryRequired(threadID) {
		if event.Type == "handoff.requested" {
			r.releaseRealtimeHandoff(threadID, strings.TrimSpace(firstNonEmpty(event.HandoffID, event.ItemID)))
		}
		return
	}
	// Rust #58221: a completed transcript travels with its event so it reaches
	// history before a later handoff can consume the same speech.
	if len(event.CompletedTranscript) > 0 {
		// Rust #62288: durable speech restored at reconnect renders ahead of the
		// newly captured rows so model input cannot be reordered.
		entries := r.prepareRealtimeRecordedEntries(threadID, event.CompletedTranscript)
		text, frames := realtimeDelegationAttribution("", entries)
		if text != "" {
			if err := r.sealRealtimeTranscriptChunk(threadID, text, "transcript_delta", event.RealtimeSessionID, realtimeAttributedSources(event, frames)); err != nil {
				return
			}
			r.consumeRealtimeRecoveredFrames(threadID)
		}
	}
	// Rust #50531: the terminal realtime transcript is written straight into
	// thread history. Saving it must never trigger another model request, so a
	// transcript tail never routes through a turn; only an explicit handoff
	// delegates into one.
	if event.Type == "transcript_tail.flush" {
		r.recordRealtimeTranscriptTail(threadID, event)
		return
	}
	if event.Type != "handoff.requested" {
		return
	}
	handoffID := strings.TrimSpace(firstNonEmpty(event.HandoffID, event.ItemID))
	// Rust #43581: a misalignment failure retires the session's queued
	// handoffs; one that was already parsed must not start a new turn.
	if r.voiceHandoffsRetired(threadID) {
		r.releaseRealtimeHandoff(threadID, handoffID)
		return
	}
	// Rust #58221 removed the active-transcript byte budget; V3 handoffs carry
	// every retained utterance in conversation order.
	delegation, frames := realtimeDelegationAttribution(event.InputTranscript, r.prepareRealtimeRecordedEntries(threadID, event.ActiveTranscript))
	if delegation == "" {
		// Rust #62288: a definite rejection releases the claim so the same
		// speech is still available for the next input.
		r.releaseRealtimeHandoff(threadID, handoffID)
		return
	}
	// Rust #62288: overlapping handoffs must not consume one transcript twice.
	// The receiving turn's session binding consumes the claim.
	if !r.reserveRealtimeHandoff(threadID, handoffID) {
		return
	}
	if err := r.routeRealtimeHandoffTurn(threadID, event, delegation, frames); err != nil {
		r.releaseRealtimeHandoff(threadID, handoffID)
		return
	}
	// The receiving turn now owns this speech, so restored frames are spent.
	r.consumeRealtimeRecoveredFrames(threadID)
}

// reserveRealtimeHandoff claims the live transcript for one handoff. Threads
// without a live realtime timeline keep the legacy routing without a claim.
func (r *RuntimeRouter) reserveRealtimeHandoff(threadID, handoffID string) bool {
	if r == nil || r.services.Realtime == nil || !r.realtimeTimelineActive(threadID) {
		return true
	}
	if strings.TrimSpace(handoffID) == "" {
		return true
	}
	return r.requireRealtime().ReserveRealtimeHandoff(threadID, handoffID)
}

// releaseRealtimeHandoff frees a claim after a definite rejection.
func (r *RuntimeRouter) releaseRealtimeHandoff(threadID, handoffID string) {
	if r == nil || r.services.Realtime == nil || strings.TrimSpace(handoffID) == "" {
		return
	}
	r.requireRealtime().ReleaseRealtimeHandoff(threadID, handoffID)
}

// routeRealtimeHandoffTurn starts or steers the turn that receives a handoff.
func (r *RuntimeRouter) routeRealtimeHandoffTurn(threadID string, event realtime.Event, delegation string, frames []string) error {
	if active := r.activeRuntimeTurnSnapshot(threadID); active != nil {
		_, err := r.handleTurnSteer(requestWithInternalParams(MethodTurnSteer, turn.TurnSteerParams{
			ThreadID:                  threadID,
			ExpectedTurnID:            active.ID,
			Prompt:                    delegation,
			RealtimeHandoffProvenance: r.realtimeHandoffProvenance(threadID, event, realtime.RealtimeHandoffModeSteer, frames),
		}))
		return err
	}
	_, err := r.handleTurnStart(requestWithInternalParams(MethodTurnStart, turn.TurnStartParams{
		ThreadID:                  threadID,
		Prompt:                    delegation,
		RealtimeHandoffProvenance: r.realtimeHandoffProvenance(threadID, event, realtime.RealtimeHandoffModeStart, frames),
	}))
	return err
}

// endPersistedRealtimeSession closes the newest persisted call when no live
// session can do it (Rust #62299). A call that already recorded its closing
// marker stays untouched.
func (r *RuntimeRouter) endPersistedRealtimeSession(threadID string) bool {
	if r == nil || r.services.StateRuntime == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	ctx := context.Background()
	sessionID, found, err := r.services.StateRuntime.LatestThreadRealtimeSession(ctx, threadID)
	if err != nil || !found {
		return false
	}
	session, err := r.services.StateRuntime.LoadThreadRealtimeSession(ctx, threadID, sessionID)
	if err != nil || session == nil {
		return false
	}
	for _, entry := range session.Items {
		var item struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(entry.ItemJSON, &item) == nil && item.Type == "realtime_session_closed" {
			return false
		}
	}
	// The rollout is authoritative and its projection can lag, so a retry must
	// consult the recorded lines too.
	if r.realtimeSessionClosedInRollout(threadID, sessionID) {
		return false
	}
	now := runtimeRouterNow(r).UTC()
	observedAt := now.UnixMilli()
	closed := realtime.RealtimeItem{
		ID:                "realtime-session-close:" + sessionID,
		RealtimeSessionID: sessionID,
		ObservedAtMS:      &observedAt,
		Content: realtime.RealtimeItemContent{
			Kind:    realtime.RealtimeItemKindSessionClosed,
			Outcome: realtime.RealtimeSessionOutcomeEnded,
		},
	}
	if err := r.persistRealtimeHistoryItems(threadID, []realtime.RealtimeItem{closed}, true); err != nil {
		return false
	}
	return true
}

// realtimeSessionClosedInRollout reports a recorded closing marker for one call.
func (r *RuntimeRouter) realtimeSessionClosedInRollout(threadID, sessionID string) bool {
	path, err := rollout.FindThreadPath(r.codexHomeForRollout(), threadID, false)
	if err != nil || strings.TrimSpace(path) == "" {
		return false
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		return false
	}
	for index := range lines {
		line := &lines[index]
		if line.Type != "realtime_item" {
			continue
		}
		payload := line.RealtimeItem
		if len(payload) == 0 {
			payload = line.Payload
		}
		var item struct {
			Type              string `json:"type"`
			RealtimeSessionID string `json:"realtime_session_id"`
		}
		if json.Unmarshal(payload, &item) == nil && item.Type == "realtime_session_closed" && item.RealtimeSessionID == sessionID {
			return true
		}
	}
	return false
}

// restoreRealtimeSessionEndSpeech seeds the open call with the pending speech
// its previous call saved at hangup (Rust #62299). Speech that a later turn
// already consumed has no session-end receipt, so only the newest call's
// receipt is considered.
func (r *RuntimeRouter) restoreRealtimeSessionEndSpeech(threadID string) {
	if r == nil || r.services.StateRuntime == nil || r.services.Realtime == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	ctx := context.Background()
	sessionID, found, err := r.services.StateRuntime.LatestThreadRealtimeSession(ctx, threadID)
	if err != nil || !found {
		return
	}
	session, err := r.services.StateRuntime.LoadThreadRealtimeSession(ctx, threadID, sessionID)
	if err != nil || session == nil {
		return
	}
	text, observedAt := realtimeSessionEndReceipt(session)
	if text == "" {
		return
	}
	r.requireRealtime().SeedRealtimeSessionEndSpeech(threadID, text, observedAt)
}

// realtimeRequestedSessionID is the call a start request reattaches to. A start
// without a client session id (or an existing-call transport id) begins a fresh
// call that has no persisted speech to replay.
func realtimeRequestedSessionID(params realtime.StartParams) string {
	if params.RealtimeSessionID != nil {
		if id := strings.TrimSpace(*params.RealtimeSessionID); id != "" {
			return id
		}
	}
	if params.Transport != nil && params.Transport.Type == "existingCall" {
		return strings.TrimSpace(params.Transport.CallID)
	}
	return ""
}

// recoverRealtimeUnconsumedFrames restores durable speech that a previous
// transport recorded and no input consumed (Rust #62288 V3 reconnect ordering).
// Only frame history replays; a V2 call keeps its own bounded transcript tail.
func (r *RuntimeRouter) recoverRealtimeUnconsumedFrames(threadID string, sessionID string) {
	if r == nil || r.services.StateRuntime == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	sessionID = strings.TrimSpace(sessionID)
	if threadID == "" || sessionID == "" {
		return
	}
	realtimeManager := r.requireRealtime()
	ctx := context.Background()
	persisted, err := r.services.StateRuntime.LoadThreadRealtimeSession(ctx, threadID, sessionID)
	if err != nil || persisted == nil || len(persisted.Items) == 0 {
		return
	}
	items := make([]realtime.RealtimeItem, 0, len(persisted.Items))
	hasFrames := false
	for _, entry := range persisted.Items {
		var item realtime.RealtimeItem
		if err := item.UnmarshalRolloutJSON(entry.ItemJSON); err != nil {
			continue
		}
		if item.Content.Kind == realtime.RealtimeItemKindFrame {
			hasFrames = true
		}
		items = append(items, item)
	}
	if !hasFrames {
		return
	}
	realtimeManager.RecoverRealtimeSession(threadID, sessionID, items)
}

// realtimeSessionEndReceipt finds the newest session-end speech in one
// persisted call. Newly captured speech and the closing marker can follow the
// receipt, so the scan walks backward to the newest receipt.
func realtimeSessionEndReceipt(session *state.ThreadRealtimeSession) (string, *int64) {
	if session == nil {
		return "", nil
	}
	for index := len(session.Items) - 1; index >= 0; index-- {
		var item struct {
			Type       string `json:"type"`
			Reason     string `json:"reason"`
			Input      string `json:"input"`
			ObservedAt *int64 `json:"observed_at_ms"`
		}
		if err := json.Unmarshal(session.Items[index].ItemJSON, &item); err != nil {
			continue
		}
		if item.Type != "session_input_saved" || item.Reason != "session_end" || strings.TrimSpace(item.Input) == "" {
			continue
		}
		return item.Input, item.ObservedAt
	}
	return "", nil
}

// realtimeTranscriptTailKind tags the history item recorded from a realtime
// transcript tail flush.
const realtimeTranscriptTailKind = "realtime_transcript_tail"

// realtimeTranscriptChunkKind tags a completed transcript chunk flushed while
// the realtime session is still running (Rust #58221).
const realtimeTranscriptChunkKind = "realtime_transcript_chunk"

// recordRealtimeTranscriptTail mirrors Rust #50531 \`transcript_tail::record\`:
// the terminal realtime speech is persisted into thread history without
// starting or steering a turn, so closing the session cannot trigger another
// model request.
func (r *RuntimeRouter) recordRealtimeTranscriptTail(threadID string, event realtime.Event) {
	if !r.hasRuntimeThreadStore() {
		return
	}
	text := realtimeTranscriptTailText(event.ActiveTranscript)
	if text == "" {
		return
	}
	if _, err := r.recordRealtimeTranscriptMessage(threadID, text, realtimeTranscriptTailKind, "transcript_tail_flush", event.RealtimeSessionID, nil); err == nil {
		r.recordRealtimeTranscriptOrigin(threadID, event.RealtimeSessionID, nil)
	}
}

// realtimeTranscriptRecord is one built, not yet appended transcript message.
// Building it once lets an uncertain write retry the same identity instead of
// saving the input twice (Rust #62288 retries with the same input).
type realtimeTranscriptRecord struct {
	item          session.Item
	turnID        string
	recordingTurn bool
	now           time.Time
}

// buildRealtimeTranscriptRecord prepares one transcript message and, when no
// model turn owns the thread, the fresh completed turn it is filed under.
func (r *RuntimeRouter) buildRealtimeTranscriptRecord(threadID string, text string, kind string, source string, sessionID string, sourceEventIDs []string) (realtimeTranscriptRecord, error) {
	now := runtimeRouterNow(r).UTC()
	turnID := ""
	if active := r.activeRuntimeTurnSnapshot(threadID); active != nil {
		turnID = strings.TrimSpace(active.ID)
	}
	recordingTurn := turnID == ""
	if recordingTurn {
		// Rust records the transcript under a fresh, already-completed turn
		// when no model turn owns the thread yet.
		turnID = "realtime-transcript-" + safeIdentifier(fmt.Sprintf("%d", now.UnixNano()))
		_ = r.appendRuntimeTurnStarted(threadID, turnID, turnID, now)
	}
	// Rust #70194: a saved transcript chunk is not admitted through the turn
	// input queue, so it gets independent UUIDv7 identities for the UI item,
	// unlike an admitted user message which uses the bare admission UUID. The
	// Responses identity lets a derived receipt name the saved input
	// (Rust #62251 input_item_id); the display id stays the thread item id.
	itemID := newTurnItemUUID()
	item := session.Item{
		ID:             itemID,
		ResponseItemID: unadmittedUserInputResponseItemID(),
		Type:           "message",
		Role:           "user",
		Text:           text,
		CreatedAt:      now,
		Metadata: appTurnMetadata(turnID, map[string]any{
			"kind":   kind,
			"source": source,
		}),
	}
	// Rust #62251 keeps the text on this model message and derives the
	// sessionInputSaved(chunk) receipt from its provenance; a tail flush has no
	// provenance because it closes the session instead of saving a chunk.
	if kind == realtimeTranscriptChunkKind {
		item.Data = attachRealtimeProvenanceMember(nil, "realtime_session_input", r.realtimeSessionInputProvenance(threadID, newTurnItemUUID(), sessionID, sourceEventIDs, now))
	}
	return realtimeTranscriptRecord{item: item, turnID: turnID, recordingTurn: recordingTurn, now: now}, nil
}

// appendRealtimeTranscriptRecord writes one prepared transcript message and
// publishes its item notifications.
func (r *RuntimeRouter) appendRealtimeTranscriptRecord(threadID string, record realtimeTranscriptRecord) (*session.Item, error) {
	item := record.item
	if hook := r.realtimeTranscriptAppendHook; hook != nil {
		if err := hook(threadID, item.ID); err != nil {
			if record.recordingTurn {
				_ = r.appendRuntimeTurnComplete(threadID, record.turnID, record.turnID, record.now, 0)
			}
			return nil, err
		}
	}
	if _, err := r.runtimeAppendItem(session.ThreadID(threadID), item); err != nil {
		if record.recordingTurn {
			_ = r.appendRuntimeTurnComplete(threadID, record.turnID, record.turnID, record.now, 0)
		}
		return nil, err
	}
	_ = r.appendRuntimeRollout(threadID, []session.Item{item}, record.now)
	threadItem := threadItemPayload(BuildThreadItem(item))
	r.notify(NotificationItemStarted, &ItemStartedNotification{
		Item:        threadItem,
		ThreadID:    threadID,
		TurnID:      record.turnID,
		StartedAtMS: record.now.UnixMilli(),
	})
	r.notify(NotificationItemCompleted, &ItemCompletedNotification{
		Item:          threadItem,
		ThreadID:      threadID,
		TurnID:        record.turnID,
		CompletedAtMS: record.now.UnixMilli(),
	})
	if record.recordingTurn {
		_ = r.appendRuntimeTurnComplete(threadID, record.turnID, record.turnID, record.now, 0)
	}
	return &item, nil
}

// recordRealtimeTranscriptMessage persists one realtime transcript message. A
// running turn absorbs the message; when the thread is idle the message is
// recorded under its own completed history turn, which keeps the transcript
// visible to the next text turn immediately.
func (r *RuntimeRouter) recordRealtimeTranscriptMessage(threadID string, text string, kind string, source string, sessionID string, sourceEventIDs []string) (*session.Item, error) {
	if !r.hasRuntimeThreadStore() || text == "" {
		return nil, nil
	}
	record, err := r.buildRealtimeTranscriptRecord(threadID, text, kind, source, sessionID, sourceEventIDs)
	if err != nil {
		return nil, err
	}
	return r.appendRealtimeTranscriptRecord(threadID, record)
}

// realtimeTranscriptRecordPersisted reports whether an uncertain append already
// landed, so a retry does not save the same input twice.
func (r *RuntimeRouter) realtimeTranscriptRecordPersisted(threadID string, itemID string) bool {
	if r == nil || !r.hasRuntimeThreadStore() {
		return false
	}
	record, err := r.threadRecord(session.ThreadID(threadID), false, false)
	if err != nil || record == nil {
		return false
	}
	for index := range record.Items {
		if record.Items[index].ID == itemID {
			return true
		}
	}
	return false
}

// sealRealtimeTranscriptChunk records one completed chunk before a handoff can
// expose the same speech to the model (Rust #62288 acceptance barrier). An
// uncertain write is retried with the same input; when it still cannot be
// confirmed the thread requires history recovery and later input is refused.
func (r *RuntimeRouter) sealRealtimeTranscriptChunk(threadID string, text string, source string, sessionID string, sourceEventIDs []string) error {
	if !r.hasRuntimeThreadStore() || text == "" {
		return nil
	}
	record, err := r.buildRealtimeTranscriptRecord(threadID, text, realtimeTranscriptChunkKind, source, sessionID, sourceEventIDs)
	if err != nil {
		r.reportRealtimeHistoryRecoveryRequired(threadID)
		return err
	}
	if err := r.appendSealedRealtimeTranscriptRecord(threadID, record); err != nil {
		r.reportRealtimeHistoryRecoveryRequired(threadID)
		return err
	}
	r.recordRealtimeTranscriptOrigin(threadID, sessionID, sourceEventIDs)
	return nil
}

// appendSealedRealtimeTranscriptRecord appends one sealed chunk, confirming an
// uncertain write and retrying the same identity once so the input is never
// saved twice (Rust #62288).
func (r *RuntimeRouter) appendSealedRealtimeTranscriptRecord(threadID string, record realtimeTranscriptRecord) error {
	_, firstErr := r.appendRealtimeTranscriptRecord(threadID, record)
	if firstErr == nil {
		return nil
	}
	// The append is uncertain: the store may have landed it before failing.
	// Confirm the exact identity, then retry that identity once.
	if r.realtimeTranscriptRecordPersisted(threadID, record.item.ID) {
		return nil
	}
	if _, retryErr := r.appendRealtimeTranscriptRecord(threadID, record); retryErr == nil {
		return nil
	}
	if r.realtimeTranscriptRecordPersisted(threadID, record.item.ID) {
		return nil
	}
	return firstErr
}

// recordRealtimeTranscriptOrigin attributes transcript input to the turn that
// owns the thread (Rust #65370). Transcript-only input never authorizes a tool,
// so without a matching host-attested media call the turn's attribution becomes
// ambiguous instead of inheriting an earlier origin.
func (r *RuntimeRouter) recordRealtimeTranscriptOrigin(threadID string, sessionID string, sourceEventIDs []string) {
	if r == nil || r.threads == nil {
		return
	}
	active := r.threads.ActiveTurn(threadID)
	if active == nil || active.Runtime == nil {
		return
	}
	mediaCallID := ""
	if r.services.Realtime != nil {
		mediaCallID = r.requireRealtime().AttestedTranscriptMediaCallID(strings.TrimSpace(threadID), sessionID, sourceEventIDs)
	}
	active.Runtime.RecordTranscriptInputOrigin(mediaCallID)
}

// prepareRealtimeRecordedEntries prefixes durable speech restored at reconnect
// so it precedes newly captured speech (Rust #62288 prepare_recorded_chunk).
func (r *RuntimeRouter) prepareRealtimeRecordedEntries(threadID string, entries []realtime.TranscriptEntry) []realtime.TranscriptEntry {
	if r == nil || r.services.Realtime == nil {
		return entries
	}
	return r.requireRealtime().PrepareRealtimeRecordedEntries(threadID, entries)
}

// consumeRealtimeRecoveredFrames drops restored speech once an input durably
// recorded it.
func (r *RuntimeRouter) consumeRealtimeRecoveredFrames(threadID string) {
	if r == nil || r.services.Realtime == nil {
		return
	}
	r.requireRealtime().ConsumeRealtimeRecoveredFrames(threadID)
}

// realtimeAttributedSources reports the frames a saved receipt actually carries.
// A handoff or transcript message attributes the transcript frames its rendered
// body contains, and only falls back to the event's own id when the transcript
// carried no frame identity (Rust #62288 RealtimeDelegation::from_events).
func realtimeAttributedSources(event realtime.Event, frames []string) []string {
	seen := make(map[string]struct{}, len(frames))
	sources := make([]string, 0, len(frames))
	for _, frame := range frames {
		frame = strings.TrimSpace(frame)
		if frame == "" {
			continue
		}
		if _, duplicate := seen[frame]; duplicate {
			continue
		}
		seen[frame] = struct{}{}
		sources = append(sources, frame)
	}
	if len(sources) > 0 {
		return sources
	}
	return realtimeEventSourceIDs(event)
}

// realtimeDelegationAttribution renders one handoff delegation and reports the
// transcript frames it carries. Rendering and attribution share a single pass,
// so a row that is dropped (empty speech) can never appear in the accepted
// source list (Rust #62288 RealtimeDelegation::from_events).
func realtimeDelegationAttribution(input string, entries []realtime.TranscriptEntry) (string, []string) {
	lines := make([]string, 0, len(entries))
	frames := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.Text) == "" {
			continue
		}
		lines = append(lines, entry.Role+": "+entry.Text)
		if id := strings.TrimSpace(entry.ID); id != "" {
			frames = append(frames, id)
		}
	}
	delegation := wrapRealtimeDelegation(input, strings.Join(lines, "\n"))
	if delegation == "" {
		return "", nil
	}
	return delegation, frames
}

// realtimeEventSourceIDs lists the realtime frames one event names, used as
// provenance for the receipt derived from the message it saves.
func realtimeEventSourceIDs(event realtime.Event) []string {
	id := strings.TrimSpace(event.ItemID)
	if id == "" {
		return nil
	}
	return []string{id}
}

// realtimeSessionInputProvenance describes the transcript chunk saved as an
// ordinary user message (Rust #62251 RealtimeSessionInputMetadata).
func (r *RuntimeRouter) realtimeSessionInputProvenance(threadID string, itemID string, sessionID string, sourceEventIDs []string, now time.Time) map[string]any {
	resolved := strings.TrimSpace(sessionID)
	if resolved == "" && r.services.Realtime != nil {
		resolved = r.requireRealtime().ActiveRealtimeSessionID(threadID)
	}
	sources := append([]string{}, sourceEventIDs...)
	if sources == nil {
		sources = []string{}
	}
	return map[string]any{
		"event_id":            itemID,
		"realtime_session_id": resolved,
		"observed_at_ms":      now.UTC().UnixMilli(),
		"source_event_ids":    sources,
	}
}

// realtimeHandoffProvenance describes the accepted handoff that enters a turn,
// so the turn's user message carries the receipt facts (Rust #62251
// RealtimeHandoffMetadata).
func (r *RuntimeRouter) realtimeHandoffProvenance(threadID string, event realtime.Event, mode realtime.RealtimeHandoffMode, frames []string) map[string]any {
	now := runtimeRouterNow(r).UTC()
	// Rust #70194: the accepted handoff reuses its advertised UUID as the
	// admitted user message id. The wire handoff_id stays correlation metadata
	// and the realtime reservation key remains that raw string.
	eventID := newTurnItemUUID()
	sessionID := strings.TrimSpace(event.RealtimeSessionID)
	if sessionID == "" && r.services.Realtime != nil {
		sessionID = r.requireRealtime().ActiveRealtimeSessionID(threadID)
	}
	sources := realtimeAttributedSources(event, frames)
	if sources == nil {
		sources = []string{}
	}
	provenance := map[string]any{
		"event_id":            eventID,
		"realtime_session_id": sessionID,
		"observed_at_ms":      now.UnixMilli(),
		"handoff_id":          strings.TrimSpace(event.HandoffID),
		"mode":                string(mode),
		"source_event_ids":    sources,
	}
	// Rust #65370: an attested handoff names its media connection so the receiving
	// turn can attribute the tool calls it issues.
	if mediaCallID := r.realtimeAttestedMediaCallID(threadID); mediaCallID != "" {
		provenance["media_call_id"] = mediaCallID
	}
	return provenance
}

// realtimeAttestedMediaCallID reports the media connection the host attested for
// the thread's live realtime conversation, or empty when it did not.
func (r *RuntimeRouter) realtimeAttestedMediaCallID(threadID string) string {
	if r == nil || r.services.Realtime == nil {
		return ""
	}
	return r.requireRealtime().AttestedMediaCall(strings.TrimSpace(threadID)).MediaCallID
}

// realtimeTranscriptTailText renders the tail entries as the plain transcript
// text Rust records, dropping empty entries and role prefixes.
func realtimeTranscriptTailText(entries []realtime.TranscriptEntry) string {
	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		if text := strings.TrimSpace(entry.Text); text != "" {
			lines = append(lines, text)
		}
	}
	return strings.Join(lines, "\n")
}

func (r *RuntimeRouter) realtimeEventLock(threadID string) *sync.Mutex {
	threadID = strings.TrimSpace(threadID)
	r.realtimeEventMu.Lock()
	defer r.realtimeEventMu.Unlock()
	lock := r.realtimeEventLocks[threadID]
	if lock == nil {
		lock = &sync.Mutex{}
		r.realtimeEventLocks[threadID] = lock
	}
	return lock
}

func formatRealtimeTranscript(entries []realtime.TranscriptEntry) string {
	if len(entries) == 0 {
		return ""
	}
	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		lines = append(lines, entry.Role+": "+entry.Text)
	}
	return strings.Join(lines, "\n")
}

func wrapRealtimeDelegation(input string, transcriptDelta string) string {
	if input == "" {
		input = transcriptDelta
	}
	if input == "" {
		return ""
	}
	var body strings.Builder
	body.WriteString("<realtime_delegation>\n")
	body.WriteString("  <input>")
	body.WriteString(escapeRealtimeXMLText(input))
	body.WriteString("</input>\n")
	if transcriptDelta != "" {
		body.WriteString("  <transcript_delta>")
		body.WriteString(escapeRealtimeXMLText(transcriptDelta))
		body.WriteString("</transcript_delta>\n")
	}
	body.WriteString("</realtime_delegation>")
	return body.String()
}

func escapeRealtimeXMLText(value string) string {
	value = strings.ReplaceAll(value, "&", "&amp;")
	value = strings.ReplaceAll(value, "<", "&lt;")
	return strings.ReplaceAll(value, ">", "&gt;")
}

// realtimeTimelineActive reports whether the thread has an open realtime
// session recorded in the canonical timeline. Every timeline observation is
// gated on it so ordinary turns pay nothing.
func (r *RuntimeRouter) realtimeTimelineActive(threadID string) bool {
	if r == nil || r.services.Realtime == nil {
		return false
	}
	return r.services.Realtime.ActiveRealtimeSessionID(threadID) != ""
}

// persistRealtimeHistoryItems appends the canonical realtime items to the
// thread rollout in event order (Rust RolloutItem::RealtimeItem, #41924).
// Ephemeral threads have no rollout, so the recorder path is a no-op for them.
// sealFrames flushes the recorder before the caller publishes lifecycle
// notifications, so a completion acknowledgement never outruns durable history
// (Rust #61473).
func (r *RuntimeRouter) persistRealtimeHistoryItems(threadID string, items []realtime.RealtimeItem, sealFrames bool) error {
	if r == nil || len(items) == 0 || !r.hasRuntimeThreadStore() {
		return nil
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil
	}
	if r.realtimeHistoryRecoveryRequired(threadID) {
		return errRealtimeHistoryRecoveryRequired
	}
	payloads := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		encoded, err := item.MarshalRolloutJSON()
		if err != nil {
			r.reportRealtimeHistoryRecoveryRequired(threadID)
			return err
		}
		payloads = append(payloads, encoded)
	}
	now := runtimeRouterNow(r).UTC()
	err := r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
		if err := rollout.AppendRealtimeItems(recorder, payloads, now); err != nil {
			return err
		}
		if sealFrames {
			return recorder.Flush()
		}
		return nil
	})
	if err != nil {
		// Rust #62299: an unconfirmed history write leaves the conversation in a
		// state that only recovery can repair, so later writes fail closed and
		// the host is told that recovery is required.
		r.reportRealtimeHistoryRecoveryRequired(threadID)
		return err
	}
	return nil
}

// realtimeHistoryRecoveryReason is the closed-notification reason Rust uses
// when the transport ended without a confirmed durable close marker.
const realtimeHistoryRecoveryReason = "history_recovery_required"

// errRealtimeHistoryRecoveryRequired reports that a previous realtime history
// write could not be confirmed for this thread (Rust HISTORY_RECOVERY_MESSAGE).
var errRealtimeHistoryRecoveryRequired = errors.New("realtime history recovery required; reload the thread before continuing")

// reportRealtimeHistoryRecoveryRequired marks the thread and tells the host
// that the thread must be reloaded, mirroring Rust
// report_history_recovery_required: an error event followed by a closed
// notification carrying the recovery reason.
func (r *RuntimeRouter) reportRealtimeHistoryRecoveryRequired(threadID string) {
	r.markRealtimeHistoryRecoveryRequired(threadID)
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	r.notifyRealtime([]realtime.Notification{
		{
			Method: realtime.NotificationError,
			Params: realtime.ErrorNotification{ThreadID: threadID, Message: errRealtimeHistoryRecoveryRequired.Error()},
		},
		realtime.NewClosedNotification(threadID, realtimeHistoryRecoveryReason),
	})
}

// markRealtimeHistoryRecoveryRequired records that a realtime history write for
// the thread could not be confirmed (Rust Conversation::mark_history_recovery_required).
func (r *RuntimeRouter) markRealtimeHistoryRecoveryRequired(threadID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.realtimeHistoryRecovery == nil {
		r.realtimeHistoryRecovery = map[string]bool{}
	}
	r.realtimeHistoryRecovery[threadID] = true
}

// realtimeHistoryRecoveryRequired reports whether the thread must recover its
// realtime history before new frames may be written.
func (r *RuntimeRouter) realtimeHistoryRecoveryRequired(threadID string) bool {
	if r == nil {
		return false
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.realtimeHistoryRecovery[threadID]
}

// RealtimeHistoryRecoveryRequired exposes the thread's realtime history
// recovery state to hosts (Rust CodexThread::realtime_history_recovery_required,
// #68030). A true result means the thread must be reloaded before new input is
// accepted; an already accepted turn may still be running.
func (r *RuntimeRouter) RealtimeHistoryRecoveryRequired(threadID string) bool {
	return r.realtimeHistoryRecoveryRequired(threadID)
}

// ClearRealtimeHistoryRecovery drops the recovery requirement after a reload
// verified the thread's history.
func (r *RuntimeRouter) ClearRealtimeHistoryRecovery(threadID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.realtimeHistoryRecovery, threadID)
}

// sealRealtimeInput commits an accepted model input to durable history after
// its realtime source frames, and tolerates a retry after an uncertain flush:
// the input is appended at most once even when the first attempt actually
// landed (Rust #62271 ThreadStore::seal_realtime_input).
func (r *RuntimeRouter) sealRealtimeInput(threadID string, item session.Item) error {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	return r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
		if recorder == nil {
			return nil
		}
		if realtimeInputAlreadyRecorded(recorder.Path(), item) {
			return recorder.Flush()
		}
		createdAt := item.CreatedAt
		if createdAt.IsZero() {
			createdAt = runtimeRouterNow(r).UTC()
		}
		if err := rollout.AppendSessionItems(recorder, []session.Item{item}, createdAt); err != nil {
			return err
		}
		return recorder.Flush()
	})
}

// realtimeInputAlreadyRecorded reports whether a previous seal attempt already
// wrote this input, identified by its thread item id or Responses item id.
func realtimeInputAlreadyRecorded(path string, item session.Item) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		return false
	}
	wantItemID := strings.TrimSpace(item.ID)
	wantResponseID := strings.TrimSpace(item.ResponseItemID)
	for index := range lines {
		line := &lines[index]
		if line.Type != "item" && line.Type != "response_item" {
			continue
		}
		if wantItemID != "" && strings.TrimSpace(line.ItemID) == wantItemID {
			return true
		}
		if wantResponseID == "" || len(line.Item) == 0 {
			continue
		}
		var payload struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(line.Item, &payload) == nil && strings.TrimSpace(payload.ID) == wantResponseID {
			return true
		}
	}
	return false
}

// realtimeFramesEnabled enrolls state-backed threads in canonical realtime
// frames (Rust #61473 LocalThreadStore::realtime_frames_enabled). Rust #62271
// restricts enrollment to paginated local threads while
// `features.realtime_frames_local` is enabled.
func (r *RuntimeRouter) realtimeFramesEnabled(threadID string) bool {
	threadID = strings.TrimSpace(threadID)
	if r == nil || !realtimeFramesBackingReady(r.services.StateRuntime, r.hasRuntimeThreadStore()) {
		return false
	}
	cfg := r.effectiveMCPConfigForThread(threadID)
	mode, defaultMode := "", ThreadHistoryLegacy
	if record, err := r.threadRecord(session.ThreadID(threadID), true, false); err == nil && record != nil {
		mode = record.Metadata.HistoryMode
	}
	if r.services.ThreadRouter != nil {
		defaultMode = r.services.ThreadRouter.defaultHistoryMode
	}
	if realtimeFramesEligible(cfg, mode, defaultMode) {
		return true
	}
	// Rust #62271 keeps a thread enrolled once it has a persisted canonical
	// realtime session start, so disabling the flag cannot cut off a call that
	// is still recording frames.
	if r.services.StateRuntime != nil {
		if enrolled, err := r.services.StateRuntime.ThreadRealtimeEnrolled(context.Background(), threadID); err == nil && enrolled {
			return true
		}
	}
	return false
}

// realtimeFramesBackingReady reports whether the runtime has the state database
// and thread store canonical realtime frames persist into (Rust #62271 keeps
// local frames on paginated storage backed by a state database).
func realtimeFramesBackingReady(stateRuntime *state.StateRuntime, threadStore bool) bool {
	return stateRuntime != nil && threadStore
}

// realtimeFramesEligible combines Rust #62271's two gates: the off-by-default
// `features.realtime_frames_local` flag and paginated durable history.
func realtimeFramesEligible(cfg *config.Config, mode string, defaultMode ThreadHistoryMode) bool {
	return realtimeFramesFlagEnabled(cfg) && paginatedHistoryMode(mode, defaultMode)
}

// realtimeFramesFlagEnabled reports `features.realtime_frames_local`, the
// off-by-default gate Rust #62271 adds for paginated local threads.
func realtimeFramesFlagEnabled(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	return features.Enabled(cfg.FeatureSettings(), "realtime_frames_local")
}

// paginatedHistoryMode reports whether a thread's durable history is paginated.
// An explicit paginated mode qualifies; a record without one follows the
// store's default mode, and a legacy record never enrolls (Rust #62271).
func paginatedHistoryMode(mode string, defaultMode ThreadHistoryMode) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case string(ThreadHistoryPaginated):
		return true
	case "", "default":
		return strings.EqualFold(string(defaultMode), string(ThreadHistoryPaginated))
	default:
		return false
	}
}

// realtimeObservationClockFloor restores the non-decreasing observation clock
// floor from the thread rollout or its newest compaction checkpoint.
func (r *RuntimeRouter) realtimeObservationClockFloor(threadID string) *int64 {
	if r == nil || strings.TrimSpace(threadID) == "" {
		return nil
	}
	path, err := rollout.FindThreadPath(r.codexHomeForRollout(), threadID, false)
	if err != nil || strings.TrimSpace(path) == "" {
		return nil
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		return nil
	}
	return rollout.ObservationClockFloor(lines)
}

// sealRealtimeUserInput seals live transcript segments before a typed user
// turn enters the canonical timeline. Realtime handoff delegations are
// excluded by the reducer.
func (r *RuntimeRouter) sealRealtimeUserInput(threadID, prompt string) {
	if r == nil || r.services.Realtime == nil || !r.realtimeTimelineActive(threadID) {
		return
	}
	r.notifyRealtime(r.requireRealtime().SealRealtimeUserInputForPrompt(threadID, prompt))
}

// bindRealtimeTurn records which realtime session produced a backing turn, so
// later item promotions can resolve their session.
func (r *RuntimeRouter) bindRealtimeTurn(threadID, turnID string) {
	if r == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return
	}
	if !r.realtimeTimelineActive(threadID) {
		return
	}
	r.requireRealtime().SetActiveTurn(threadID, turnID)
	r.requireRealtime().BindTurnSession(threadID, turnID)
}

// observeRealtimeAgentItem records a backing agent message in the canonical
// timeline.
func (r *RuntimeRouter) observeRealtimeAgentItem(threadID, turnID, itemID, text string, completed bool) {
	if r == nil || strings.TrimSpace(itemID) == "" || !r.realtimeTimelineActive(threadID) {
		return
	}
	r.notifyRealtime(r.requireRealtime().ObserveAgentItem(threadID, turnID, itemID, text, completed))
}

// streamRealtimeAgentDelta records streamed agent text in the canonical
// timeline.
func (r *RuntimeRouter) streamRealtimeAgentDelta(threadID, turnID, itemID, delta string) {
	if r == nil || delta == "" || strings.TrimSpace(itemID) == "" || !r.realtimeTimelineActive(threadID) {
		return
	}
	r.notifyRealtime(r.requireRealtime().StreamAgentMessageDelta(threadID, turnID, itemID, delta))
}

// promoteRealtimeAgentItem records a whole-item promotion for a backing agent
// item that completed as a self-contained visual result.
func (r *RuntimeRouter) promoteRealtimeAgentItem(threadID, turnID, itemID string) {
	if r == nil || strings.TrimSpace(itemID) == "" || !r.realtimeTimelineActive(threadID) {
		return
	}
	r.notifyRealtime(r.requireRealtime().PromoteAgentItem(threadID, turnID, itemID))
}
