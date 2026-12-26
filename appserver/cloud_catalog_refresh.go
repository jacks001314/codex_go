package appserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"codex_go/config"
	"codex_go/features"
	"codex_go/mcp"
	"codex_go/plugin"
	"codex_go/skillprovider"
	"codex_go/telemetry"
)

const (
	// cloudCatalogRetryBaseDelay and cloudCatalogRetryMaxDelay bound the
	// per-thread cooldown after an incomplete cloud catalog discovery,
	// mirroring Rust's CatalogRefreshBackoff (#61400): 5 seconds doubling to
	// 5 minutes.
	cloudCatalogRetryBaseDelay = 5 * time.Second
	cloudCatalogRetryMaxDelay  = 5 * time.Minute
)

// cloudCatalogRefreshBackoff is one catalog's pending cooldown. The scope
// captures the authentication and provider generation the failure belongs to,
// so an account change or configuration reset permits an immediate retry
// (Rust's McpResourceClientAuthKey/McpResourceServerCacheKey scoping).
type cloudCatalogRefreshBackoff struct {
	scope   string
	delay   time.Duration
	retryAt time.Time
}

func (b *cloudCatalogRefreshBackoff) pending(scope string, now time.Time) bool {
	if b == nil || b.scope != scope {
		return false
	}
	return now.Before(b.retryAt)
}

func nextCloudCatalogBackoff(scope string, previous *cloudCatalogRefreshBackoff, now time.Time) *cloudCatalogRefreshBackoff {
	delay := cloudCatalogRetryBaseDelay
	if previous != nil && previous.scope == scope {
		delay = previous.delay * 2
		if delay > cloudCatalogRetryMaxDelay {
			delay = cloudCatalogRetryMaxDelay
		}
	}
	return &cloudCatalogRefreshBackoff{scope: scope, delay: delay, retryAt: now.Add(delay)}
}

// cloudCatalogRefreshStore holds one refresh state per thread, mirroring
// Rust's per-thread PluginsThreadState and SkillCatalogState (#55968): a
// failure on one thread must not suppress discovery for another.
type cloudCatalogRefreshStore struct {
	mu       sync.Mutex
	byThread map[string]*cloudCatalogRefreshState
}

