package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"

	"codex_go/network"
)

// Rust parity: codex-rs/otel/src/config.rs (OtelExporter / OtelSettings /
// resolve_exporter) and provider.rs::OtelProvider::try_new. Go builds the
// metrics, logging, and tracing pipelines; span producers are the remaining
// piece (Rust instruments its core with tracing spans).

// Otel exporter kind tags, mirroring codex-otel's OtelExporter variants.
const (
	OtelExporterNone     = "none"
	OtelExporterStatsig  = "statsig"
	OtelExporterOtlpHTTP = "otlp-http"
	OtelExporterOtlpGRPC = "otlp-grpc"
)

// OTLP HTTP protocol tags, mirroring codex-otel's OtelHttpProtocol.
const (
	OtelHTTPProtocolBinary = "binary"
	OtelHTTPProtocolJSON   = "json"
)

// OtelExporter mirrors codex-otel's resolved OtelExporter.
type OtelExporter struct {
	Kind     string
	Endpoint string
	Headers  map[string]string
	Protocol string
	TLS      *OTLPHTTPTLSConfig
	// Gateway binds an OTLP/HTTP exporter to one managed gateway signal endpoint
	// and supplies its saved OAuth credential (Rust #66513).
	Gateway *GatewayAuth
}

// ResolveOtelExporter mirrors codex-otel's resolve_exporter: the built-in
// Statsig route resolves to its OTLP/HTTP JSON endpoint and API key, and only
// when the build opts into it (Rust's `cfg!(debug_assertions)` guard). Every
// other exporter is returned unchanged.
func ResolveOtelExporter(exporter OtelExporter) OtelExporter {
	if exporter.Kind != OtelExporterStatsig {
		return exporter
	}
	if !statsigMetricsRouteEnabled() {
		return OtelExporter{Kind: OtelExporterNone}
	}
	return OtelExporter{
		Kind:     OtelExporterOtlpHTTP,
		Endpoint: StatsigMetricsEndpoint,
		Headers:  map[string]string{StatsigMetricsAPIKeyHeader: StatsigMetricsAPIKey},
		Protocol: OtelHTTPProtocolJSON,
	}
}

// OtelSettings mirrors codex-otel's OtelSettings. Tracestate and span
// attributes are the sanitized config values; the tracing/log paths that would
// consume them are not implemented in Go.
type OtelSettings struct {
	Environment        string
	ServiceName        string
	ServiceVersion     string
	Exporter           OtelExporter
	TraceExporter      OtelExporter
	MetricsExporter    OtelExporter
	RuntimeMetrics     bool
	SpanAttributes     map[string]string
	ResourceAttributes map[string]string
	Tracestate         map[string]map[string]string
	// NetworkPolicy is the application policy the OTLP HTTP export clients
	// enforce (Rust #47408 makes managed HTTP exports cancellable).
	NetworkPolicy network.NetworkPolicy
	// HeadersHelper refreshes collector credentials for the explicit OTLP HTTP
	// exporters (Rust #61028). Nil keeps the static headers.
	HeadersHelper *OTelHeadersHelperConfig

	headersHelper *otelHeadersHelper
}

// OtelProvider mirrors codex-otel's OtelProvider for the metrics, logging, and
// tracing pipelines.
type OtelProvider struct {
	metrics       *MetricsClient
	logs          *LogsClient
	traces        *TracesClient
	headersHelper *otelHeadersHelper
	shutdownOnce  sync.Once
}

// otelProviderSignals selects the pipelines a provider constructor may build
// (Rust #62854's const exporter selection). A specialized constructor reaches
// only its own signal's builders and rejects every other configured one.
type otelProviderSignals struct {
	logs      bool
	traces    bool
	metrics   bool
	allowGRPC bool
}

// NewOtelProvider mirrors OtelProvider::try_new. It returns a nil provider
// without error when no supported exporter is enabled, which is what Rust does
// when every exporter is disabled.
func NewOtelProvider(settings OtelSettings) (*OtelProvider, error) {
	return newOtelProviderWithSignals(settings, otelProviderSignals{logs: true, traces: true, metrics: true, allowGRPC: true})
}

// NewHTTPTracesOtelProvider mirrors OtelProvider::try_new_http_traces: it
// builds only the trace pipeline and rejects log or metric exporters and any
// gRPC trace transport.
func NewHTTPTracesOtelProvider(settings OtelSettings) (*OtelProvider, error) {
	return newOtelProviderWithSignals(settings, otelProviderSignals{traces: true})
}

