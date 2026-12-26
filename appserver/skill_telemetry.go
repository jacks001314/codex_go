package appserver

import (
	"context"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"codex_go/config"
	promptctx "codex_go/prompt"
	"codex_go/telemetry"
	"codex_go/turn"
)

const (
	skillInjectionMetricName    = "codex.skill.injected"
	skillTurnDurationMetricName = "codex.skill.turn.duration_seconds"
)

// skillTurnMetrics tracks the plugins used by one turn so duration can be
// emitted once per plugin when the turn reaches a terminal state (Rust #40724).
//
// The object is shared with the turn's skill tools and is finished at most
// once. Rust #70558 keeps a per-turn SkillTurnMetrics that steps retain; Code
// Mode can keep using a step's tools after another turn starts, so attributing
// through the currently active turn would report the call against the wrong
// turn. Finish takes the usage once, leaving only the metadata behind, so a
// late retained tool cannot emit a second histogram or pollute a later turn.
type skillTurnMetrics struct {
	threadID        string
	turnID          string
	modelSlug       string
	reasoningEffort string
	startedAt       time.Time

	mu    sync.Mutex
	usage *skillTurnUsage
	// seen deduplicates implicit invocations for this turn. Rust keeps the
	// equivalent set in the turn extension data (core ImplicitSkillInvocations)
	// for command-detected invocations and in none of the skills.read path; Go
	// keeps one set on the turn's shared state so a direct read and a Code Mode
	// nested read of the same skill agree while a retained step is still live.
	seen map[string]struct{}
}

type skillTurnUsage struct {
	plugins map[string]struct{}
	failed  bool
}

func newSkillTurnMetrics(threadID string, turnID string, modelSlug string, reasoningEffort string, startedAt time.Time) *skillTurnMetrics {
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	if threadID == "" || turnID == "" {
		return nil
	}
	if startedAt.IsZero() {
		startedAt = time.Now()
	}
	return &skillTurnMetrics{
		threadID:        threadID,
		turnID:          turnID,
		modelSlug:       firstNonEmpty(strings.TrimSpace(modelSlug), "unknown"),
		reasoningEffort: firstNonEmpty(strings.TrimSpace(reasoningEffort), "default"),
		startedAt:       startedAt,
		usage:           &skillTurnUsage{plugins: map[string]struct{}{}},
		seen:            map[string]struct{}{},
	}
}

// recordPlugin attributes one recorded skill invocation to the turn while its
// usage is still live. Once the turn finished, late usage is dropped.
func (m *skillTurnMetrics) recordPlugin(pluginID string) {
	if m == nil {
		return
	}
	pluginID = firstNonEmpty(strings.TrimSpace(pluginID), "unattributed")
	m.mu.Lock()
	if m.usage != nil {
		m.usage.plugins[pluginID] = struct{}{}
	}
	m.mu.Unlock()
}

func (m *skillTurnMetrics) markFailed() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.usage != nil {
		m.usage.failed = true
	}
	m.mu.Unlock()
}

// updateIdentity replaces the turn's model and effort with the identity the
// turn configuration resolved. Empty values keep what the turn started with.
func (m *skillTurnMetrics) updateIdentity(modelSlug string, reasoningEffort string) {
	if m == nil {
		return
	}
	modelSlug = strings.TrimSpace(modelSlug)
	reasoningEffort = strings.TrimSpace(reasoningEffort)
	m.mu.Lock()
	if modelSlug != "" {
		m.modelSlug = modelSlug
	}
	if reasoningEffort != "" {
		m.reasoningEffort = reasoningEffort
	}
	m.mu.Unlock()
}

