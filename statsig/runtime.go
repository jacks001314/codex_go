// Package statsig fetches and stores server-evaluated feature gates.
package statsig

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	goruntime "runtime"
	"strings"
	"sync"
	"time"

	"codex_go/auth"
	"codex_go/config"
	"codex_go/install"
	"codex_go/runtimeauth"
	"github.com/google/uuid"
)

const (
	targetApp         = "PUBLIC-EVERYTHING-LEAKS-codex-cli"
	defaultBrandName  = "codex"
	defaultInitURL    = "https://ab.chatgpt.com/v1/initialize"
	defaultLogURL     = "https://ab.chatgpt.com/v1/rgstr"
	statsigSDKType    = "rust-client"
	statsigSDKVersion = "0.1.1"
	requestTimeout    = 10 * time.Second
	shutdownTimeout   = 2 * time.Second
	maxBodyBytes      = 16 << 20
	maxPendingEvents  = 100 * 20
	// defaultEnvironmentTier mirrors Rust #69918: the Statsig SDK sends the
	// environment tier from its options on every direct request, and Codex
	// falls back to "production" when the bootstrap response names none.
	defaultEnvironmentTier = "production"
)

// BundledClientKey is set by release builds through -ldflags. Empty local
// builds keep Statsig evaluations inert even when the feature is configured.
var BundledClientKey string

// errStatsigWaitingForAuth defers setup while the current credential has a
// recorded refresh failure (Rust #67338 filters such credentials and reports
// WAITING_AUTH, so the next update retries instead of bootstrapping with a
// stale token).
var errStatsigWaitingForAuth = errors.New("Statsig setup is waiting for Codex credentials to refresh")

// errNoEvaluationUpdates reports that a Statsig response carried no gates.
var errNoEvaluationUpdates = errors.New("Statsig response has no evaluation updates")

// Surface identifies the Codex launch surface sent with Statsig targeting.
type Surface string

const (
	SurfaceCLI            Surface = "cli"
	SurfaceExec           Surface = "exec"
	SurfaceAppServer      Surface = "app-server"
	SurfaceTUI            Surface = "tui"
	SurfaceSandbox        Surface = "sandbox"
	SurfaceExecServer     Surface = "exec-server"
	SurfaceRemoteExecutor Surface = "remote-executor"
)

// IdentityKind selects whether evaluations use the current Codex account or
// the installation identity only.
type IdentityKind string

const (
	IdentityAccount      IdentityKind = "account"
	IdentityLocalAccount IdentityKind = "local-account"
	IdentityInstallation IdentityKind = "installation"
)

// AuthResolver returns the currently effective Codex authentication.
type AuthResolver func() (*auth.ResolvedAuth, error)

// RuntimeAuthProvider supplies a registered runtime credential for first-party
// ChatGPT bootstrap requests. Production passes *runtimeauth.Provider; the
// interface keeps the request path directly testable.
type RuntimeAuthProvider interface {
	HeadersForDestination(context.Context, string) (http.Header, error)
}

// StartOptions configures one process Statsig host.
type StartOptions struct {
	Config                 *config.Config
	CodexHome              string
	Surface                Surface
	Identity               IdentityKind
	ResolveAuth            AuthResolver
	RuntimeAuth            RuntimeAuthProvider
	HTTPClient             *http.Client
	ChatGPTBaseURL         string
	InitializeURL          string
	LogEventURL            string
	ExposureLoggingEnabled bool
	Version                string
	Locale                 string
	SystemName             string
	SystemVersion          string
	RetryInterval          time.Duration
	RefreshInterval        time.Duration
}

// Runtime retains the shared process worker until Finish releases the host.
type Runtime struct {
	state    *runtimeState
	released sync.Once
}

type runtimeState struct {
	ctx              context.Context
	cancel           context.CancelFunc
	done             chan struct{}
	opts             StartOptions
	installationID   string
	sessionID        string
	updateMu         sync.Mutex
	valuesMu         sync.RWMutex
	values           *evaluations
	ownerFingerprint string
	generation       uint64
	eventsMu         sync.Mutex
	events           []map[string]any
	eventKeys        map[string]struct{}
	// environmentTier is the Statsig environment tier taken from the ChatGPT
	// bootstrap response and applied to every later direct request and exposure
	// (Rust #69918). Empty means the "production" default.
	environmentTier string
}

type evaluations struct {
	gates                   map[string]gateEvaluation
	configs                 map[string]configEvaluation
	user                    map[string]any
	time                    uint64
	exposureLoggingEligible bool
	generation              uint64
}

