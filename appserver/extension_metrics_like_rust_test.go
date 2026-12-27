package appserver

import (
	"context"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/state"
	"codex_go/turn"
)

// Rust #70565: a step context has no ExtensionMetrics when no metrics exporter
// is installed, and gets the interface when the app-server has an active OTLP
// exporter. Recordings made through that interface reach the active exporter.
func TestStepExtensionMetricsOnlyWithActiveExporterLikeRust(t *testing.T) {
	const threadID, turnID = "extension-metrics-thread", "extension-metrics-turn"
	inactive := NewRuntimeRouter(RuntimeServices{Config: config.NewConfigService(t.TempDir())})
	defer inactive.Close()
	if err := inactive.threads.RegisterTurn(threadID, turnID, nil, 0, &turn.TurnStartParams{ThreadID: threadID}); err != nil {
		t.Fatal(err)
	}
	withoutExporter := inactive.runtimeSamplingStepContext(threadID, turnID)(context.Background(), "test-model", "")
	if got := turn.ExtensionMetricsFromContext(withoutExporter); got != nil {
		t.Fatalf("extension metrics without an active exporter = %#v, want nil", got)
	}

	capture := newOTLPMetricsCapture()
	defer capture.close()
	home := t.TempDir()
	writeOtlpMetricsConfig(t, home, capture.server.URL+"/v1/metrics")
	router := NewRuntimeRouter(RuntimeServices{Config: config.NewConfigService(home)})
	router.configureOtelMetrics(home, nil, state.NewTaskMetrics())
	if err := router.threads.RegisterTurn(threadID, turnID, nil, 0, &turn.TurnStartParams{ThreadID: threadID}); err != nil {
		t.Fatal(err)
	}
	step := router.runtimeSamplingStepContext(threadID, turnID)(context.Background(), "gpt-5.4", "high")
	metrics := turn.ExtensionMetricsFromContext(step)
	if metrics == nil {
		t.Fatal("step has no ExtensionMetrics with an active exporter")
	}
	metrics.Histogram("codex.test.extension", 7, map[string]string{"component": "skills"})
	metrics.Counter("codex.test.extension.counter", 2, map[string]string{"component": "skills"})

	// Explicit Flush exports the counters/histograms before the provider is
	// disabled or shut down (same as Rust's manual reader snapshot).
	if err := router.currentOtelProvider().Metrics().Flush(context.Background()); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}

	// Disabling the current provider removes the interface from new steps.
	provider := router.currentOtelProvider()
	if provider == nil || provider.Metrics() == nil {
		t.Fatal("the metrics provider was not installed")
	}
	provider.Metrics().DisableGlobalRecording()
	disabledStep := router.runtimeSamplingStepContext(threadID, turnID)(context.Background(), "gpt-5.4", "high")
	if got := turn.ExtensionMetricsFromContext(disabledStep); got != nil {
		t.Fatalf("extension metrics after disabling the exporter = %#v, want nil", got)
	}

	// Shutting down the router stops the provider.
	if err := router.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if !capture.waitForMetric("codex.test.extension.counter", 3*time.Second) {
		capture.mu.Lock()
		payloads := append([]map[string]any(nil), capture.payloads...)
		capture.mu.Unlock()
		t.Fatalf("active exporter did not receive codex.test.extension.counter (payloads=%#v)", payloads)
	}
}