func (s *cloudCatalogRefreshStore) forThread(threadID string) *cloudCatalogRefreshState {
	key := strings.TrimSpace(threadID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byThread == nil {
		s.byThread = map[string]*cloudCatalogRefreshState{}
	}
	state := s.byThread[key]
	if state == nil {
		state = &cloudCatalogRefreshState{}
		s.byThread[key] = state
	}
	return state
}

func (s *cloudCatalogRefreshStore) dropThread(threadID string) {
	key := strings.TrimSpace(threadID)
	s.mu.Lock()
	state := s.byThread[key]
	delete(s.byThread, key)
	s.mu.Unlock()
	// A released runtime must not publish a catalog it discovered while unloading
	// (Rust #68000 Session::cancel_cloud_catalog_refreshes).
	if state != nil {
		state.cancelRefreshes()
	}
}

// cloudCatalogRefreshAcquireLockSpanName mirrors Rust's
// `cloud_catalog.refresh.acquire_lock` span (#63475), which keeps the refresh
// mutex wait separate from catalog preparation and refresh work.
const cloudCatalogRefreshAcquireLockSpanName = "cloud_catalog.refresh.acquire_lock"

// Rust #64917 adds the step-level spans around the same lock: the wrapper that
// acquires and prepares the catalogs for one model step, the preparation that
// runs while the lock is held, the refresh work, and the contributor's cloud
// catalog discovery.
const (
	cloudCatalogStepAcquireLockSpanName     = "cloud_catalog.step.acquire_lock"
	cloudCatalogPrepareLockedSpanName       = "cloud_catalog.prepare_locked"
	cloudCatalogRefreshSpanName             = "cloud_catalog.refresh"
	cloudPluginsRefreshCloudCatalogSpanName = "plugins.cloud.refresh_cloud_catalog"
	// cloudCatalogPrewarmSpanName traces the idle prewarm wrapper (Rust #68000).
	cloudCatalogPrewarmSpanName = "cloud_catalog.prewarm"
)

// cloudCatalogSpan opens one cloud-catalog span as a child of the span carried
// by ctx, falling back to the router's request tracer when the caller has none.
func (r *RuntimeRouter) cloudCatalogSpan(ctx context.Context, name string) *telemetry.Span {
	if parent := telemetry.SpanFromContext(ctx); parent != nil {
		return parent.StartChildSpan(name, nil)
	}
	if r != nil {
		if tracer := r.requestTracer(); tracer != nil {
			return tracer.StartSpan(name, nil)
		}
	}
	return nil
}

func endTelemetrySpan(span *telemetry.Span) {
	if span != nil {
		span.End()
	}
}

// acquireCloudCatalogRefreshPermit waits for the per-thread single-permit gate
// and records the wait in the acquire_lock span, nesting under the caller's
// span when one is carried by ctx, and marks `acquired` once the permit is
// held. The wait stops when ctx is cancelled or the thread shuts down.
func (r *RuntimeRouter) acquireCloudCatalogRefreshPermit(ctx context.Context, state *cloudCatalogRefreshState) (func(), bool) {
	var span *telemetry.Span
	if ctx != nil {
		if parent := telemetry.SpanFromContext(ctx); parent != nil {
			span = parent.StartChildSpan(cloudCatalogRefreshAcquireLockSpanName, nil)
		}
	}
	if span == nil && r != nil {
		if tracer := r.requestTracer(); tracer != nil {
			span = tracer.StartSpan(cloudCatalogRefreshAcquireLockSpanName, nil)
		}
	}
	release, acquired := state.acquire(ctx)
	if acquired && span != nil {
		span.SetAttribute("acquired", "true")
	}
	endTelemetrySpan(span)
	if !acquired {
		return nil, false
	}
	return release, true
}

// cloudCatalogRefreshState tracks one thread's catalog cooldowns and the
// successful discovery a turn can reuse across model steps.
type cloudCatalogRefreshState struct {
	mu sync.Mutex
	// gate is a single-permit semaphore that serializes catalog refreshes and
	// snapshot capture for this thread (Rust #70545). It is created lazily
	// under mu so a zero-value state keeps the same coordination semantics.
	gate          chan struct{}
	pluginBackoff *cloudCatalogRefreshBackoff
	skillBackoff  *cloudCatalogRefreshBackoff
	// pluginCompleteScope records the auth/provider generation of the last
	// complete, warning-free plugin catalog. Later steps and turns in that scope
	// reuse it; partial or warning-bearing catalogs keep retrying (Rust #61386
	// and #61400).
	pluginCompleteScope string
	pluginComplete      bool
	// skillWarningTurn deduplicates the cloud skill discovery warning to once
	// per turn (Rust #55957).
	skillWarningTurn string
	// startupRetryPending leaves a failed MCP startup check for the next gate
	// holder if this discovery is cancelled before it completes. It survives
	// cancellation while waiting, as in Rust's CloudCatalogPreparation (#70545).
	startupRetryPending bool
	now                 func() time.Time
	// idlePrewarm is the running idle catalog prewarm, if any (Rust #68000).
	idlePrewarm *cloudCatalogIdlePrewarm
	// shutdownCh closes when the thread stops serving catalog refreshes.
	shutdownCh   chan struct{}
	shutdownOnce sync.Once
}

// cloudCatalogIdlePrewarm tracks one idle prewarm so input or shutdown can end
// the extension immediately (Rust #68000 prewarm_idle_ended).
type cloudCatalogIdlePrewarm struct {
	cancel   context.CancelFunc
	extended bool
}

func (s *cloudCatalogRefreshState) gateChannel() chan struct{} {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gate == nil {
		s.gate = make(chan struct{}, 1)
	}
	return s.gate
}

// acquire takes the single-permit cloud catalog gate without blocking past
// context cancellation or thread shutdown. A nil state admits immediately.
func (s *cloudCatalogRefreshState) acquire(ctx context.Context) (func(), bool) {
	if s == nil {
		return func() {}, true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	gate := s.gateChannel()
	if gate == nil {
		return func() {}, true
	}
	shutdown := s.shutdownChannel()
	if cloudCatalogChannelClosed(shutdown) || ctx.Err() != nil {
		return nil, false
	}
	select {
	case gate <- struct{}{}:
		if ctx.Err() != nil || cloudCatalogChannelClosed(s.shutdownChannel()) {
			<-gate
			return nil, false
		}
		var once sync.Once
		return func() {
			once.Do(func() { <-gate })
		}, true
	case <-shutdown:
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
}

func (s *cloudCatalogRefreshState) shutdownChannel() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shutdownCh == nil {
		s.shutdownCh = make(chan struct{})
	}
	return s.shutdownCh
}

func cloudCatalogChannelClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// cancelRefreshes cancels the idle prewarm and any refresh lookup in flight or
// waiting on the catalog lock, and refuses later ones (Rust #68000
// Session::cancel_cloud_catalog_refreshes).
func (s *cloudCatalogRefreshState) cancelRefreshes() {
	if s == nil {
		return
	}
	shutdown := s.shutdownChannel()
	s.shutdownOnce.Do(func() { close(shutdown) })
	s.mu.Lock()
	prewarm := s.idlePrewarm
	s.mu.Unlock()
	if prewarm != nil {
		prewarm.cancel()
	}
}

func (s *cloudCatalogRefreshState) refreshesCanceled() bool {
	return s != nil && cloudCatalogChannelClosed(s.shutdownChannel())
}

// refreshContext ties one refresh to the thread's shutdown signal and, for a
// prewarm, gives the lookup a full budget measured from the lock acquisition.
func (s *cloudCatalogRefreshState) refreshContext(ctx context.Context, lookupBudget time.Duration) (context.Context, context.CancelFunc) {
	shutdown := s.shutdownChannel()
	derived, cancel := context.WithCancel(ctx)
	if cloudCatalogChannelClosed(shutdown) {
		cancel()
		return derived, cancel
	}
	go func() {
		select {
		case <-shutdown:
			cancel()
		case <-derived.Done():
		}
	}()
	if lookupBudget <= 0 {
		return derived, cancel
	}
	timed, cancelTimed := context.WithTimeout(derived, lookupBudget)
	return timed, func() {
		cancelTimed()
		cancel()
	}
}

func (s *cloudCatalogRefreshState) beginIdlePrewarm(cancel context.CancelFunc) *cloudCatalogIdlePrewarm {
	s.mu.Lock()
	defer s.mu.Unlock()
	prewarm := &cloudCatalogIdlePrewarm{cancel: cancel}
	s.idlePrewarm = prewarm
	return prewarm
}

func (s *cloudCatalogRefreshState) finishIdlePrewarm(prewarm *cloudCatalogIdlePrewarm) {
	if s == nil || prewarm == nil {
		return
	}
	s.mu.Lock()
	if s.idlePrewarm == prewarm {
		s.idlePrewarm = nil
	}
	s.mu.Unlock()
}

// endIdlePrewarm stops the current idle prewarm. Rust ends the extension when a
// turn starts or a newer refresh is scheduled (#68000).
func (s *cloudCatalogRefreshState) endIdlePrewarm() {
	if s == nil {
		return
	}
	s.mu.Lock()
	prewarm := s.idlePrewarm
	s.mu.Unlock()
	if prewarm != nil {
		prewarm.cancel()
	}
}

// markIdlePrewarmExtended records that this prewarm outlived its deadline while
// the thread stayed idle, and reports whether it is still the current one.
func (s *cloudCatalogRefreshState) markIdlePrewarmExtended(prewarm *cloudCatalogIdlePrewarm) bool {
	if s == nil || prewarm == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.idlePrewarm != prewarm {
		return false
	}
	prewarm.extended = true
	return true
}

// queueMCPStartupRetry marks the current catalog refresh as responsible for
// checking failed MCP startups when it finishes.
func (s *cloudCatalogRefreshState) queueMCPStartupRetry() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.startupRetryPending = true
	s.mu.Unlock()
}

// takeMCPStartupRetry consumes the pending startup check exactly once.
func (s *cloudCatalogRefreshState) takeMCPStartupRetry() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	pending := s.startupRetryPending
	s.startupRetryPending = false
	return pending
}