type gateEvaluation struct {
	Value              bool
	RuleID             string
	SecondaryExposures []any
}

type configEvaluation struct {
	Value              map[string]any
	RuleID             string
	Passed             *bool
	SecondaryExposures []any
}

var (
	processMu    sync.Mutex
	processState *runtimeState
	processRefs  int
)

// StartProcess starts or retains the process-wide evaluation runtime. It
// returns nil unless both the feature and a bundled client key are enabled.
func StartProcess(ctx context.Context, opts StartOptions) *Runtime {
	if !statsigEnabled(opts.Config) || !validClientKey(BundledClientKey) {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	processMu.Lock()
	defer processMu.Unlock()
	if processState != nil {
		processRefs++
		return &Runtime{state: processState}
	}
	if opts.CodexHome == "" {
		opts.CodexHome = auth.DefaultCodexHome()
	}
	if opts.Surface == "" {
		opts.Surface = SurfaceCLI
	}
	if opts.Identity == "" {
		opts.Identity = IdentityAccount
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{}
	}
	// Rust constructs both the ChatGPT bootstrap client and the SDK route-aware
	// pool without redirects. Besides keeping status diagnostics deterministic,
	// this prevents x-openai-agent-assertion from crossing origins (Go only
	// strips a fixed set of sensitive headers automatically).
	opts.HTTPClient = statsigHTTPClientWithoutRedirects(opts.HTTPClient)
	if opts.ChatGPTBaseURL == "" {
		opts.ChatGPTBaseURL = opts.Config.ChatGPTBaseURL()
	}
	if opts.InitializeURL == "" {
		opts.InitializeURL = defaultInitURL
	}
	if opts.LogEventURL == "" {
		opts.LogEventURL = defaultLogURL
	}
	if opts.Locale == "" {
		opts.Locale = defaultLocale()
	}
	if opts.SystemName == "" {
		opts.SystemName = goruntime.GOOS
	}
	if opts.SystemVersion == "" {
		opts.SystemVersion = goruntime.GOARCH
	}
	if opts.RetryInterval <= 0 {
		opts.RetryInterval = time.Minute
	}
	if opts.RefreshInterval <= 0 {
		opts.RefreshInterval = 10 * time.Minute
	}
	installationID, err := install.ResolveInstallationID(opts.CodexHome)
	if err != nil {
		slog.Debug("Statsig installation identity is unavailable", "error", err)
		return nil
	}
	// The process worker is owned by retained Runtime handles, not by whichever
	// launch happened to create it first. Finish cancels it after the last host
	// releases its reference (matching Rust's Arc/watch-channel lifecycle).
	workerCtx, cancel := context.WithCancel(context.Background())
	state := &runtimeState{
		ctx:            workerCtx,
		cancel:         cancel,
		done:           make(chan struct{}),
		opts:           opts,
		installationID: installationID,
		sessionID:      uuid.NewString(),
		eventKeys:      make(map[string]struct{}),
	}
	processState = state
	processRefs = 1
	go state.run()
	return &Runtime{state: state}
}

func statsigHTTPClientWithoutRedirects(client *http.Client) *http.Client {
	if client == nil {
		client = &http.Client{}
	}
	cloned := *client
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &cloned
}

// Current reports whether a process runtime is retained by a launch host.
func Current() *Runtime {
	processMu.Lock()
	defer processMu.Unlock()
	if processState == nil {
		return nil
	}
	processRefs++
	return &Runtime{state: processState}
}

// Finish releases one host and stops the worker after the last release.
func Finish(ctx context.Context, runtime *Runtime) {
	if runtime == nil || runtime.state == nil {
		return
	}
	runtime.released.Do(func() {
		var done <-chan struct{}
		processMu.Lock()
		if runtime.state == processState && processRefs > 0 {
			processRefs--
			if processRefs == 0 {
				state := processState
				processState = nil
				state.cancel()
				done = state.done
			}
		}
		processMu.Unlock()
		if done == nil {
			return
		}
		if ctx == nil {
			ctx = context.Background()
		}
		waitCtx, cancel := context.WithTimeout(ctx, shutdownTimeout)
		defer cancel()
		select {
		case <-done:
		case <-waitCtx.Done():
		}
	})
}

// Refresh immediately refreshes the shared decisions. A failed refresh keeps
// the last successful values while their authentication owner is current.
func (r *Runtime) Refresh(ctx context.Context) error {
	if r == nil || r.state == nil {
		return errors.New("Statsig runtime is not started")
	}
	return r.state.update(ctx)
}

func (s *runtimeState) run() {
	defer close(s.done)
	interval := s.opts.RetryInterval
	for {
		if err := s.update(s.ctx); err != nil {
			slog.Debug("Statsig evaluations update failed", "error", err)
			interval = s.opts.RetryInterval
		} else {
			interval = s.opts.RefreshInterval
		}
		timer := time.NewTimer(interval)
		select {
		case <-s.ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			flushCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
			if err := s.flushEvents(flushCtx); err != nil {
				slog.Debug("Statsig exposure flush failed", "error", err)
			}
			cancel()
			s.clear()
			return
		case <-timer.C:
		}
	}
}

func (s *runtimeState) update(ctx context.Context) (resultErr error) {
	s.updateMu.Lock()
	defer s.updateMu.Unlock()
	started := time.Now()
	operation := "bootstrap"
	defer func() {
		if errors.Is(resultErr, errStatsigWaitingForAuth) {
			// Rust #67338 filters the credential before setup and skips the
			// update telemetry entirely, so waiting on a refresh never reads as
			// a bootstrap failure.
			return
		}
		recordStatsigUpdate(operation, time.Since(started), resultErr)
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	requestCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	s.valuesMu.RLock()
	current := s.values
	owner := s.ownerFingerprint
	s.valuesMu.RUnlock()
	if current != nil && s.ownerIsCurrent(owner) {
		operation = "refresh"
		values, err := s.initialize(requestCtx, current.user)
		if errors.Is(err, errNoEvaluationUpdates) {
			return nil
		}
		if err != nil {
			return err
		}
		s.publish(values, owner)
		return nil
	}
	values, owner, err := s.bootstrap(requestCtx)
	if err != nil {
		return err
	}
	if !s.ownerIsCurrent(owner) {
		return errors.New("Codex authentication changed during Statsig setup")
	}
	s.publish(values, owner)
	return nil
}

func (s *runtimeState) bootstrap(ctx context.Context) (*evaluations, string, error) {
	// Rust #69918: the tier comes from the bootstrap response user's
	// statsigEnvironment. Non-bootstrap identities (installation, signed-out
	// local, API key) keep the production default.
	s.environmentTier = ""
	contextBody := s.bootstrapContext()
	if s.opts.Identity == IdentityInstallation {
		user := anonymousUser(contextBody, "anonymous")
		values, err := s.initialize(ctx, user)
		return values, "", err
	}
	resolved, err := s.resolveAuth()
	if err != nil {
		return nil, "", err
	}
	if resolved != nil && auth.RefreshFailureForAuth(s.opts.CodexHome, &resolved.Auth) != nil {
		// Rust #67338: leave the account identity unset so the next update
		// bootstraps once the credential refresh succeeds.
		return nil, "", errStatsigWaitingForAuth
	}
	if resolved == nil && s.opts.Identity == IdentityLocalAccount {
		user := anonymousUser(contextBody, "anonymous")
		values, err := s.initialize(ctx, user)
		if values != nil {
			// Rust resolves a signed-out local launch to Installation identity,
			// which never has analytics consent for exposure logging.
			values.exposureLoggingEligible = false
		}
		return values, "", err
	}
	if resolved == nil {
		return nil, "", errors.New("Statsig account identity is signed out")
	}
	owner := authFingerprint(&resolved.Auth)
	switch resolved.Auth.BackendMode() {
	case "chatgpt":
		values, err := s.accountBootstrap(ctx, &resolved.Auth, contextBody)
		if err == nil && values != nil {
			s.environmentTier = environmentTierFromUser(values.user)
		}
		return values, owner, err
	case "api-key":
		user := anonymousUser(contextBody, "apikey")
		values, err := s.initialize(ctx, user)
		return values, owner, err
	default:
		return nil, "", fmt.Errorf("Statsig does not support auth mode %q", resolved.Auth.BackendMode())
	}
}

func (s *runtimeState) accountBootstrap(ctx context.Context, account *auth.AuthDotJSON, body map[string]any) (*evaluations, error) {
	endpoint, err := appendURLPath(s.opts.ChatGPTBaseURL, "wham/statsig/bootstrap")
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	if token := tokenValue(account.Tokens, "access_token"); token != "" {
		headers.Set("Authorization", "Bearer "+token)
	}
	if accountID := accountID(account); accountID != "" {
		headers.Set("ChatGPT-Account-ID", accountID)
	}
	if s.opts.RuntimeAuth != nil {
		runtimeHeaders, err := s.opts.RuntimeAuth.HeadersForDestination(ctx, endpoint)
		if err != nil {
			return nil, fmt.Errorf("resolve Statsig runtime auth: %w", err)
		}
		if len(runtimeHeaders) > 0 {
			runtimeauth.ReplaceAuthHeaders(headers, runtimeHeaders)
		}
	}
	var response struct {
		StatsigPayload string `json:"statsigPayload"`
	}
	if err := s.postJSON(ctx, endpoint, headers, body, &response); err != nil {
		return nil, err
	}
	if strings.TrimSpace(response.StatsigPayload) == "" {
		return nil, &statsigInvalidResponseError{message: "Statsig bootstrap response has no payload"}
	}
	return parseEvaluations([]byte(response.StatsigPayload))
}

func (s *runtimeState) initialize(ctx context.Context, user map[string]any) (*evaluations, error) {
	endpoint, err := s.sdkURL(s.opts.InitializeURL, nil)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"user":          s.userWithEnvironmentTier(user),
		"hash":          "none",
		"full_checksum": nil,
		"statsigMetadata": map[string]any{
			"sdkType":    statsigSDKType,
			"sdkVersion": statsigSDKVersion,
			"sessionID":  s.sessionID,
			"stableID":   s.installationID,
		},
	}
	var response json.RawMessage
	if err := s.postJSON(ctx, endpoint, nil, body, &response); err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(response)) == 0 {
		return nil, errNoEvaluationUpdates
	}
	return parseEvaluations(response)
}

