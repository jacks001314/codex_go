package otelinit

// Mirrors Rust #66513's exporter resolution: `"gateway"` signals come only from
// a managed `[gateway]` enrollment, resolve to `{base_url}/{signal}` over binary
// OTLP/HTTP, and carry the shared gateway OAuth delivery.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/config"
	"codex_go/telemetry"
)

const gatewayRequirementsTOML = `
[gateway]
base_url = "https://gateway.example/root"

[gateway.auth]
authorization_url = "https://gateway.example/oauth/authorize"
token_url = "https://gateway.example/oauth/token"
client_id = "codex-client"
`

func writeGatewayRequirements(t *testing.T) *config.ConfigRequirements {
	t.Helper()
	path := filepath.Join(t.TempDir(), "requirements.toml")
	if err := os.WriteFile(path, []byte(gatewayRequirementsTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	requirements, err := config.LoadRequirementsFile(path)
	if err != nil {
		t.Fatalf("LoadRequirementsFile() error = %v", err)
	}
	if requirements == nil || !requirements.GatewayEnrolled() {
		t.Fatalf("requirements = %#v, want the managed gateway enrollment", requirements)
	}
	return requirements
}

func gatewayOTELConfig(t *testing.T) *config.Config {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(config.ConfigPath(home), []byte("[otel]\nexporter = \"gateway\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadWithOptions(home, nil)
	if err != nil {
		t.Fatalf("LoadWithOptions() error = %v", err)
	}
	return cfg
}

func TestGatewayExporterResolvesManagedEnrollmentLikeRust(t *testing.T) {
	requirements := writeGatewayRequirements(t)
	options := Options{Config: &config.Config{Requirements: requirements}, CodexHome: t.TempDir()}

	resolved, err := resolveGatewayExport(options)
	if err != nil {
		t.Fatalf("resolveGatewayExport() error = %v", err)
	}
	if resolved == nil {
		t.Fatal("resolveGatewayExport() = nil, want the enrolled gateway route")
	}
	if resolved.baseURL != "https://gateway.example/root/v1" {
		t.Fatalf("gateway base URL = %q, want the provider base URL", resolved.baseURL)
	}
	if resolved.delivery.Kind != "header" || resolved.delivery.Name != "Authorization" || resolved.delivery.Scheme != "Bearer" {
		t.Fatalf("delivery = %#v, want the default Authorization bearer", resolved.delivery)
	}
	if resolved.session == nil {
		t.Fatal("session = nil, want the shared gateway OAuth session")
	}

	for _, testCase := range []struct {
		signal gatewaySignal
		want   string
	}{
		{gatewayLogs, "https://gateway.example/root/v1/logs"},
		{gatewayTraces, "https://gateway.example/root/v1/traces"},
		{gatewayMetrics, "https://gateway.example/root/v1/metrics"},
	} {
		exporter := resolved.forSignal(testCase.signal)
		if exporter.Kind != telemetry.OtelExporterOtlpHTTP {
			t.Fatalf("%s exporter kind = %q, want OTLP/HTTP", testCase.signal, exporter.Kind)
		}
		if exporter.Protocol != telemetry.OtelHTTPProtocolBinary {
			t.Fatalf("%s exporter protocol = %q, want binary OTLP", testCase.signal, exporter.Protocol)
		}
		if exporter.Endpoint != testCase.want {
			t.Fatalf("%s exporter endpoint = %q, want %q", testCase.signal, exporter.Endpoint, testCase.want)
		}
		if exporter.Gateway == nil || exporter.Gateway.Endpoint != testCase.want {
			t.Fatalf("%s gateway auth = %#v, want the credential bound to its endpoint", testCase.signal, exporter.Gateway)
		}
		if exporter.Gateway.Session == nil {
			t.Fatalf("%s gateway auth has no session", testCase.signal)
		}
	}
}

func TestGatewayExporterRequiresManagedEnrollmentLikeRust(t *testing.T) {
	t.Run("no requirements", func(t *testing.T) {
		if _, err := resolveGatewayExport(Options{}); err == nil || !strings.Contains(err.Error(), "managed [gateway] enrollment") {
			t.Fatalf("resolveGatewayExport() error = %v, want the enrollment requirement", err)
		}
	})
	t.Run("requirements without a gateway", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "requirements.toml")
		if err := os.WriteFile(path, []byte("allowed_model_providers = [\"openai\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		requirements, err := config.LoadRequirementsFile(path)
		if err != nil {
			t.Fatalf("LoadRequirementsFile() error = %v", err)
		}
		options := Options{Config: &config.Config{Requirements: requirements}, CodexHome: t.TempDir()}
		if _, err := resolveGatewayExport(options); err == nil || !strings.Contains(err.Error(), "managed [gateway] enrollment") {
			t.Fatalf("resolveGatewayExport() error = %v, want the enrollment requirement", err)
		}
	})
}

// TestBuildProviderWiresGatewayExporterLikeRust checks the config-to-provider
// path: a resolved `[otel] exporter = "gateway"` needs the enrollment, and with
// one the provider builds.
func TestBuildProviderWiresGatewayExporterLikeRust(t *testing.T) {
	cfg := gatewayOTELConfig(t)
	if got := cfg.Otel().Exporter.Kind; got != config.OtelExporterKindGateway {
		t.Fatalf("resolved exporter kind = %q, want gateway", got)
	}
	if _, err := BuildProvider(Options{Config: cfg, ServiceName: "codex-app-server"}); err == nil ||
		!strings.Contains(err.Error(), "managed [gateway] enrollment") {
		t.Fatalf("BuildProvider() error = %v, want the enrollment requirement", err)
	}

	enrolled := gatewayOTELConfig(t)
	enrolled.Requirements = writeGatewayRequirements(t)
	provider, err := BuildProvider(Options{Config: enrolled, ServiceName: "codex-app-server", CodexHome: t.TempDir()})
	if err != nil {
		t.Fatalf("BuildProvider() error = %v", err)
	}
	if provider == nil {
		t.Fatal("BuildProvider() = nil, want the gateway log pipeline")
	}
}
