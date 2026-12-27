package telemetry

import (
	"context"
	"strings"
	"sync"
	"time"

	"codex_go/metrics"
	"codex_go/model"
)

// Rust parity: codex-rs/otel/src/events/session_telemetry.rs (SessionTelemetry's
// metadata and the log_event! / trace_event! / log_and_trace_event! macros) and
// events/shared.rs.
//
// Every session metric has a matching diagnostic record: the log-only half goes
// to the logs pipeline (a record whose tracing target is `codex_otel.log_only`),
// and the trace-safe half becomes an event on the span the caller is running
// inside. Rust's tracing layer drops an event that has no enclosing span, so a
// trace record outside a span is not exported either.

// Target names mirror codex-otel's targets.rs.
const (
	OtelLogOnlyTarget   = "codex_otel.log_only"
	OtelTraceSafeTarget = "codex_otel.trace_safe"
)

// SessionTelemetryMetadata mirrors codex-otel's SessionTelemetryMetadata: the
// per-conversation identity every record carries.
type SessionTelemetryMetadata struct {
	// ConversationID is Rust's conversation.id (the thread id).
	ConversationID string
	// AgentName is Rust's agent_name: the canonical agent path, or the thread's
	// legacy nickname/id.
	AgentName string
	// AuthMode is absent when the session has no auth mode.
	AuthMode string
	// AccountID / AccountEmail are absent for API-key sessions.
	AccountID    string
	AccountEmail string
	// Originator is the bounded client originator.
	Originator string
	// Model and Slug name the model the session runs.
	Model string
	Slug  string
	// LogUserPrompts gates whether prompt text may reach the log record.
	LogUserPrompts bool
	// AuthEnv reports which auth-related environment variables the process sees
	// (Rust's SessionTelemetry::with_auth_env).
	AuthEnv AuthEnvTelemetryMetadata
	// AppVersion is the Codex version reporting the record.
	AppVersion string
	// TerminalType is the client's terminal name.
	TerminalType string
	// ProductSKU is the bounded product attribution the session reports with
	// metrics, when the host knows it (Rust metadata.product_sku).
	ProductSKU string
	// ServiceName is the session's sanitized metrics service name, when the
	// host supplies one (Rust metadata.service_name).
	ServiceName string
	// SessionSource is the session's low-cardinality source label (Rust
	// metadata.session_source: cli, vscode, exec, appServer, ...).
	SessionSource string
}

// LogRecordSink receives the log-only records the session telemetry emits.
// Rust's records reach the exporter through the tracing log layer; Go hands
// them to the logs client directly so per-call telemetry never reaches the
// process logger (Rust's stderr layer is filtered by RUST_LOG and its log DB
// turns these targets off).
type LogRecordSink interface {
	Emit(record OTLPLogRecord)
}

// SessionTelemetry emits Rust's session telemetry records.
type SessionTelemetry struct {
	Metadata SessionTelemetryMetadata
	mu       sync.RWMutex
	// LogSSEDeltas suppresses the per-delta `codex.sse_event` log records when
	// false, while errors and metrics keep reporting (Rust #58034
	// `without_sse_delta_logs`). It defaults to true.
	LogSSEDeltas bool
	// Logs receives the log-only half; nil drops it, like a process without an
	// OTEL log layer.
	Logs LogRecordSink
	// Tracer opens the spans the instrumented subsystems report (Rust's tracing
	// spans exported through the tracestate/tracer provider); nil keeps the
	// span instrumentation inert.
	Tracer *Tracer
	// Clock overrides the record timestamp (tests).
	Clock func() time.Time
	// OnSSECompleted observes every completed model response, including one
	// without a usage block. The app server uses it to retain the latest
	// reasoning-removal report per live thread for feedback tags (Rust #62883).
	OnSSECompleted func(model.SSECompletedRecord)
	// Metrics is the session's metrics client (Rust SessionTelemetry.metrics).
	// nil keeps session metric methods inert.
	Metrics *MetricsClient
	// MetricsUseMetadataTags applies SessionMetricTagValues to the session's
	// metric observations (Rust metrics_use_metadata_tags, true for WithMetrics).
	MetricsUseMetadataTags bool
}

// NewSessionTelemetry builds an emitter for one conversation's metadata.
func NewSessionTelemetry(metadata SessionTelemetryMetadata) *SessionTelemetry {
	session := &SessionTelemetry{Metadata: metadata, LogSSEDeltas: true, MetricsUseMetadataTags: true}
	// Rust SessionTelemetry::new starts with crate::metrics::global(), so a
	// session created after an exporter install inherits that active client and
	// its later replacement. A non-MetricsClient recorder remains accessible to
	// the legacy global helpers below instead.
	if recorder := metrics.Global(); recorder != nil {
		if client, ok := recorder.(*MetricsClient); ok && client.IsActive() {
			session.Metrics = client
		}
	}
	return session
}