func (s *runtimeState) postJSON(ctx context.Context, endpoint string, headers http.Header, body any, output any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encode Statsig request: %w", err)
	}
	if len(encoded) > maxBodyBytes {
		return fmt.Errorf("Statsig request exceeds %d byte limit", maxBodyBytes)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("build Statsig request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept-Encoding", "identity")
	for key, values := range headers {
		for _, value := range values {
			request.Header.Add(key, value)
		}
	}
	response, err := s.opts.HTTPClient.Do(request)
	if err != nil {
		return &statsigTransportError{err: networkErrorWithoutURL(err)}
	}
	defer response.Body.Close()
	for _, encoding := range response.Header.Values("Content-Encoding") {
		if !strings.EqualFold(strings.TrimSpace(encoding), "identity") {
			return errors.New("unexpected Statsig response encoding")
		}
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
		return &statsigHTTPError{status: response.StatusCode, statusText: response.Status}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxBodyBytes+1))
	if err != nil {
		return fmt.Errorf("read Statsig response: %w", err)
	}
	if len(data) > maxBodyBytes {
		return fmt.Errorf("Statsig response exceeds %d byte limit", maxBodyBytes)
	}
	if output == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, output); err != nil {
		return fmt.Errorf("decode Statsig response: %w", err)
	}
	return nil
}