// claimInvocation inserts key into the turn's implicit-invocation dedupe set
// and reports whether it was new. Rust keeps the equivalent set on the turn's
// extension data (core ImplicitSkillInvocations) and in the analytics reducer
// (resource_skill_invocations); both survive turn completion, so a Code Mode
// step retained by the turn keeps its own dedupe after finish took the usage.
// The dedupe set is independent of the take-once duration usage.
func (m *skillTurnMetrics) claimInvocation(key string) bool {
	if m == nil || strings.TrimSpace(key) == "" {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.seen == nil {
		m.seen = map[string]struct{}{}
	}
	if _, duplicate := m.seen[key]; duplicate {
		return false
	}
	m.seen[key] = struct{}{}
	return true
}

func (m *skillTurnMetrics) markSeen(key string) {
	if m == nil || strings.TrimSpace(key) == "" {
		return
	}
	m.mu.Lock()
	if m.seen == nil {
		m.seen = map[string]struct{}{}
	}
	m.seen[key] = struct{}{}
	m.mu.Unlock()
}

// finish takes the turn's usage once and emits one duration histogram per
// plugin. Later calls observe no usage and emit nothing, matching Rust's
// `Mutex<Option<TurnUsage>>::take()`.
func (m *skillTurnMetrics) finish(metrics telemetry.CounterDurationSink, status TurnStatus) {
	if m == nil {
		return
	}
	m.mu.Lock()
	usage := m.usage
	m.usage = nil
	modelSlug := m.modelSlug
	reasoningEffort := m.reasoningEffort
	m.mu.Unlock()
	if usage == nil {
		return
	}
	plugins := make([]string, 0, len(usage.plugins))
	for pluginID := range usage.plugins {
		plugins = append(plugins, pluginID)
	}
	failed := usage.failed
	if len(plugins) == 0 {
		return
	}
	sort.Strings(plugins)

	statusTag := string(status)
	switch status {
	case TurnStatusCompleted:
		statusTag = "completed"
	case TurnStatusFailed:
		statusTag = "error"
	case TurnStatusInterrupted:
		statusTag = "aborted"
	}
	if failed && status == TurnStatusCompleted {
		statusTag = "error"
	}
	durationSeconds := int(math.Ceil(time.Since(m.startedAt).Seconds()))
	if durationSeconds < 0 {
		durationSeconds = 0
	}
	if metrics == nil {
		return
	}
	for _, pluginID := range plugins {
		tags := map[string]string{
			"plugin_id":        sanitizeMetricTagValue(pluginID),
			"model_slug":       sanitizeMetricTagValue(modelSlug),
			"reasoning_effort": sanitizeMetricTagValue(reasoningEffort),
			"status":           statusTag,
		}
		recordSkillTurnDuration(metrics, durationSeconds, tags)
	}
}

func (m *skillTurnMetrics) reasoningEffortOr(fallback string) string {
	if m != nil {
		m.mu.Lock()
		value := strings.TrimSpace(m.reasoningEffort)
		m.mu.Unlock()
		if value != "" {
			return value
		}
	}
	return firstNonEmpty(strings.TrimSpace(fallback), "default")
}

func (m *skillTurnMetrics) modelSlugOr(fallback string) string {
	if m != nil {
		m.mu.Lock()
		value := strings.TrimSpace(m.modelSlug)
		m.mu.Unlock()
		if value != "" {
			return value
		}
	}
	return firstNonEmpty(strings.TrimSpace(fallback), "unknown")
}

func (r *RuntimeRouter) startSkillTurnMetrics(threadID string, turnID string, modelSlug string, reasoningEffort string, startedAt time.Time) *skillTurnMetrics {
	if r == nil {
		return nil
	}
	state := newSkillTurnMetrics(threadID, turnID, modelSlug, reasoningEffort, startedAt)
	if state == nil {
		return nil
	}
	r.skillTurnMetricsMu.Lock()
	if r.skillTurnMetrics == nil {
		r.skillTurnMetrics = map[string]*skillTurnMetrics{}
	}
	r.skillTurnMetrics[skillTurnMetricKey(state.threadID, state.turnID)] = state
	r.skillTurnMetricsMu.Unlock()
	return state
}

// ensureSkillTurnMetricsForConfig creates or refreshes the turn's shared skill
// metrics state from the already-loaded turn configuration. Rust's
// SkillTelemetry creates SkillTurnMetrics in on_turn_start, so prompt injection
// and the step's skill tools all attribute to the same turn (#70558).
func (r *RuntimeRouter) ensureSkillTurnMetricsForConfig(threadID string, turnID string, modelID string, cfg *config.Config, params *turn.TurnStartParams) *skillTurnMetrics {
	if r == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return nil
	}
	modelID = firstNonEmpty(strings.TrimSpace(modelID), turnParamModel(params), stringConfigValue(cfg, "model"), defaultModelForAppTurn())
	effort := appReasoningEffortForTurn(cfg, params)
	originator := ""
	if params != nil {
		originator = params.Originator
	}
	if strings.TrimSpace(effort) == "" {
		if info := r.modelInfoForRuntimeWithConfigAndOriginator(modelID, cfg, originator); info != nil {
			effort = strings.TrimSpace(info.DefaultReasoningLevel)
		}
	}
	if state := r.skillTurnMetricsFor(threadID, turnID); state != nil {
		state.updateIdentity(modelID, effort)
		return state
	}
	return r.startSkillTurnMetrics(threadID, turnID, modelID, effort, time.Now())
}