func (s *cloudCatalogRefreshState) clock() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *cloudCatalogRefreshState) pluginBackoffPending(scope string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pluginBackoff.pending(scope, s.clock())
}

func (s *cloudCatalogRefreshState) recordPluginFailure(scope string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pluginBackoff = nextCloudCatalogBackoff(scope, s.pluginBackoff, s.clock())
	s.pluginComplete = false
	s.pluginCompleteScope = ""
}

func (s *cloudCatalogRefreshState) recordPluginResult(scope string, retry bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if retry {
		s.pluginBackoff = nextCloudCatalogBackoff(scope, s.pluginBackoff, s.clock())
		s.pluginComplete = false
		s.pluginCompleteScope = ""
		return
	}
	s.pluginBackoff = nil
	s.pluginComplete = true
	s.pluginCompleteScope = scope
}

func (s *cloudCatalogRefreshState) resetPlugin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pluginBackoff = nil
	s.pluginComplete = false
	s.pluginCompleteScope = ""
}

func (s *cloudCatalogRefreshState) pluginCatalogComplete(scope string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return scope != "" && s.pluginComplete && s.pluginCompleteScope == scope
}

func (s *cloudCatalogRefreshState) skillBackoffPending(scope string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.skillBackoff.pending(scope, s.clock())
}