// WithMetrics binds a metrics client and enables Rust's session metadata tags
// on metrics recorded through this session telemetry.
func (t *SessionTelemetry) WithMetrics(client *MetricsClient) *SessionTelemetry {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	t.Metrics = client
	t.MetricsUseMetadataTags = true
	t.mu.Unlock()
	return t
}

// WithMetricsWithoutMetadataTags binds a metrics client without adding session
// metadata tags to its observations (Rust
// SessionTelemetry::with_metrics_without_metadata_tags).
func (t *SessionTelemetry) WithMetricsWithoutMetadataTags(client *MetricsClient) *SessionTelemetry {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	t.Metrics = client
	t.MetricsUseMetadataTags = false
	t.mu.Unlock()
	return t
}

// WithModel sets the model metadata on a copied session telemetry, mirroring
// Rust SessionTelemetry::with_model used for step model switches.
func (t *SessionTelemetry) WithModel(model string, slug string) *SessionTelemetry {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	t.Metadata.Model = model
	t.Metadata.Slug = slug
	t.mu.Unlock()
	return t
}

// WithProviderMetrics binds the provider's metrics client, if any.
func (t *SessionTelemetry) WithProviderMetrics(provider *OtelProvider) *SessionTelemetry {
	if t == nil || provider == nil || provider.Metrics() == nil {
		return t
	}
	return t.WithMetrics(provider.Metrics())
}

// MetricsEnabled reports whether this session currently has an active metrics
// exporter (Rust SessionTelemetry::metrics_enabled, #70565).
func (t *SessionTelemetry) MetricsEnabled() bool {
	if t == nil {
		return false
	}
	t.mu.RLock()
	client := t.Metrics
	t.mu.RUnlock()
	return client != nil && client.IsActive()
}

// Counter records one counter observation through this session's active
// metrics client with the session's metadata tags.
func (t *SessionTelemetry) Counter(name string, inc int, tags map[string]string) {
	if t == nil {
		return
	}
	merged, err := t.tagsWithMetadata(tags)
	if err != nil {
		return
	}
	t.mu.RLock()
	client := t.Metrics
	t.mu.RUnlock()
	if client != nil {
		client.Counter(name, inc, merged)
	}
}

// Histogram records one histogram observation through this session's active
// metrics client with the session's metadata tags.
func (t *SessionTelemetry) Histogram(name string, value int, tags map[string]string) {
	if t == nil {
		return
	}
	merged, err := t.tagsWithMetadata(tags)
	if err != nil {
		return
	}
	t.mu.RLock()
	client := t.Metrics
	t.mu.RUnlock()
	if client != nil {
		client.Histogram(name, value, merged)
	}
}

// HistogramWithBounds records one histogram observation with explicit buckets
// through this session's active metrics client and metadata tags.
func (t *SessionTelemetry) HistogramWithBounds(name string, value int, boundaries []float64, tags map[string]string) {
	if t == nil {
		return
	}
	merged, err := t.tagsWithMetadata(tags)
	if err != nil {
		return
	}
	t.mu.RLock()
	client := t.Metrics
	t.mu.RUnlock()
	if client != nil {
		client.HistogramWithBounds(name, value, boundaries, merged)
	}
}

// RecordDuration records one duration observation through this session's
// active metrics client and metadata tags.
func (t *SessionTelemetry) RecordDuration(name string, duration time.Duration, tags map[string]string) {
	if t == nil {
		return
	}
	merged, err := t.tagsWithMetadata(tags)
	if err != nil {
		return
	}
	t.mu.RLock()
	client := t.Metrics
	t.mu.RUnlock()
	if client != nil {
		client.RecordDuration(name, duration, merged)
	}
}

// tagsWithMetadata mirrors Rust's SessionTelemetry::tags_with_metadata: the
// session metadata is appended first and the caller tags win over overlapping
// keys, matching Rust's `merged.extend(self.metadata_tag_refs()?)`.
func (t *SessionTelemetry) tagsWithMetadata(tags map[string]string) (map[string]string, error) {
	t.mu.RLock()
	useMetadata := t.MetricsUseMetadataTags
	metadata := SessionTelemetryMetadataTags(
		t.Metadata.AuthMode,
		t.Metadata.SessionSource,
		t.Metadata.Originator,
		t.Metadata.ServiceName,
		t.Metadata.Model,
		t.Metadata.AppVersion,
	)
	t.mu.RUnlock()
	merged := make(map[string]string, len(tags)+6)
	for key, value := range tags {
		merged[key] = value
	}
	if !useMetadata {
		return merged, nil
	}
	for _, tag := range metadata {
		if tag.Value == "" {
			continue
		}
		if err := validateMetricTagKey(tag.Key); err != nil {
			return nil, err
		}
		if err := validateMetricTagValue(tag.Value); err != nil {
			return nil, err
		}
	}
	for _, tag := range metadata {
		if tag.Value == "" {
			continue
		}
		merged[tag.Key] = tag.Value
	}
	return merged, nil
}