// NewHTTPMetricsOtelProvider mirrors OtelProvider::try_new_http_metrics: it
// builds only the metrics pipeline, accepts the built-in Statsig route, and
// rejects log or trace exporters and any gRPC metric transport.
func NewHTTPMetricsOtelProvider(settings OtelSettings) (*OtelProvider, error) {
	return newOtelProviderWithSignals(settings, otelProviderSignals{metrics: true})
}

// otelExporterConfigured reports whether a settings slot names an exporter.
func otelExporterConfigured(exporter OtelExporter) bool {
	return exporter.Kind != "" && exporter.Kind != OtelExporterNone
}

// validateOtelProviderSignals rejects a configuration a specialized provider
// cannot honor before any process-global OTEL state is installed.
func validateOtelProviderSignals(settings OtelSettings, allowed otelProviderSignals) error {
	if (!allowed.logs && otelExporterConfigured(settings.Exporter)) ||
		(!allowed.traces && otelExporterConfigured(settings.TraceExporter)) ||
		(!allowed.metrics && otelExporterConfigured(settings.MetricsExporter)) {
		return errors.New("configured exporter is not supported by this provider")
	}
	if !allowed.allowGRPC {
		if allowed.traces && settings.TraceExporter.Kind == OtelExporterOtlpGRPC {
			return errors.New("this provider requires OTLP/HTTP for traces")
		}
		if allowed.metrics && settings.MetricsExporter.Kind == OtelExporterOtlpGRPC {
			return errors.New("this provider requires OTLP/HTTP for metrics")
		}
	}
	return nil
}