func (s *cloudCatalogRefreshState) recordSkillFailure(scope string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.skillBackoff = nextCloudCatalogBackoff(scope, s.skillBackoff, s.clock())
}

func (s *cloudCatalogRefreshState) clearSkillBackoff() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.skillBackoff = nil
}

func (s *cloudCatalogRefreshState) shouldWarnSkillFailure(turnID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return true
	}
	if s.skillWarningTurn == turnID {
		return false
	}
	s.skillWarningTurn = turnID
	return true
}

// cloudPluginCatalogScope identifies the authentication and provider generation
// a cached cloud catalog belongs to.
func (r *RuntimeRouter) cloudPluginCatalogScope() string {
	if r == nil || r.services.PluginCatalogProvider == nil {
		return ""
	}
	codexHome := ""
	if r.services.Config != nil {
		codexHome = strings.TrimSpace(r.services.Config.CodexHome())
	}
	identity := remoteInstalledPluginsAuthIdentityFromSnapshot(r.accountAuthSnapshot(codexHome))
	return fmt.Sprintf("%T\x00%s", r.services.PluginCatalogProvider, remoteInstalledPluginsAuthIdentityKey(identity))
}

// cloudCatalogDiscoveryCanceled reports whether a discovery failure was caused
// by cancellation, which Rust retries immediately instead of backing off.
func cloudCatalogDiscoveryCanceled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// cloudSkillCatalogScope identifies the authentication and MCP resource
// generation a cloud skill catalog belongs to, mirroring Rust's
// McpResourceClientAuthKey plus McpResourceServerCacheKey pair (#55968). A
// changed account or reconnected server therefore permits an immediate retry.
func (r *RuntimeRouter) cloudSkillCatalogScope(service *mcp.MCPService) string {
	codexHome := ""
	if r != nil && r.services.Config != nil {
		codexHome = strings.TrimSpace(r.services.Config.CodexHome())
	}
	identity := remoteInstalledPluginsAuthIdentityFromSnapshot(r.accountAuthSnapshot(codexHome))
	generation := uint64(0)
	// A provider that never reads MCP resources (a frozen snapshot, #55631)
	// keeps one generation so reconnects do not invalidate its catalog.
	if service != nil && skillprovider.UsesMCPResources(r.services.CloudSkills) {
		generation = service.ResourceCacheGeneration()
	}
	return fmt.Sprintf("%s\x00%d", remoteInstalledPluginsAuthIdentityKey(identity), generation)
}