// SessionTelemetryMetadataTags lists the optional session metadata metric tags
// in Rust's order. Empty optional values are omitted by tagsWithMetadata.
func SessionTelemetryMetadataTags(authMode string, sessionSource string, originator string, serviceName string, model string, appVersion string) []MetricTagValue {
	return []MetricTagValue{
		{Key: AuthModeTag, Value: authMode},
		{Key: SessionSourceTag, Value: sessionSource},
		{Key: OriginatorTag, Value: originator},
		{Key: ServiceNameTag, Value: serviceName},
		{Key: ModelTag, Value: model},
		{Key: AppVersionTag, Value: appVersion},
	}
}

// WithoutSSEDeltaLogs suppresses successful SSE delta log records while
// retaining errors and every metric (Rust #58034).
func (t *SessionTelemetry) WithoutSSEDeltaLogs() *SessionTelemetry {
	if t == nil {
		return nil
	}
	t.LogSSEDeltas = false
	return t
}

// The session telemetry is the sink the model client reports its records and
// client spans to.
var _ model.SessionTelemetrySink = (*SessionTelemetry)(nil)

// LogAndTraceEvent emits Rust's log_and_trace_event!: the diagnostic record to
// the logs pipeline and the trace-safe event to the span in ctx, when there is
// one.
func (t *SessionTelemetry) LogAndTraceEvent(ctx context.Context, eventName string, fields map[string]string, logOnly map[string]string, traceOnly map[string]string) {
	t.LogEvent(ctx, eventName, fields, logOnly)
	t.TraceEvent(ctx, eventName, fields, traceOnly)
}

// LogEvent emits Rust's log_event!: a `codex_otel.log_only` record carrying the
// event fields plus the session identity. The record has no message body, as
// Rust's events do not set a `message` field.
func (t *SessionTelemetry) LogEvent(ctx context.Context, eventName string, fields map[string]string, logOnly map[string]string) {
	if t == nil || t.Logs == nil {
		return
	}
	record := make(map[string]string, 12+len(fields)+len(logOnly))
	record["event.name"] = eventName
	t.addLogMetadata(record)
	for key, value := range fields {
		record[key] = value
	}
	for key, value := range logOnly {
		record[key] = value
	}
	t.Logs.Emit(OTLPLogRecord{
		TimeUnixNano:   timeUnixNanoString(t.now()),
		SeverityNumber: otlpSeverityInfo,
		SeverityText:   "INFO",
		// Rust's events carry no `message` field, so the record has no body.
		Target:     OtelLogOnlyTarget,
		Attributes: sortedMetricTags(record),
	})
}

// TraceEvent records the trace-safe half on the span carried in ctx. Without an
// enclosing span the record is dropped, mirroring Rust's tracing layer.
func (t *SessionTelemetry) TraceEvent(ctx context.Context, eventName string, fields map[string]string, traceOnly map[string]string) {
	if t == nil {
		return
	}
	span := SpanFromContext(ctx)
	if span == nil {
		return
	}
	attributes := map[string]string{
		"level":      "INFO",
		"target":     OtelTraceSafeTarget,
		"event.name": eventName,
	}
	t.addTraceMetadata(attributes)
	for key, value := range fields {
		attributes[key] = value
	}
	for key, value := range traceOnly {
		attributes[key] = value
	}
	span.AddEvent(eventName, attributes, t.now())
}

// EmitTraceSafeEvent records a trace-safe diagnostic event on the span the
// context carries. Rust's instrumented code emits these as
// `tracing::event!(target: "codex_otel.trace_safe")`, which the tracing layer
// drops when no span is open; TraceEvent keeps that behavior, so an event
// emitted outside a span is not exported.
func (t *SessionTelemetry) EmitTraceSafeEvent(ctx context.Context, eventName string, fields map[string]string) {
	t.TraceEvent(ctx, eventName, fields, nil)
}

// addLogMetadata adds the common fields Rust's log_event! prepends.
func (t *SessionTelemetry) addLogMetadata(fields map[string]string) {
	fields["event.timestamp"] = t.timestamp()
	fields["conversation.id"] = t.Metadata.ConversationID
	fields["app.version"] = t.Metadata.AppVersion
	if t.Metadata.AuthMode != "" {
		fields["auth_mode"] = t.Metadata.AuthMode
	}
	fields["originator"] = t.Metadata.Originator
	if t.Metadata.AccountID != "" {
		fields["user.account_id"] = t.Metadata.AccountID
	}
	if t.Metadata.AccountEmail != "" {
		fields["user.email"] = t.Metadata.AccountEmail
	}
	fields["terminal.type"] = t.Metadata.TerminalType
	fields["model"] = t.Metadata.Model
	fields["slug"] = t.Metadata.Slug
}