func networkErrorWithoutURL(err error) error {
	for {
		urlError, ok := err.(*url.Error)
		if !ok || urlError.Err == nil {
			return err
		}
		err = urlError.Err
	}
}

func parseEvaluations(data []byte) (*evaluations, error) {
	var envelope struct {
		HasUpdates *bool `json:"has_updates"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, fmt.Errorf("decode Statsig evaluations: %w", err)
	}
	if envelope.HasUpdates != nil && !*envelope.HasUpdates {
		return nil, errNoEvaluationUpdates
	}
	var payload struct {
		Time         uint64         `json:"time"`
		User         map[string]any `json:"user"`
		FeatureGates map[string]struct {
			Value              bool   `json:"value"`
			RuleID             string `json:"rule_id"`
			SecondaryExposures []any  `json:"secondary_exposures"`
		} `json:"feature_gates"`
		DynamicConfigs map[string]struct {
			Value              map[string]any `json:"value"`
			RuleID             string         `json:"rule_id"`
			Passed             *bool          `json:"passed"`
			SecondaryExposures []any          `json:"secondary_exposures"`
		} `json:"dynamic_configs"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("decode Statsig evaluations: %w", err)
	}
	if payload.User == nil {
		return nil, &statsigInvalidResponseError{message: "Statsig evaluations have no user"}
	}
	values := &evaluations{
		gates:                   make(map[string]gateEvaluation, len(payload.FeatureGates)),
		configs:                 make(map[string]configEvaluation, len(payload.DynamicConfigs)),
		user:                    cloneObject(payload.User),
		time:                    payload.Time,
		exposureLoggingEligible: true,
	}
	for name, gate := range payload.FeatureGates {
		values.gates[name] = gateEvaluation{Value: gate.Value, RuleID: gate.RuleID, SecondaryExposures: cloneArray(gate.SecondaryExposures)}
	}
	for name, dynamic := range payload.DynamicConfigs {
		values.configs[name] = configEvaluation{Value: cloneObject(dynamic.Value), RuleID: dynamic.RuleID, Passed: dynamic.Passed, SecondaryExposures: cloneArray(dynamic.SecondaryExposures)}
	}
	return values, nil
}

