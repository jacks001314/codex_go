// Package otelinit mirrors codex-rs/core/src/otel_init.rs: it maps the resolved
// Codex config onto codex-otel settings and builds the OTEL provider.
//
// Go builds the metrics, logging, and tracing pipelines. The provider build
// never fails for an unsupported transport; the telemetry package reports it
// and stays disabled.
package otelinit

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"codex_go/config"
	"codex_go/network"
	"codex_go/telemetry"
)

// Options configures BuildProvider.
type Options struct {
	// Config is the effective config whose `otel` table is resolved. A nil
	// config uses the OTEL defaults.
	Config *config.Config
	// ServiceName is the OTEL resource service name (Rust's
	// `service_name_override`), for example "codex-app-server".
	ServiceName string
	// ServiceVersion is the OTEL resource service version.
	ServiceVersion string
	// DefaultAnalyticsEnabled is the analytics default used when the config does
	// not set `analytics.enabled`; metrics export requires analytics.
	DefaultAnalyticsEnabled bool
	// NetworkPolicy is the host's published application policy. The OTLP HTTP
	// export clients enforce it per request and redirect, so a managed policy
	// makes the exports cancellable and a restricting one admits only its
	// allowed collectors; raw transports stay guarded (Rust #65070).
	NetworkPolicy network.NetworkPolicy
	// SkipGlobalMetricsInstall keeps a short-lived provider from replacing the
	// process-global metrics client. Rust's TUI daemon telemetry uses the
	// app-server-client builder for the same reason.
	SkipGlobalMetricsInstall bool
	// CodexHome is the working directory of the OTel headers helper (Rust runs
	// it from CODEX_HOME). An empty value resolves CODEX_HOME or ~/.codex.
	CodexHome string
}

// BuildProvider mirrors otel_init::build_provider: resolve the effective
// `otel` settings, disable the built-in metrics exporter unless analytics is
// enabled (explicit OTLP collectors and the log exporter are not gated), and
// build the provider from the mapped settings.
func BuildProvider(options Options) (*telemetry.OtelProvider, error) {
	resolved := config.DefaultOtelConfig()
	analyticsEnabled := options.DefaultAnalyticsEnabled
	if options.Config != nil {
		resolved = options.Config.Otel()
		analyticsEnabled = options.Config.AnalyticsEnabled(options.DefaultAnalyticsEnabled)
	}
	// Rust #53859: analytics consent controls the built-in exporter, not
	// explicit OTLP collectors. A Statsig metrics exporter is inert without
	// consent, while an explicitly configured OTLP endpoint keeps exporting.
	metricsExporter := resolved.MetricsExporter
	if metricsExporter.Kind == config.OtelExporterKindStatsig && !analyticsEnabled {
		metricsExporter = config.OtelExporterKind{Kind: config.OtelExporterKindNone}
	}
	// Rust #65070: an OTLP HTTP collector may itself be an allowed destination,
	// and its client checks the policy on every request and redirect. Raw
	// transports carry the SDK guard instead, so they stay configured and fail
	// each export. A restricting config without a published policy handle has
	// nothing to guard against, so those transports stay disabled.
	if options.Config != nil && options.Config.RestrictsApplicationTraffic() && !options.NetworkPolicy.IsScoped() {
		resolved.Exporter = disableOTLPRawExporter(resolved.Exporter)
		resolved.TraceExporter = disableOTLPRawExporter(resolved.TraceExporter)
		metricsExporter = disableOTLPRawExporter(metricsExporter)
	}
	runtimeMetrics := false
	if options.Config != nil {
		runtimeMetrics = options.Config.FeatureSettings()["runtime_metrics"]
	}
	gateway, err := resolveGatewayForSignals(options, resolved.Exporter, resolved.TraceExporter, metricsExporter)
	if err != nil {
		return nil, err
	}
	logExporter, err := otelExporter(resolved.Exporter, gateway, gatewayLogs)
	if err != nil {
		return nil, err
	}
	traceExporter, err := otelExporter(resolved.TraceExporter, gateway, gatewayTraces)
	if err != nil {
		return nil, err
	}
	metricsOTLPExporter, err := otelExporter(metricsExporter, gateway, gatewayMetrics)
	if err != nil {
		return nil, err
	}
	provider, err := telemetry.NewOtelProvider(telemetry.OtelSettings{
		HeadersHelper:      otelHeadersHelperConfig(resolved, options, managedOtelRequirements(options)),
		Environment:        resolved.Environment,
		ServiceName:        options.ServiceName,
		ServiceVersion:     options.ServiceVersion,
		Exporter:           logExporter,
		TraceExporter:      traceExporter,
		MetricsExporter:    metricsOTLPExporter,
		RuntimeMetrics:     runtimeMetrics,
		SpanAttributes:     resolved.SpanAttributes,
		ResourceAttributes: resolved.ResourceAttributes,
		Tracestate:         resolved.Tracestate,
		NetworkPolicy:      options.NetworkPolicy,
	})
	if err != nil {
		return nil, err
	}
	// Rust OtelProvider::try_new installs the built metrics client as the
	// process-global client, which library code such as the model catalog
	// manager uses for its global timers.
	if !options.SkipGlobalMetricsInstall {
		if provider != nil && provider.Metrics() != nil {
			telemetry.InstallGlobalMetrics(provider.Metrics())
		} else {
			telemetry.InstallGlobalMetrics(nil)
		}
	}
	// Rust's MCP catalog telemetry reports its per-server trace event through the
	// process-global tracing subscriber. Go installs the adapter at this same
	// host boundary, so codex_go/mcp keeps measuring without importing the
	// telemetry pipeline. A short-lived provider (SkipGlobalMetricsInstall) does
	// not replace the process-global sink, matching how it leaves the global
	// metrics client alone.
	if !options.SkipGlobalMetricsInstall {
		InstallBindingCatalogTelemetry(provider)
	}
	return provider, nil
}

