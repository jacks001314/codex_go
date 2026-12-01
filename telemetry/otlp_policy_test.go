package telemetry

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"codex_go/network"
)

// Rust parity (#47408): the OTLP HTTP export client carries the application
// network policy, so a managed restriction denies an export destination before
// connecting and revocation cancels further exports.
func TestBuildOTLPHTTPClientEnforcesApplicationPolicyLikeRust(t *testing.T) {
	defer setOTLPExportPolicy(network.UnmanagedNetworkPolicy())

	allowed, err := url.Parse("https://allowed.example/v1/metrics")
	if err != nil {
		t.Fatal(err)
	}
	denied, err := url.Parse("https://denied.example/v1/metrics")
	if err != nil {
		t.Fatal(err)
	}

	setOTLPExportPolicy(network.UnmanagedNetworkPolicy().RestrictToEndpoints([]*url.URL{allowed}))
	scoped, _, err := buildOTLPHTTPClient(nil, time.Second)
	if err != nil {
		t.Fatalf("buildOTLPHTTPClient() error = %v", err)
	}
	if _, err := scoped.Do(&http.Request{URL: denied}); !errors.Is(err, network.ErrNetworkPolicyDestination) {
		t.Fatalf("denied OTLP export error = %v, want a destination denial", err)
	}

	// Revocation cancels managed exports. Invalidation also rotates the account
	// generation, so the captured handle reports the revocation (Rust #65070).
	controller := network.NewNetworkPolicyController()
	policy := controller.Policy()
	controller.Publish(policy.Revision(), network.UnrestrictedDestinationPolicy())
	setOTLPExportPolicy(policy)
	managed, _, err := buildOTLPHTTPClient(nil, time.Second)
	if err != nil {
		t.Fatalf("buildOTLPHTTPClient(managed) error = %v", err)
	}
	controller.Policy().Invalidate()
	if _, err := managed.Do(&http.Request{URL: allowed}); !errors.Is(err, network.ErrNetworkPolicyRevoked) {
		t.Fatalf("revoked OTLP export error = %v, want the policy denial", err)
	}

	// An unscoped policy leaves the export client untouched.
	setOTLPExportPolicy(network.UnmanagedNetworkPolicy())
	plain, _, err := buildOTLPHTTPClient(nil, time.Second)
	if err != nil {
		t.Fatalf("buildOTLPHTTPClient(plain) error = %v", err)
	}
	client, ok := plain.(*http.Client)
	if !ok {
		t.Fatalf("plain export client = %#v", plain)
	}
	if _, wrapped := client.Transport.(*network.PolicyRoundTripper); wrapped {
		t.Fatal("an unscoped policy wrapped the OTLP export client")
	}
}

// TestBuildOTLPHTTPClientRevokesStaleExporterLikeRust mirrors Rust #65070: an
// exporter created under one account must not export after an account switch
// republishes a policy that allows the same collector.
func TestBuildOTLPHTTPClientRevokesStaleExporterLikeRust(t *testing.T) {
	defer setOTLPExportPolicy(network.UnmanagedNetworkPolicy())

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	collector, err := url.Parse(server.URL + "/v1/metrics")
	if err != nil {
		t.Fatal(err)
	}
	controller := network.NewNetworkPolicyController()
	policy := controller.Policy()
	if !controller.Publish(policy.Revision(), network.UnrestrictedDestinationPolicy()) {
		t.Fatal("the initial policy was not published")
	}
	setOTLPExportPolicy(policy)
	stale, _, err := buildOTLPHTTPClient(nil, time.Second)
	if err != nil {
		t.Fatalf("buildOTLPHTTPClient(stale) error = %v", err)
	}

	// An account switch revokes the old generation, and the new account allows
	// the same collector. Only the account binding keeps the old exporter out.
	policy.Invalidate()
	if !controller.Publish(policy.Revision(), network.UnrestrictedDestinationPolicy()) {
		t.Fatal("the switched account policy was not published")
	}
	if _, err := stale.Do(&http.Request{URL: collector}); !errors.Is(err, network.ErrNetworkPolicyRevoked) {
		t.Fatalf("stale OTLP export error = %v, want a revocation denial", err)
	}

	fresh, _, err := buildOTLPHTTPClient(nil, time.Second)
	if err != nil {
		t.Fatalf("buildOTLPHTTPClient(fresh) error = %v", err)
	}
	if _, err := fresh.Do(&http.Request{URL: collector}); err != nil {
		t.Fatalf("fresh OTLP export error = %v, want the current account admitted", err)
	}
}

// TestBuildOTLPHTTPClientFailsClosedBeforePolicyReadyLikeRust mirrors Rust
// #65070: an exporter built before the first publication denies its export.
func TestBuildOTLPHTTPClientFailsClosedBeforePolicyReadyLikeRust(t *testing.T) {
	defer setOTLPExportPolicy(network.UnmanagedNetworkPolicy())

	controller := network.NewNetworkPolicyController()
	setOTLPExportPolicy(controller.Policy())
	client, _, err := buildOTLPHTTPClient(nil, time.Second)
	if err != nil {
		t.Fatalf("buildOTLPHTTPClient() error = %v", err)
	}
	target, err := url.Parse("https://collector.example/v1/metrics")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(&http.Request{URL: target}); !errors.Is(err, network.ErrNetworkPolicyUnavailable) {
		t.Fatalf("unready OTLP export error = %v, want the policy-unavailable denial", err)
	}
}