func (s *runtimeState) publish(values *evaluations, owner string) {
	if values != nil {
		// Rust #69918: the SDK's options carry the environment tier on every
		// request and exposure, so the stored user reflects that tier.
		values.user = s.userWithEnvironmentTier(values.user)
	}
	if values != nil && s.opts.Identity == IdentityLocalAccount && owner == "" {
		values.exposureLoggingEligible = false
	}
	s.valuesMu.Lock()
	s.generation++
	values.generation = s.generation
	s.values = values
	s.ownerFingerprint = owner
	s.valuesMu.Unlock()
}

func (s *runtimeState) clear() {
	s.valuesMu.Lock()
	s.values = nil
	s.ownerFingerprint = ""
	s.valuesMu.Unlock()
}

func (s *runtimeState) sdkURL(endpoint string, extra url.Values) (string, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", errors.New("invalid Statsig endpoint")
	}
	query := parsed.Query()
	query.Set("k", BundledClientKey)
	query.Set("st", statsigSDKType)
	query.Set("sv", statsigSDKVersion)
	query.Set("t", fmt.Sprint(time.Now().UnixMilli()))
	query.Set("sid", s.sessionID)
	for key, values := range extra {
		for _, value := range values {
			query.Add(key, value)
		}
	}
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

func (s *runtimeState) queueEvent(key string, event map[string]any) {
	if !s.opts.ExposureLoggingEnabled {
		return
	}
	s.eventsMu.Lock()
	if _, duplicate := s.eventKeys[key]; !duplicate && len(s.events) < maxPendingEvents {
		s.events = append(s.events, event)
		s.eventKeys[key] = struct{}{}
	}
	s.eventsMu.Unlock()
}

func (s *runtimeState) flushEvents(ctx context.Context) error {
	if !s.opts.ExposureLoggingEnabled {
		return nil
	}
	s.eventsMu.Lock()
	events := append([]map[string]any(nil), s.events...)
	s.eventsMu.Unlock()
	if len(events) == 0 {
		return nil
	}
	endpoint, err := s.sdkURL(s.opts.LogEventURL, url.Values{"ec": {fmt.Sprint(len(events))}})
	if err != nil {
		return err
	}
	body := map[string]any{
		"events": events,
		"statsigMetadata": map[string]any{
			"sdkType":            statsigSDKType,
			"sdkVersion":         statsigSDKVersion,
			"sessionID":          s.sessionID,
			"stableID":           s.installationID,
			"flushType":          "shutdown",
			"flushingIntervalMs": 0,
			"batchSize":          100,
			"maxPendingBatches":  20,
		},
	}
	return s.postJSON(ctx, endpoint, nil, body, nil)
}

func (s *runtimeState) ownerIsCurrent(owner string) bool {
	if s.opts.Identity == IdentityInstallation {
		return true
	}
	resolved, err := s.resolveAuth()
	if err != nil {
		return false
	}
	if resolved == nil {
		return s.opts.Identity == IdentityLocalAccount && owner == ""
	}
	return authFingerprint(&resolved.Auth) == owner
}

func (s *runtimeState) resolveAuth() (*auth.ResolvedAuth, error) {
	if s.opts.ResolveAuth == nil {
		return nil, errors.New("Statsig account identity has no auth resolver")
	}
	resolved, err := s.opts.ResolveAuth()
	if err != nil {
		return nil, fmt.Errorf("resolve Statsig auth: %w", err)
	}
	return resolved, nil
}

func (s *runtimeState) bootstrapContext() map[string]any {
	context := map[string]any{
		"target_app":     targetApp,
		"stable_id":      s.installationID,
		"app_version":    s.opts.Version,
		"system_name":    s.opts.SystemName,
		"system_version": s.opts.SystemVersion,
		"window_type":    string(s.opts.Surface),
		"brand_name":     defaultBrandName,
	}
	if s.opts.Locale != "" {
		context["locale"] = s.opts.Locale
	}
	return context
}

