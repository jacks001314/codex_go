package otelinit

// Resolves `[otel]` `"gateway"` signals onto the managed inference gateway.
//
// Rust parity: codex-rs/core/src/otel_init.rs GatewayExporter / resolve_gateway
// (#66513). Only a managed `[gateway]` enrollment supplies the base URL and the
// OAuth grant, and the selected inference provider may be a different approved
// route.

import (
	"errors"
	"strings"

	"codex_go/config"
	"codex_go/model"
	"codex_go/telemetry"
)

// gatewaySignal is the OTLP signal path appended to the gateway base URL.
type gatewaySignal string

const (
	gatewayLogs    gatewaySignal = "logs"
	gatewayTraces  gatewaySignal = "traces"
	gatewayMetrics gatewaySignal = "metrics"
)

// gatewayExport is a resolved managed gateway route for OTEL exports.
type gatewayExport struct {
	baseURL  string
	delivery model.GatewayOAuthDelivery
	session  model.GatewayOAuthSession
}

// resolveGatewayExport mirrors otel_init::resolve_gateway. A nil result with a
// nil error means the managed OAuth configuration has not been discovered yet,
// so the signal stays off instead of falling back to another exporter.
func resolveGatewayExport(options Options) (*gatewayExport, error) {
	if options.Config == nil {
		return nil, errors.New("OTLP gateway export requires a managed [gateway] enrollment")
	}
	requirements := options.Config.Requirements
	definition := requirements.GatewayProviderDefinition()
	if definition == nil {
		return nil, errors.New("OTLP gateway export requires a managed [gateway] enrollment")
	}
	provider, err := model.ProviderInfoFromConfig(definition)
	if err != nil {
		return nil, err
	}
	baseURL := strings.TrimSpace(provider.BaseURL)
	if baseURL == "" {
		return nil, errors.New("OTLP gateway export requires a provider base URL")
	}
	if provider.GatewayOAuth == nil {
		// The app server can start with local requirements alone so an operator
		// can sign in or repair a failed discovery; a reload supplies the
		// enrolled OAuth configuration and rebuilds these exporters.
		return nil, nil
	}
	settings := provider.GatewayOAuth.GatewayOAuthGatewaySSO()
	if settings == nil {
		return nil, errors.New("OTLP gateway export requires gateway OAuth")
	}
	delivery := settings.Delivery.Effective()
	if delivery.Kind != "header" {
		return nil, errors.New("OTLP gateway export requires OAuth header delivery")
	}
	session, err := model.SharedGatewayOAuthSession(settings, otelCodexHome(options.CodexHome))
	if err != nil {
		return nil, err
	}
	if session == nil {
		return nil, errors.New("OTLP gateway export requires gateway OAuth")
	}
	return &gatewayExport{baseURL: strings.TrimRight(baseURL, "/"), delivery: delivery, session: session}, nil
}

// forSignal builds that signal's exporter: binary OTLP/HTTP to
// `{base_url}/{signal}` with the shared gateway credential.
func (g *gatewayExport) forSignal(signal gatewaySignal) telemetry.OtelExporter {
	endpoint := g.baseURL + "/" + string(signal)
	return telemetry.OtelExporter{
		Kind:     telemetry.OtelExporterOtlpHTTP,
		Endpoint: endpoint,
		Protocol: telemetry.OtelHTTPProtocolBinary,
		Gateway: &telemetry.GatewayAuth{
			Endpoint: endpoint,
			Delivery: g.delivery,
			Session:  g.session,
		},
	}
}

// resolveGatewayForSignals resolves the managed gateway once, and only when at
// least one signal selects it (Rust's OnceCell in build_provider).
func resolveGatewayForSignals(options Options, kinds ...config.OtelExporterKind) (*gatewayExport, error) {
	for _, kind := range kinds {
		if kind.Kind == config.OtelExporterKindGateway {
			return resolveGatewayExport(options)
		}
	}
	return nil, nil
}