// TestBuildOTLPHTTPClientChecksRedirectDestinationsLikeRust mirrors Rust
// #65070: every redirect hop is authorized, not just the original endpoint.
func TestBuildOTLPHTTPClientChecksRedirectDestinationsLikeRust(t *testing.T) {
	defer setOTLPExportPolicy(network.UnmanagedNetworkPolicy())

	var redirectTarget string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, redirectTarget, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	redirectTarget = "https://denied.example/v1/metrics"

	endpoint, err := url.Parse(server.URL + "/v1/metrics")
	if err != nil {
		t.Fatal(err)
	}
	setOTLPExportPolicy(network.UnmanagedNetworkPolicy().RestrictToEndpoints([]*url.URL{endpoint}))
	client, _, err := buildOTLPHTTPClient(nil, time.Second)
	if err != nil {
		t.Fatalf("buildOTLPHTTPClient() error = %v", err)
	}
	if _, err := client.Do(&http.Request{URL: endpoint}); !errors.Is(err, network.ErrNetworkPolicyDestination) {
		t.Fatalf("denied OTLP redirect error = %v, want a destination denial", err)
	}
}

// TestOTLPHTTPExportsDeliverToApprovedCollectorLikeRust mirrors Rust #65070's
// local TLS receiver: under a restricted policy, log, trace and metric exports
// reach the approved collector through the policy-aware HTTPS client.
func TestOTLPHTTPExportsDeliverToApprovedCollectorLikeRust(t *testing.T) {
	defer setOTLPExportPolicy(network.UnmanagedNetworkPolicy())

	var mu sync.Mutex
	var paths []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		paths = append(paths, request.URL.Path)
		mu.Unlock()
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	certificate := server.Certificate()
	if certificate == nil {
		t.Fatal("the loopback server has no certificate")
	}
	caPath := filepath.Join(t.TempDir(), "collector.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw}), 0o600); err != nil {
		t.Fatalf("write CA: %v", err)
	}
	tlsOptions := &OTLPHTTPTLSConfig{CACertificate: caPath}

	controller := network.NewNetworkPolicyController()
	policy := controller.Policy()
	if !controller.Publish(policy.Revision(), network.RestrictedDestinationPolicy([]string{"127.0.0.1"})) {
		t.Fatal("the restricted policy was not published")
	}
	provider, err := NewOtelProvider(OtelSettings{
		Environment:     "test",
		ServiceName:     "managed-otlp-test",
		ServiceVersion:  "test",
		Exporter:        OtelExporter{Kind: OtelExporterOtlpHTTP, Endpoint: server.URL + "/logs", TLS: tlsOptions},
		TraceExporter:   OtelExporter{Kind: OtelExporterOtlpHTTP, Endpoint: server.URL + "/traces", TLS: tlsOptions},
		MetricsExporter: OtelExporter{Kind: OtelExporterOtlpHTTP, Endpoint: server.URL + "/metrics", TLS: tlsOptions},
		NetworkPolicy:   policy,
	})
	if err != nil || provider == nil {
		t.Fatalf("provider = %#v err = %v", provider, err)
	}
	if provider.Logs() == nil || provider.Traces() == nil || provider.Metrics() == nil {
		t.Fatal("the restricted policy dropped an OTLP HTTP pipeline")
	}
	provider.Logs().Emit(OTLPLogRecord{TimeUnixNano: "1", SeverityNumber: 9, SeverityText: "INFO", Body: "synthetic OTLP log"})
	provider.Tracer().StartSpan("managed.otlp", nil).End()
	provider.Metrics().Counter("codex.test.managed_otlp", 1, nil)
	if err := provider.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	mu.Lock()
	got := append([]string(nil), paths...)
	mu.Unlock()
	sort.Strings(got)
	want := []string{"/logs", "/metrics", "/traces"}
	if len(got) != len(want) {
		t.Fatalf("collector paths = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("collector paths = %v, want %v", got, want)
		}
	}
}

// TestRunOTLPRawExportBlocksUnsupportedSDKsLikeRust mirrors Rust #65070: a
// transport that cannot check each request destination stays guarded and fails
// its export while the policy restricts traffic.
func TestRunOTLPRawExportBlocksUnsupportedSDKsLikeRust(t *testing.T) {
	controller := network.NewNetworkPolicyController()
	policy := controller.Policy()
	if !controller.Publish(policy.Revision(), network.RestrictedDestinationPolicy([]string{"127.0.0.1"})) {
		t.Fatal("the restricted policy was not published")
	}
	ran := false
	if _, err := runOTLPRawExport(context.Background(), policy, func(context.Context) struct{} {
		ran = true
		return struct{}{}
	}); !errors.Is(err, network.ErrNetworkPolicyUnsupportedTransport) {
		t.Fatalf("restricted raw OTLP export error = %v", err)
	}
	if ran {
		t.Fatal("a restricted raw OTLP export ran")
	}
	if _, err := runOTLPRawExport(context.Background(), network.UnmanagedNetworkPolicy(), func(context.Context) struct{} {
		ran = true
		return struct{}{}
	}); err != nil || !ran {
		t.Fatalf("unmanaged raw OTLP export err = %v ran = %v", err, ran)
	}
}