// refreshSkillTurnMetricsForConfig refreshes the identity of a live turn's
// shared state from the loaded config. It never creates an entry, so synthetic
// tool plans and compaction replacement contexts cannot leak into the router's
// turn map.
func (r *RuntimeRouter) refreshSkillTurnMetricsForConfig(threadID string, turnID string, modelID string, cfg *config.Config, params *turn.TurnStartParams) {
	if r == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return
	}
	state := r.skillTurnMetricsFor(threadID, turnID)
	if state == nil {
		return
	}
	modelID = firstNonEmpty(strings.TrimSpace(modelID), turnParamModel(params), stringConfigValue(cfg, "model"), defaultModelForAppTurn())
	effort := appReasoningEffortForTurn(cfg, params)
	originator := ""
	if params != nil {
		originator = params.Originator
	}
	if strings.TrimSpace(effort) == "" {
		if info := r.modelInfoForRuntimeWithConfigAndOriginator(modelID, cfg, originator); info != nil {
			effort = strings.TrimSpace(info.DefaultReasoningLevel)
		}
	}
	state.updateIdentity(modelID, effort)
}

// ensureSkillTurnMetrics keeps the turn's already-shared state and refreshes
// its identity from the resolved turn configuration.
func (r *RuntimeRouter) ensureSkillTurnMetrics(threadID string, turnID string, modelSlug string, reasoningEffort string, startedAt time.Time) *skillTurnMetrics {
	if state := r.skillTurnMetricsFor(threadID, turnID); state != nil {
		state.updateIdentity(modelSlug, reasoningEffort)
		return state
	}
	return r.startSkillTurnMetrics(threadID, turnID, modelSlug, reasoningEffort, startedAt)
}

func (r *RuntimeRouter) skillTurnMetricsFor(threadID string, turnID string) *skillTurnMetrics {
	if r == nil {
		return nil
	}
	r.skillTurnMetricsMu.Lock()
	defer r.skillTurnMetricsMu.Unlock()
	return r.skillTurnMetrics[skillTurnMetricKey(threadID, turnID)]
}

// refreshSkillTurnMetricsIdentity records the resolved request model and
// reasoning effort for the live turn. The tool plan is built before the turn
// configuration is finalized, so this keeps the shared object's identity in
// sync for the step tools and the terminal duration histogram.
func (r *RuntimeRouter) refreshSkillTurnMetricsIdentity(threadID string, turnID string, modelSlug string, reasoningEffort string) {
	if r == nil {
		return
	}
	state := r.skillTurnMetricsFor(threadID, turnID)
	if state == nil {
		return
	}
	state.updateIdentity(modelSlug, reasoningEffort)
}

func (r *RuntimeRouter) recordSkillTurnPluginUsage(threadID string, turnID string, pluginID string) {
	if state := r.skillTurnMetricsFor(threadID, turnID); state != nil {
		state.recordPlugin(pluginID)
	}
}