// finishCloudCatalogStartup performs the retry check that a cancelled
// discovery left for the next catalog lock holder. Only completed, eligible
// startup failures schedule another prewarm (Rust #62876).
func (r *RuntimeRouter) finishCloudCatalogStartup(threadID string, state *cloudCatalogRefreshState) {
	if r == nil || state == nil || r.mcpRuntimes == nil || !state.takeMCPStartupRetry() {
		return
	}
	service := r.mcpRuntimes.publishedService(threadID)
	if service == nil || !service.HasFailedStartupForRetry() {
		return
	}
	r.requestMCPRuntimeReprojection(threadID)
}

// refreshCloudPluginCatalogForStep refreshes the cloud plugin catalog before a
// model step when the authentication scope changed mid-turn. A successful
// discovery is reused for the rest of the turn, failures back off, concurrent
// refreshes for one thread are serialized (Rust #55957/#55968), and MCP startup
// is queued as soon as publication changes the contributor set (Rust #62876).
func (r *RuntimeRouter) refreshCloudPluginCatalogForStep(ctx context.Context, cfg *config.Config, threadID string, turnID string) {
	r.refreshCloudPluginCatalog(ctx, cfg, threadID, turnID, 0)
}

// prewarmCloudPluginCatalogWhileIdle discovers the cloud plugin catalog while a
// thread is idle (Rust #68000). Waiting for the catalog lock can outlive the
// prewarm deadline, so the lookup keeps a full budget once the lock is won. Input
// arriving before the deadline keeps its own deadline, and ending the idle period
// or shutting the thread down cancels the lookup immediately.
func (r *RuntimeRouter) prewarmCloudPluginCatalogWhileIdle(ctx context.Context, cfg *config.Config, threadID string, turnID string, budget time.Duration) {
	if r == nil || budget <= 0 || r.services.Plugins == nil {
		return
	}
	state := r.cloudCatalogs.forThread(threadID)
	if state.refreshesCanceled() {
		return
	}
	span := r.cloudCatalogSpan(ctx, cloudCatalogPrewarmSpanName)
	defer endTelemetrySpan(span)
	prewarmCtx, cancel := context.WithCancel(ctx)
	prewarm := state.beginIdlePrewarm(cancel)
	defer func() {
		state.finishIdlePrewarm(prewarm)
		cancel()
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.refreshCloudPluginCatalog(prewarmCtx, cfg, threadID, turnID, budget)
	}()
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-done:
		return
	case <-timer.C:
	}
	if state.markIdlePrewarmExtended(prewarm) {
		span.SetAttribute("extended", "true")
	}
	select {
	case <-done:
	case <-prewarmCtx.Done():
	}
}

// endCloudPluginPrewarmIdle ends the idle extension when a turn starts or a newer
// catalog refresh is scheduled (Rust #68000 end_cloud_plugin_prewarm_idle).
func (r *RuntimeRouter) endCloudPluginPrewarmIdle(threadID string) {
	if r == nil {
		return
	}
	r.cloudCatalogs.forThread(threadID).endIdlePrewarm()
}

// cancelCloudCatalogRefreshes stops the thread's catalog refreshes when its
// session shuts down (Rust #68000 cancel_cloud_catalog_refreshes).
func (r *RuntimeRouter) cancelCloudCatalogRefreshes(threadID string) {
	if r == nil {
		return
	}
	r.cloudCatalogs.forThread(threadID).cancelRefreshes()
}