// addTraceMetadata adds the common fields Rust's trace_event! prepends. The
// account identity stays on the log record only, like Rust.
func (t *SessionTelemetry) addTraceMetadata(attributes map[string]string) {
	attributes["event.timestamp"] = t.timestamp()
	attributes["conversation.id"] = t.Metadata.ConversationID
	attributes["app.version"] = t.Metadata.AppVersion
	if t.Metadata.AuthMode != "" {
		attributes["auth_mode"] = t.Metadata.AuthMode
	}
	attributes["originator"] = t.Metadata.Originator
	attributes["terminal.type"] = t.Metadata.TerminalType
	attributes["model"] = t.Metadata.Model
	attributes["slug"] = t.Metadata.Slug
}

// timestamp mirrors events::shared::timestamp: RFC 3339 with milliseconds.
func (t *SessionTelemetry) timestamp() string {
	return t.now().UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

func (t *SessionTelemetry) now() time.Time {
	if t != nil && t.Clock != nil {
		return t.Clock()
	}
	return time.Now()
}

// sessionTelemetrySpanKey carries the span whose events a trace-safe record
// lands on.
type sessionTelemetrySpanKey struct{}

// SessionSpan is one open span a session telemetry opened on behalf of an
// instrumented subsystem. A span from a disabled pipeline is inert.
type SessionSpan struct {
	span *Span
}

// StartSpan opens one of the client's spans and returns the context carrying
// it, so trace-safe records emitted while it is open attach to it. The parent
// is the span a caller already owns, or nil for a root span.
func (t *SessionTelemetry) StartSpan(ctx context.Context, parent model.TelemetrySpan, name string, attributes map[string]string) (context.Context, model.TelemetrySpan) {
	var parentSpan *Span
	if concrete, ok := parent.(*SessionSpan); ok && concrete != nil {
		parentSpan = concrete.span
	}
	// Rust's tracing macros parent a span to the ambient one when no explicit
	// parent is given, so a span opened inside another one nests.
	if parentSpan == nil {
		parentSpan = SpanFromContext(ctx)
	}
	var span *Span
	if t != nil && t.Tracer != nil {
		if parentSpan != nil {
			span = t.Tracer.StartSpanWithParent(parentSpan, name, attributes)
		} else {
			span = t.Tracer.StartSpan(name, attributes)
		}
	}
	return WithSpan(ctx, span), &SessionSpan{span: span}
}

// End closes the span.
func (s *SessionSpan) End() {
	if s == nil || s.span == nil {
		return
	}
	s.span.End()
}

// Record sets attributes on the open span.
func (s *SessionSpan) Record(attributes map[string]string) {
	if s == nil || s.span == nil {
		return
	}
	for key, value := range attributes {
		s.span.SetAttribute(key, value)
	}
}

// SetName applies Rust's `otel.name` override.
func (s *SessionSpan) SetName(name string) {
	if s == nil || s.span == nil || strings.TrimSpace(name) == "" {
		return
	}
	s.span.Name = name
}

// TraceContext reports the span's W3C carrier, or false for an inert span.
func (s *SessionSpan) TraceContext() (traceparent string, tracestate string, ok bool) {
	if s == nil || s.span == nil {
		return "", "", false
	}
	return s.span.W3CTraceContext()
}

// WithSpan returns a context carrying the span, so later trace-safe records
// attach to it (Rust's current-span lookup).
func WithSpan(ctx context.Context, span *Span) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if span == nil {
		return ctx
	}
	ctx = context.WithValue(ctx, sessionTelemetrySpanKey{}, span)
	ctx = model.WithTelemetryTraceCarrier(ctx, spanTraceCarrier{span: span})
	return withTracehookSpan(ctx, span)
}

// spanTraceCarrier adapts the telemetry Span's W3C carrier to the narrow
// model interface read by lower-level HTTP transports.
type spanTraceCarrier struct {
	span *Span
}

func (spanTraceCarrier) End()                     {}
func (spanTraceCarrier) Record(map[string]string) {}
func (spanTraceCarrier) SetName(string)           {}
func (c spanTraceCarrier) TraceContext() (string, string, bool) {
	return c.span.W3CTraceContext()
}

// SpanFromContext returns the span carried by ctx, or nil.
func SpanFromContext(ctx context.Context) *Span {
	if ctx == nil {
		return nil
	}
	span, _ := ctx.Value(sessionTelemetrySpanKey{}).(*Span)
	return span
}