func (r *RuntimeRouter) markSkillTurnMetricsFailed(threadID string, turnID string) {
	if state := r.skillTurnMetricsFor(threadID, turnID); state != nil {
		state.markFailed()
	}
}

// finishSkillTurnMetrics emits one duration histogram per plugin used by the
// turn and removes the state from the router. A retained step still holds the
// state object (and its metadata), but its usage was taken here, so a late
// call cannot emit another histogram or attribute usage to a later turn.
func (r *RuntimeRouter) finishSkillTurnMetrics(threadID string, turnID string, status TurnStatus) {
	if r == nil {
		return
	}
	key := skillTurnMetricKey(threadID, turnID)
	r.skillTurnMetricsMu.Lock()
	state := r.skillTurnMetrics[key]
	delete(r.skillTurnMetrics, key)
	r.skillTurnMetricsMu.Unlock()
	if state == nil {
		return
	}
	state.finish(r.services.SkillInjectionMetrics, status)
}

func recordSkillTurnDuration(metrics interface {
	Counter(string, int, map[string]string)
	RecordDuration(string, time.Duration, map[string]string)
}, durationSeconds int, tags map[string]string) {
	switch sink := metrics.(type) {
	case interface {
		Histogram(string, int, map[string]string)
	}:
		sink.Histogram(skillTurnDurationMetricName, durationSeconds, tags)
	case interface {
		RecordDurationSecondsWithDescription(string, string, time.Duration, map[string]string)
	}:
		sink.RecordDurationSecondsWithDescription(
			skillTurnDurationMetricName,
			"Skill turn duration in seconds.",
			time.Duration(durationSeconds)*time.Second,
			tags,
		)
	default:
		metrics.RecordDuration(skillTurnDurationMetricName, time.Duration(durationSeconds)*time.Second, tags)
	}
}

func (r *RuntimeRouter) skillTurnReasoningEffort(threadID string, turnID string, fallback string) string {
	return r.skillTurnMetricsFor(threadID, turnID).reasoningEffortOr(fallback)
}

func (r *RuntimeRouter) skillTurnModelSlug(threadID string, turnID string, fallback string) string {
	return r.skillTurnMetricsFor(threadID, turnID).modelSlugOr(fallback)
}

// emitSkillInjectionMetric records the Rust #40724 dimensions for explicit and
// implicit skill invocations.
func (r *RuntimeRouter) emitSkillInjectionMetric(threadID string, turnID string, skillName string, status string, pluginID string, modelID string, reasoningEffort string, invokeType string) {
	r.emitSkillInjectionMetricForState(nil, threadID, turnID, skillName, status, pluginID, modelID, reasoningEffort, invokeType)
}

func (r *RuntimeRouter) emitSkillInjectionMetricForState(state *skillTurnMetrics, threadID string, turnID string, skillName string, status string, pluginID string, modelID string, reasoningEffort string, invokeType string) {
	if r == nil || r.services.SkillInjectionMetrics == nil {
		return
	}
	if state == nil {
		state = r.skillTurnMetricsFor(threadID, turnID)
	}
	r.services.SkillInjectionMetrics.Counter(skillInjectionMetricName, 1, map[string]string{
		"status":           status,
		"skill":            sanitizeMetricTagValue(skillName),
		"invoke_type":      invokeType,
		"plugin_id":        sanitizeMetricTagValue(firstNonEmpty(strings.TrimSpace(pluginID), "unattributed")),
		"model_slug":       sanitizeMetricTagValue(state.modelSlugOr(modelID)),
		"reasoning_effort": sanitizeMetricTagValue(state.reasoningEffortOr(reasoningEffort)),
	})
}

func skillTurnMetricKey(threadID string, turnID string) string {
	return strings.TrimSpace(threadID) + "\x00" + strings.TrimSpace(turnID)
}