// refreshCloudPluginCatalog discovers and publishes one thread's cloud plugin
// catalog. A non-zero lookupBudget bounds the discovery once the lock is held.
func (r *RuntimeRouter) refreshCloudPluginCatalog(ctx context.Context, cfg *config.Config, threadID string, turnID string, lookupBudget time.Duration) {
	if r == nil || r.services.Plugins == nil {
		return
	}
	state := r.cloudCatalogs.forThread(threadID)
	if cfg == nil || !features.Enabled(cfg.FeatureSettings(), "plugins") || r.services.PluginCatalogProvider == nil {
		hadCatalog := r.services.Plugins.CloudPluginCatalogKey() != "" || r.services.Plugins.CloudPluginCatalog() != nil
		r.services.Plugins.SetCloudPluginCatalog(nil, "")
		state.resetPlugin()
		if hadCatalog {
			r.requestMCPRuntimeReprojection(threadID)
		}
		return
	}
	scope := r.cloudPluginCatalogScope()
	if scope == "" {
		return
	}
	if state.pluginCatalogComplete(scope) || state.pluginBackoffPending(scope) {
		return
	}
	// Leave the retry flag set while waiting for the lock so cancellation keeps
	// the startup check for the next discovery.
	state.queueMCPStartupRetry()
	// Rust #64917: the step-level lock span covers the wait plus the preparation
	// that runs while the gate is held; the preparation has its own child span.
	stepSpan := r.cloudCatalogSpan(ctx, cloudCatalogStepAcquireLockSpanName)
	release, acquired := r.acquireCloudCatalogRefreshPermit(ctx, state)
	if !acquired {
		endTelemetrySpan(stepSpan)
		return
	}
	defer release()
	if state.refreshesCanceled() {
		endTelemetrySpan(stepSpan)
		return
	}
	// A prewarm lookup gets a full budget once the catalog lock is won (Rust #68000).
	lookupCtx, cancelLookup := state.refreshContext(ctx, lookupBudget)
	defer cancelLookup()
	prepareSpan := r.cloudCatalogSpan(ctx, cloudCatalogPrepareLockedSpanName)
	r.finishCloudCatalogStartup(threadID, state)
	endTelemetrySpan(prepareSpan)
	endTelemetrySpan(stepSpan)
	if state.pluginCatalogComplete(scope) || state.pluginBackoffPending(scope) {
		return
	}
	// Re-arm the check for this discovery. It must survive a cancellation that
	// returns before the end-of-refresh check below.
	state.queueMCPStartupRetry()
	// Rust #64917 traces the refresh work and the contributor discovery it runs.
	refreshSpan := r.cloudCatalogSpan(ctx, cloudCatalogRefreshSpanName)
	discoverSpan := r.cloudCatalogSpan(ctx, cloudPluginsRefreshCloudCatalogSpanName)
	catalog, err := plugin.ListPluginCatalog(lookupCtx, r.services.PluginCatalogProvider, plugin.PluginListQuery{
		ThreadID: strings.TrimSpace(threadID),
		TurnID:   strings.TrimSpace(turnID),
	})
	endTelemetrySpan(discoverSpan)
	defer endTelemetrySpan(refreshSpan)
	if err != nil {
		if cloudCatalogDiscoveryCanceled(err) {
			// The pending flag survives for the next lock holder.
			return
		}
		state.recordPluginFailure(scope)
		r.finishCloudCatalogStartup(threadID, state)
		return
	}
	if r.cloudPluginCatalogScope() != scope {
		r.finishCloudCatalogStartup(threadID, state)
		return
	}
	r.services.Plugins.SetCloudPluginCatalog(catalog, scope)
	// Queue the prewarm before metrics or a slower sibling's completion so the
	// MCP servers can start while cloud discovery is still winding down.
	r.requestMCPRuntimeReprojection(threadID)
	needsRetry := catalog == nil || catalog.IsPartial || len(catalog.Warnings) > 0
	state.recordPluginResult(scope, needsRetry)
	// Rust #56530 measures the published cloud plugin catalog.
	r.recordCatalogEntries(pluginCatalogEntriesMetric, catalogStageCloud, len(catalog.Entries), catalog.IsPartial, len(catalog.Warnings))
	r.finishCloudCatalogStartup(threadID, state)
}