func newOtelProviderWithSignals(settings OtelSettings, allowed otelProviderSignals) (*OtelProvider, error) {
	if err := validateOtelProviderSignals(settings, allowed); err != nil {
		return nil, err
	}
	if _, emptyKey := settings.ResourceAttributes[""]; emptyKey {
		return nil, errors.New("configured resource attribute key must not be empty")
	}
	// Every OTLP HTTP export client built below enforces this generation.
	setOTLPExportPolicy(settings.NetworkPolicy)
	// Rust resolves the settings, validates the trace metadata before any
	// process-global OTEL state is installed, and only then builds the
	// pipelines (provider.rs::try_new).
	metricsExporter := ResolveOtelExporter(settings.MetricsExporter)
	logsExporter := ResolveOtelExporter(settings.Exporter)
	traceExporter := ResolveOtelExporter(settings.TraceExporter)
	headersHelper, err := startOTelHeadersHelper(settings.HeadersHelper)
	if err != nil {
		return nil, err
	}
	settings.headersHelper = headersHelper
	if metricsExporter.Kind == OtelExporterNone && logsExporter.Kind == OtelExporterNone &&
		traceExporter.Kind == OtelExporterNone {
		headersHelper.Close()
		// Tracestate propagation is process-global; clear it when these settings
		// do not install an active provider.
		if err := SetTracestateEntries(nil); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if traceExporter.Kind != OtelExporterNone {
		if err := ValidateSpanAttributes(settings.SpanAttributes); err != nil {
			return nil, err
		}
	}
	if err := ValidateTracestateEntries(settings.Tracestate); err != nil {
		return nil, err
	}

	var metrics *MetricsClient
	if allowed.metrics && metricsExporter.Kind != OtelExporterNone {
		if options, ok := metricsClientOptions(settings, metricsExporter); ok {
			// Rust #53859: analytics consent gates only the built-in exporter.
			// ResolveOtelExporter already mapped Statsig onto its OTLP endpoint,
			// so the original settings kind records whether consent applies.
			options.RequiresAnalyticsConsent = settings.MetricsExporter.Kind == OtelExporterStatsig
			if client := NewMetricsClient(options); client.Enabled() {
				metrics = client
			}
		}
	}
	// Rust's log pipeline uses the general `exporter` setting
	// (provider.rs::try_new -> build_logger(&settings.exporter)).
	var logs *LogsClient
	if allowed.logs && logsExporter.Kind != OtelExporterNone {
		if options, ok := logsClientOptions(settings, logsExporter); ok {
			if client := NewLogsClient(options); client.Enabled() {
				logs = client
			}
		}
	}
	// Rust's trace pipeline uses the dedicated `trace_exporter` setting and
	// applies the configured span attributes to every exported span.
	var traces *TracesClient
	if allowed.traces && traceExporter.Kind != OtelExporterNone {
		if options, ok := tracesClientOptions(settings, traceExporter); ok {
			if client := NewTracesClient(options); client.Enabled() {
				traces = client
			}
		}
	}
	if metrics == nil && logs == nil && traces == nil {
		return nil, nil
	}
	// The configured tracestate travels with every propagated trace context.
	if err := SetTracestateEntries(settings.Tracestate); err != nil {
		return nil, err
	}
	if metrics == nil && logs == nil && traces == nil {
		headersHelper.Close()
	}
	return &OtelProvider{metrics: metrics, logs: logs, traces: traces, headersHelper: headersHelper}, nil
}

// ValidateSpanAttributes mirrors codex-otel's validate_span_attributes: the
// configured per-span attributes must carry a key.
func ValidateSpanAttributes(attributes map[string]string) error {
	for key := range attributes {
		if key == "" {
			return errors.New("configured span attribute key must not be empty")
		}
	}
	return nil
}

// helperForExport returns the shared collector-credential helper only for a
// signal the requirements layer authorizes (Rust #62110). An unauthorized
// signal keeps its static headers instead of inheriting managed credentials.
func (s OtelSettings) helperForExport(apply bool) *otelHeadersHelper {
	if !apply {
		return nil
	}
	return s.headersHelper
}

// tracesClientOptions maps the resolved trace exporter onto the traces client,
// the way metricsClientOptions does for metrics.
func tracesClientOptions(settings OtelSettings, exporter OtelExporter) (TracesClientOptions, bool) {
	common := TracesClientOptions{
		Gateway:            exporter.Gateway,
		Environment:        settings.Environment,
		ServiceName:        settings.ServiceName,
		ServiceVersion:     settings.ServiceVersion,
		Endpoint:           exporter.Endpoint,
		Headers:            exporter.Headers,
		TLS:                exporter.TLS,
		SpanAttributes:     settings.SpanAttributes,
		ResourceAttributes: explicitOtelResourceAttributes(settings.ResourceAttributes, settings.TraceExporter),
		HeaderHelper:       settings.helperForExport(settings.HeadersHelper.appliesToTraces()),
	}
	switch exporter.Kind {
	case OtelExporterOtlpHTTP:
		switch exporter.Protocol {
		case "", OtelHTTPProtocolJSON, OtelHTTPProtocolBinary:
		default:
			slog.Warn("OTLP HTTP traces protocol is not supported", "protocol", exporter.Protocol)
			return TracesClientOptions{}, false
		}
		common.Protocol = exporter.Protocol
		common.Transport = TracesTransportHTTP
		return common, true
	case OtelExporterOtlpGRPC:
		common.Transport = TracesTransportGRPC
		return common, true
	default:
		return TracesClientOptions{}, false
	}
}

// logsClientOptions maps the resolved log exporter onto the log client, the way
// metricsClientOptions does for metrics.
func logsClientOptions(settings OtelSettings, exporter OtelExporter) (LogsClientOptions, bool) {
	common := LogsClientOptions{
		ResourceAttributes: explicitOtelResourceAttributes(settings.ResourceAttributes, settings.Exporter),
		Gateway:            exporter.Gateway,
		Environment:        settings.Environment,
		ServiceName:        settings.ServiceName,
		ServiceVersion:     settings.ServiceVersion,
		Endpoint:           exporter.Endpoint,
		Headers:            exporter.Headers,
		TLS:                exporter.TLS,
		HeaderHelper:       settings.helperForExport(settings.HeadersHelper.appliesToLogs()),
	}
	switch exporter.Kind {
	case OtelExporterOtlpHTTP:
		switch exporter.Protocol {
		case "", OtelHTTPProtocolJSON, OtelHTTPProtocolBinary:
		default:
			slog.Warn("OTLP HTTP logs protocol is not supported", "protocol", exporter.Protocol)
			return LogsClientOptions{}, false
		}
		common.Protocol = exporter.Protocol
		common.Transport = LogsTransportHTTP
		return common, true
	case OtelExporterOtlpGRPC:
		common.Transport = LogsTransportGRPC
		return common, true
	default:
		return LogsClientOptions{}, false
	}
}

// metricsClientOptions maps the resolved metrics exporter onto the client.
func metricsClientOptions(settings OtelSettings, exporter OtelExporter) (MetricsClientOptions, bool) {
	common := MetricsClientOptions{
		ResourceAttributes: explicitOtelResourceAttributes(settings.ResourceAttributes, settings.MetricsExporter),
		Gateway:            exporter.Gateway,
		Environment:        settings.Environment,
		ServiceName:        settings.ServiceName,
		ServiceVersion:     settings.ServiceVersion,
		Endpoint:           exporter.Endpoint,
		Headers:            exporter.Headers,
		TLS:                exporter.TLS,
		HeaderHelper:       settings.helperForExport(settings.HeadersHelper.appliesToMetrics()),
	}
	switch exporter.Kind {
	case OtelExporterOtlpHTTP:
		switch exporter.Protocol {
		case "", OtelHTTPProtocolJSON, OtelHTTPProtocolBinary:
		default:
			slog.Warn("OTLP HTTP metrics protocol is not supported", "protocol", exporter.Protocol)
			return MetricsClientOptions{}, false
		}
		common.Protocol = exporter.Protocol
		common.Transport = MetricsTransportHTTP
		return common, true
	case OtelExporterOtlpGRPC:
		common.Transport = MetricsTransportGRPC
		return common, true
	default:
		return MetricsClientOptions{}, false
	}
}

func explicitOtelResourceAttributes(attributes map[string]string, exporter OtelExporter) map[string]string {
	if exporter.Kind == OtelExporterOtlpHTTP || exporter.Kind == OtelExporterOtlpGRPC {
		return attributes
	}
	return nil
}

func customOtelResourceAttributes(attributes map[string]string) []MetricTagValue {
	keys := make([]string, 0, len(attributes))
	for key := range attributes {
		switch key {
		case "", "service.name", "service.version", "env", "host.name":
		default:
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	filtered := make([]MetricTagValue, 0, len(keys))
	for _, key := range keys {
		filtered = append(filtered, MetricTagValue{Key: key, Value: attributes[key]})
	}
	return filtered
}

// Metrics returns the provider's metrics client, or nil when metrics are
// disabled.
func (p *OtelProvider) Metrics() *MetricsClient {
	if p == nil {
		return nil
	}
	return p.metrics
}

// Tracer returns the provider's tracer, or nil when the tracing pipeline is
// disabled.
func (p *OtelProvider) Tracer() *Tracer {
	if p == nil {
		return nil
	}
	return p.traces.Tracer()
}

// Traces returns the provider's traces client, or nil when tracing is disabled.
func (p *OtelProvider) Traces() *TracesClient {
	if p == nil {
		return nil
	}
	return p.traces
}

// Logs returns the provider's log client, or nil when the logging pipeline is
// disabled.
func (p *OtelProvider) Logs() *LogsClient {
	if p == nil {
		return nil
	}
	return p.logs
}

// LogsHandler returns a slog handler that forwards exported records to the
// provider's log client, wrapping next, or nil when the logging pipeline is
// disabled (Rust installs its log layer only for an enabled provider).
func (p *OtelProvider) LogsHandler(next slog.Handler) *LogsSlogHandler {
	if p == nil || p.logs == nil || !p.logs.Enabled() {
		return nil
	}
	return NewLogsSlogHandler(p.logs, next)
}

// Shutdown flushes and stops the exporters at most once.
func (p *OtelProvider) Shutdown(ctx context.Context) error {
	if p == nil {
		return nil
	}
	var err error
	p.shutdownOnce.Do(func() {
		// Rust shuts the tracer provider down first, then metrics, then the
		// logger (provider.rs::shutdown).
		if tracesErr := p.traces.Shutdown(ctx); tracesErr != nil {
			err = tracesErr
		}
		if metricsErr := p.metrics.Shutdown(ctx); metricsErr != nil && err == nil {
			err = metricsErr
		}
		if logsErr := p.logs.Shutdown(ctx); logsErr != nil && err == nil {
			err = logsErr
		}
		p.headersHelper.Close()
	})
	return err
}

// processStartRecorded mirrors process.rs's PROCESS_START_RECORDED.
var processStartRecorded atomic.Bool

// resetProcessStartLatch restores the process-start latch between tests.
func resetProcessStartLatch() {
	processStartRecorded.Store(false)
}

// RecordProcessStartOnce mirrors codex-otel's record_process_start_once: record
// the process-start counter at most once per process, tagged with the bounded
// originator.
func RecordProcessStartOnce(metrics *MetricsClient, originator string) bool {
	if metrics == nil || !metrics.Enabled() {
		return false
	}
	if !processStartRecorded.CompareAndSwap(false, true) {
		return false
	}
	metrics.Counter(ProcessStartMetric, 1, map[string]string{
		OriginatorTag: BoundedOriginatorTagValue(originator),
	})
	return true
}