// otelExporter maps a resolved config exporter kind onto codex-otel's
// OtelExporter (otel_init's `to_otel_exporter`). The gateway kind resolves the
// managed [gateway] enrollment into that signal's endpoint and OAuth session.
func otelExporter(kind config.OtelExporterKind, gateway *gatewayExport, signal gatewaySignal) (telemetry.OtelExporter, error) {
	switch kind.Kind {
	case config.OtelExporterKindStatsig:
		return telemetry.OtelExporter{Kind: telemetry.OtelExporterStatsig}, nil
	case config.OtelExporterKindGateway:
		if gateway == nil {
			return telemetry.OtelExporter{Kind: telemetry.OtelExporterNone}, nil
		}
		return gateway.forSignal(signal), nil
	case config.OtelExporterKindOtlpHTTP:
		return telemetry.OtelExporter{
			Kind:     telemetry.OtelExporterOtlpHTTP,
			Endpoint: kind.Endpoint,
			Headers:  cloneHeaders(kind.Headers),
			Protocol: kind.Protocol,
			TLS:      otelTLSConfig(kind.TLS),
		}, nil
	case config.OtelExporterKindOtlpGRPC:
		return telemetry.OtelExporter{
			Kind:     telemetry.OtelExporterOtlpGRPC,
			Endpoint: kind.Endpoint,
			Headers:  cloneHeaders(kind.Headers),
			TLS:      otelTLSConfig(kind.TLS),
		}, nil
	default:
		return telemetry.OtelExporter{Kind: telemetry.OtelExporterNone}, nil
	}
}

// disableOTLPRawExporter drops one resolved exporter whose transport cannot
// enforce the application policy per request when no published policy exists to
// guard it (Rust #65070). OTLP HTTP exporters always stay enabled and reject
// requests to destinations the policy denies.
func disableOTLPRawExporter(kind config.OtelExporterKind) config.OtelExporterKind {
	if kind.Kind != config.OtelExporterKindOtlpGRPC {
		return kind
	}
	return config.OtelExporterKind{Kind: config.OtelExporterKindNone}
}

// otelHeadersHelperConfig maps `otel.headers_helper` and its refresh cadence
// onto the shared helper the explicit OTLP HTTP exporters use (Rust #61028).
// A user command runs from CODEX_HOME; a managed command must be executed from
// its own installation directory and only serves the exporters its
// requirements layer bound it to (Rust #62110).
func otelHeadersHelperConfig(resolved config.OtelConfig, options Options, managed *config.OtelRequirements) *telemetry.OTelHeadersHelperConfig {
	command := strings.TrimSpace(resolved.HeadersHelper)
	if command == "" {
		return nil
	}
	interval := telemetry.DefaultOTelHeadersHelperRefreshInterval
	if resolved.HeadersHelperRefreshIntervalMS > 0 {
		interval = time.Duration(resolved.HeadersHelperRefreshIntervalMS) * time.Millisecond
	}
	targets := config.OtelHeadersHelperTargets{Logs: true, Traces: true, Metrics: true}
	if managed != nil {
		targets = managed.HeadersHelperTargets()
	}
	return &telemetry.OTelHeadersHelperConfig{
		Command:         command,
		CWD:             otelCodexHome(options.CodexHome),
		RefreshInterval: interval,
		Policy:          options.NetworkPolicy,
		Managed:         managed.ManagedHeadersHelper(),
		ApplyToLogs:     targets.Logs,
		ApplyToTraces:   targets.Traces,
		ApplyToMetrics:  targets.Metrics,
	}
}

// managedOtelRequirements returns the OTEL policy layer, which decides whether
// the configured helper is managed and which signals it may serve.
func managedOtelRequirements(options Options) *config.OtelRequirements {
	if options.Config == nil || options.Config.Requirements == nil {
		return nil
	}
	return options.Config.Requirements.Otel
}

// otelCodexHome resolves the helper's working directory.
func otelCodexHome(configured string) string {
	if home := strings.TrimSpace(configured); home != "" {
		return home
	}
	if home := strings.TrimSpace(os.Getenv("CODEX_HOME")); home != "" {
		return home
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".codex")
}

func otelTLSConfig(tlsConfig *config.OtelTLSConfig) *telemetry.OTLPHTTPTLSConfig {
	if tlsConfig == nil {
		return nil
	}
	return &telemetry.OTLPHTTPTLSConfig{
		CACertificate:     tlsConfig.CACertificate,
		ClientCertificate: tlsConfig.ClientCertificate,
		ClientPrivateKey:  tlsConfig.ClientPrivateKey,
	}
}

func cloneHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(headers))
	for key, value := range headers {
		cloned[key] = value
	}
	return cloned
}