func anonymousUser(context map[string]any, authMethod string) map[string]any {
	stableID, _ := context["stable_id"].(string)
	custom := map[string]any{
		"auth_method":              authMethod,
		"auth_status":              "logged_out",
		"brand_name":               context["brand_name"],
		"codex_window_type":        context["window_type"],
		"source_surface_stable_id": stableID,
		"systemName":               context["system_name"],
		"systemVersion":            context["system_version"],
	}
	user := map[string]any{
		"userID":     "ua-" + stableID,
		"customIDs":  map[string]any{"stableID": stableID, "source_surface_stable_id": stableID},
		"custom":     custom,
		"appVersion": context["app_version"],
	}
	if locale, ok := context["locale"]; ok {
		user["locale"] = locale
	}
	return user
}

// environmentTierFromUser reads the Statsig environment tier the bootstrap
// response assigned to the user (Rust #69918: `user.statsigEnvironment.tier`).
// It falls back to "production" when the tier or the bootstrap response is
// absent.
func environmentTierFromUser(user map[string]any) string {
	environment, ok := user["statsigEnvironment"].(map[string]any)
	if !ok {
		return defaultEnvironmentTier
	}
	tier, ok := environment["tier"].(string)
	if !ok {
		return defaultEnvironmentTier
	}
	return tier
}

// userWithEnvironmentTier returns a copy of the user carrying the Statsig
// environment the SDK sends from its options. The bootstrap response's own
// environment is replaced so refresh requests and exposures keep the tier that
// matched the bootstrap (Rust #69918).
func (s *runtimeState) userWithEnvironmentTier(user map[string]any) map[string]any {
	clone := cloneObject(user)
	tier := defaultEnvironmentTier
	if s != nil && strings.TrimSpace(s.environmentTier) != "" {
		tier = s.environmentTier
	}
	clone["statsigEnvironment"] = map[string]any{"tier": tier}
	return clone
}

func currentEvaluations() (*runtimeState, *evaluations) {
	processMu.Lock()
	state := processState
	processMu.Unlock()
	if state == nil {
		return nil, nil
	}
	state.valuesMu.RLock()
	values := state.values
	owner := state.ownerFingerprint
	state.valuesMu.RUnlock()
	if values == nil || !state.ownerIsCurrent(owner) {
		return nil, nil
	}
	return state, values
}

func statsigEnabled(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	return cfg.FeatureSettings()["statsig_gates"]
}

func validClientKey(key string) bool {
	key = strings.TrimSpace(key)
	return strings.HasPrefix(key, "client-") && len(key) > len("client-")
}

func authFingerprint(value *auth.AuthDotJSON) string {
	if value == nil {
		return ""
	}
	mode := value.BackendMode()
	identity := accountID(value)
	if identity == "" {
		switch mode {
		case "api-key":
			identity = strings.TrimSpace(value.OpenAIAPIKey)
		case "chatgpt":
			identity = tokenValue(value.Tokens, "access_token")
		}
	}
	sum := sha256.Sum256([]byte(mode + "\x00" + identity))
	return mode + ":" + hex.EncodeToString(sum[:])
}

func accountID(value *auth.AuthDotJSON) string {
	if value == nil {
		return ""
	}
	for _, key := range []string{"account_id", "chatgpt_account_id"} {
		if account := tokenValue(value.Tokens, key); account != "" {
			return account
		}
	}
	return ""
}

func tokenValue(values map[string]any, key string) string {
	value, _ := values[key].(string)
	return strings.TrimSpace(value)
}

func appendURLPath(baseURL, path string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("invalid Statsig backend URL %q", baseURL)
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/" + strings.TrimLeft(path, "/")
	return parsed.String(), nil
}

func defaultLocale() string {
	for _, key := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value
		}
	}
	return ""
}

func cloneObject(value map[string]any) map[string]any {
	if value == nil {
		return map[string]any{}
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return map[string]any{}
	}
	var clone map[string]any
	if json.Unmarshal(encoded, &clone) != nil || clone == nil {
		return map[string]any{}
	}
	return clone
}

func cloneArray(value []any) []any {
	if value == nil {
		return []any{}
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return []any{}
	}
	var clone []any
	if json.Unmarshal(encoded, &clone) != nil || clone == nil {
		return []any{}
	}
	return clone
}