// turnSkillInvocationSink attributes a step's skill tool invocations to the
// turn that built the step (Rust #70558). It captures the step's turn-bound
// SkillTurnMetrics, falling back to the router's live state for that turn.
type turnSkillInvocationSink struct {
	router          *RuntimeRouter
	threadID        string
	turnID          string
	modelID         string
	productClientID string
	fallbackEffort  string

	mu    sync.Mutex
	state *skillTurnMetrics
}

func (s *turnSkillInvocationSink) metricsState() *skillTurnMetrics {
	if s == nil || s.router == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == nil {
		s.state = s.router.skillTurnMetricsFor(s.threadID, s.turnID)
	}
	return s.state
}

// RecordSkillInvocation records one implicit skill invocation reported by a
// step's skills tool. The originating turn is the one captured when the step
// was built, so Code Mode retaining the tool after another turn starts keeps
// the analytics and metrics on the original turn.
func (s *turnSkillInvocationSink) RecordSkillInvocation(ctx context.Context, inv turn.SkillInvocation) {
	if s == nil || s.router == nil {
		return
	}
	threadID := firstNonEmpty(strings.TrimSpace(inv.ThreadID), s.threadID)
	turnID := firstNonEmpty(strings.TrimSpace(inv.TurnID), s.turnID)
	modelID := firstNonEmpty(strings.TrimSpace(inv.ModelID), s.modelID)
	if threadID == "" || turnID == "" {
		return
	}
	skill := promptctx.InstructionsSkillMetadata{
		Name:           inv.Name,
		Scope:          inv.Scope(),
		LocatorKind:    inv.LocatorKind(),
		PluginID:       inv.PluginID,
		RemotePluginID: inv.RemotePluginID,
		AuthorityKind:  inv.AuthorityKind,
		AuthorityID:    inv.AuthorityID,
	}
	if strings.EqualFold(strings.TrimSpace(inv.AuthorityKind), "host") {
		// Host invocations are keyed and telemetry-ID'd by their native path
		// and discovered scope; PackageID/ResourceID stay empty so
		// isResourceBackedSkill does not turn every host skill into the same
		// `resource:SKILL.md` key (Rust SkillInvocationLocation::Host).
		skill.Path = inv.HostNativePath
	} else {
		skill.Path = inv.MainResource
		skill.LocatorPath = inv.PackageID
		skill.PackageID = inv.PackageID
		skill.ResourceID = inv.MainResource
	}
	invokeType := firstNonEmpty(strings.TrimSpace(inv.InvokeType), telemetry.SkillInvocationTypeImplicit)
	state := s.metricsState()
	if state != nil && !state.claimInvocation(implicitSkillInvocationSeenKey(skill)) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.router.trackSkillInvocationEvent(ctx, threadID, turnID, modelID, s.productClientID, skill, invokeType)
	if state != nil {
		state.recordPlugin(skill.PluginID)
	} else {
		s.router.recordSkillTurnPluginUsage(threadID, turnID, skill.PluginID)
	}
	s.router.emitSkillInjectionMetricForState(state, threadID, turnID, skill.Name, "ok", skill.PluginID, modelID, s.fallbackEffort, invokeType)
}

// skillInvocationSinkForTurn binds a step's skill tools to the originating
// turn's shared SkillTurnMetrics (Rust #70558). A nil router or missing turn
// identity returns nil so callers keep the post-tool fallback behavior.
func (r *RuntimeRouter) skillInvocationSinkForTurn(threadID string, turnID string, modelID string, productClientID string, fallbackEffort string) turn.SkillInvocationSink {
	if r == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return nil
	}
	return &turnSkillInvocationSink{
		router:          r,
		threadID:        strings.TrimSpace(threadID),
		turnID:          strings.TrimSpace(turnID),
		modelID:         strings.TrimSpace(modelID),
		productClientID: strings.TrimSpace(productClientID),
		fallbackEffort:  strings.TrimSpace(fallbackEffort),
		state:           r.skillTurnMetricsFor(threadID, turnID),
	}
}
