package telemetry

import (
	"context"
	"testing"

	"codex_go/metrics"
)

// Mirrors Rust #70565's cached global client transition: disabling the owner
// makes a cached client inactive, installing a replacement makes the same cached
// client active again, and its recordings follow the replacement exporter.
func TestCachedGlobalMetricsFollowReinstalledProviderLikeRust(t *testing.T) {
	InstallGlobalMetrics(nil)
	t.Cleanup(func() { InstallGlobalMetrics(nil) })

	initialDoer := &recordingHTTPDoer{}
	initial := newTestMetricsClient(t, initialDoer, MetricsClientOptions{})
	InstallGlobalMetrics(initial)
	cached := metrics.Global().(*MetricsClient)
	if !cached.IsActive() {
		t.Fatal("cached client is inactive after initial install")
	}

	initial.DisableGlobalRecording()
	if cached.IsActive() || initial.IsActive() {
		t.Fatalf("cached active=%v initial active=%v after DisableGlobalRecording, want both false", cached.IsActive(), initial.IsActive())
	}
	if metrics.Global() != nil {
		t.Fatalf("metrics.Global() = %#v after disable", metrics.Global())
	}

	customDoer := &recordingHTTPDoer{}
	custom := newTestMetricsClient(t, customDoer, MetricsClientOptions{})
	InstallGlobalMetrics(custom)
	if !cached.IsActive() || !initial.IsActive() || !custom.IsActive() {
		t.Fatalf("after replacement: cached=%v initial=%v custom=%v, want all active", cached.IsActive(), initial.IsActive(), custom.IsActive())
	}
	// A cached handle follows the replacement exporter, and the old provider's
	// shutdown does not detach that replacement.
	cached.Counter("codex.after_transition", 1, nil)
	if err := custom.Shutdown(context.Background()); err != nil {
		t.Fatalf("custom.Shutdown() error = %v", err)
	}
	if cached.IsActive() {
		t.Fatal("cached client stayed active after replacement shutdown")
	}
	if err := initial.Shutdown(context.Background()); err != nil {
		t.Fatalf("initial.Shutdown() error = %v", err)
	}
	requests := customDoer.snapshot()
	if len(requests) != 1 || !containsMetricName(requests[0].body, "codex.after_transition") {
		t.Fatalf("custom exporter requests = %#v, want codex.after_transition", requests)
	}
	if len(initialDoer.snapshot()) != 0 {
		t.Fatalf("initial exporter received replacement observation: %#v", initialDoer.snapshot())
	}
}

func TestMetricsClientShutdownFlushesOwnObservationAfterGlobalSuspendLikeRust(t *testing.T) {
	InstallGlobalMetrics(nil)
	t.Cleanup(func() { InstallGlobalMetrics(nil) })

	doer := &recordingHTTPDoer{}
	client := newTestMetricsClient(t, doer, MetricsClientOptions{})
	InstallGlobalMetrics(client)
	client.Counter("codex.before_shutdown", 1, nil)
	if err := client.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
	if client.IsActive() || metrics.Global() != nil {
		t.Fatalf("after shutdown: active=%v global=%#v", client.IsActive(), metrics.Global())
	}
	requests := doer.snapshot()
	if len(requests) != 1 || !containsMetricName(requests[0].body, "codex.before_shutdown") {
		t.Fatalf("requests = %#v, want the pre-shutdown delta", requests)
	}
}

func containsMetricName(body map[string]any, name string) bool {
	resourceMetrics, _ := body["resourceMetrics"].([]any)
	for _, rawResource := range resourceMetrics {
		resource, _ := rawResource.(map[string]any)
		scopeMetrics, _ := resource["scopeMetrics"].([]any)
		for _, rawScope := range scopeMetrics {
			scope, _ := rawScope.(map[string]any)
			entries, _ := scope["metrics"].([]any)
			for _, rawEntry := range entries {
				metric, _ := rawEntry.(map[string]any)
				if metric["name"] == name {
					return true
				}
			}
		}
	}
	return false
}

func TestSessionTelemetryMetricsLifecycleAndMetadataTagsLikeRust(t *testing.T) {
	InstallGlobalMetrics(nil)
	t.Cleanup(func() { InstallGlobalMetrics(nil) })

	withoutMetrics := NewSessionTelemetry(SessionTelemetryMetadata{ConversationID: "thread-1"})
	if withoutMetrics.MetricsEnabled() {
		t.Fatal("session without metrics reported enabled")
	}

	doer := &recordingHTTPDoer{}
	client := newTestMetricsClient(t, doer, MetricsClientOptions{})
	InstallGlobalMetrics(client)
	session := NewSessionTelemetry(SessionTelemetryMetadata{
		ConversationID: "thread-1",
		AuthMode:       "chatgpt",
		Originator:     "test_originator",
		Model:          "gpt-5.4",
		Slug:           "gpt-5.4",
		AppVersion:     "1.2.3",
		ServiceName:    "test_service",
		SessionSource:  "cli",
	}).WithMetrics(client)
	if !session.MetricsEnabled() {
		t.Fatal("session with active metrics reported disabled")
	}
	session.HistogramWithBounds("codex.test.extension", 7, []float64{1, 10}, map[string]string{
		"component":      "skills",
		"app.version":    "extension-version",
		"auth_mode":      "extension-auth",
		"model":          "extension-model",
		"originator":     "extension-originator",
		"service_name":   "extension-service",
		"session_source": "extension-source",
	})
	session.Counter("codex.test.extension.counter", 2, map[string]string{
		"component": "skills",
		"model":     "extension-model",
	})

	client.DisableGlobalRecording()
	if session.MetricsEnabled() {
		t.Fatal("session reported enabled after DisableGlobalRecording")
	}
	// Disabled observations are no-ops.
	session.Counter("codex.test.disabled", 1, nil)

	replacementDoer := &recordingHTTPDoer{}
	replacement := newTestMetricsClient(t, replacementDoer, MetricsClientOptions{})
	InstallGlobalMetrics(replacement)
	if !session.MetricsEnabled() {
		t.Fatal("session did not become enabled after replacement install")
	}
	replacement.Counter("codex.test.replacement", 1, nil)
	if err := replacement.Shutdown(context.Background()); err != nil {
		t.Fatalf("replacement.Shutdown() error = %v", err)
	}
	if session.MetricsEnabled() {
		t.Fatal("session stayed enabled after replacement shutdown")
	}

	requests := replacementDoer.snapshot()
	if len(requests) != 1 || !containsMetricName(requests[0].body, "codex.test.replacement") {
		t.Fatalf("replacement requests = %#v", requests)
	}
	if len(doer.snapshot()) != 0 {
		t.Fatalf("disabled initial exporter received observations: %#v", doer.snapshot())
	}
}

func TestSessionTelemetryHistogramPreservesMetadataTagsAndHistogram(t *testing.T) {
	InstallGlobalMetrics(nil)
	t.Cleanup(func() { InstallGlobalMetrics(nil) })

	doer := &recordingHTTPDoer{}
	client := newTestMetricsClient(t, doer, MetricsClientOptions{})
	session := NewSessionTelemetry(SessionTelemetryMetadata{
		ConversationID: "thread-1",
		AuthMode:       "chatgpt",
		Originator:     "test_originator",
		Model:          "gpt-5.4",
		Slug:           "gpt-5.4",
		AppVersion:     "1.2.3",
		ServiceName:    "test_service",
		SessionSource:  "cli",
	}).WithMetrics(client)
	session.Histogram("codex.test.extension", 7, map[string]string{
		"component":      "skills",
		"app.version":    "extension-version",
		"auth_mode":      "extension-auth",
		"model":          "extension-model",
		"originator":     "extension-originator",
		"service_name":   "extension-service",
		"session_source": "extension-source",
	})
	if err := client.Flush(context.Background()); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	requests := doer.snapshot()
	if len(requests) != 1 {
		t.Fatalf("requests = %#v", requests)
	}
	exported := metricsByName(t, requests[0])
	histogram, ok := exported["codex.test.extension"]["histogram"].(map[string]any)
	if !ok {
		t.Fatalf("metrics = %#v", exported)
	}
	point := histogram["dataPoints"].([]any)[0].(map[string]any)
	attributes := attributeMap(point["attributes"])
	want := map[string]string{
		"app.version":    "1.2.3",
		"auth_mode":      "chatgpt",
		"component":      "skills",
		"model":          "gpt-5.4",
		"originator":     "test_originator",
		"service_name":   "test_service",
		"session_source": "cli",
	}
	if len(attributes) != len(want) {
		t.Fatalf("attributes = %#v, want %#v", attributes, want)
	}
	for key, value := range want {
		if attributes[key] != value {
			t.Fatalf("attribute %q = %q, want %q (attributes = %#v)", key, attributes[key], value, attributes)
		}
	}
}

func TestSessionTelemetryWithMetricsWithoutMetadataTagsLikeRust(t *testing.T) {
	doer := &recordingHTTPDoer{}
	client := newTestMetricsClient(t, doer, MetricsClientOptions{})
	session := NewSessionTelemetry(SessionTelemetryMetadata{
		ConversationID: "thread-1",
		AuthMode:       "chatgpt",
		Model:          "gpt-5.4",
	}).WithMetricsWithoutMetadataTags(client)
	session.Counter("codex.test.no_metadata", 1, map[string]string{"component": "skills"})
	if err := client.Flush(context.Background()); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	exported := metricsByName(t, doer.snapshot()[0])
	sum := exported["codex.test.no_metadata"]["sum"].(map[string]any)
	point := sum["dataPoints"].([]any)[0].(map[string]any)
	attributes := attributeMap(point["attributes"])
	if len(attributes) != 1 || attributes["component"] != "skills" {
		t.Fatalf("attributes = %#v, want only the caller tag", attributes)
	}
}

func TestInstalledGlobalClientFlushUsesSelfExporter(t *testing.T) {
	InstallGlobalMetrics(nil)
	t.Cleanup(func() { InstallGlobalMetrics(nil) })
	doer := &recordingHTTPDoer{}
	client := newTestMetricsClient(t, doer, MetricsClientOptions{})
	InstallGlobalMetrics(client)
	client.Counter("codex.self_flush", 1, nil)
	if got := client.activeTarget(); got != client {
		t.Fatalf("activeTarget = %p, want self %p (global=%p)", got, client, metrics.Global())
	}
	if err := client.Flush(context.Background()); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	t.Logf("requests=%#v", doer.snapshot())
	if !containsMetricName(doer.snapshot()[0].body, "codex.self_flush") {
		t.Fatalf("body=%#v", doer.snapshot()[0].body)
	}
}

func TestInstalledGlobalSessionTelemetryRecordsThroughActiveTarget(t *testing.T) {
	InstallGlobalMetrics(nil)
	t.Cleanup(func() { InstallGlobalMetrics(nil) })
	doer := &recordingHTTPDoer{}
	client := newTestMetricsClient(t, doer, MetricsClientOptions{})
	InstallGlobalMetrics(client)
	session := NewSessionTelemetry(SessionTelemetryMetadata{
		ConversationID: "thread-1",
		Model:          "gpt-5.4",
		AppVersion:     "1.2.3",
		SessionSource:  "unknown",
	}).WithMetrics(client)
	if !session.MetricsEnabled() {
		t.Fatal("session not enabled")
	}
	merged, err := session.tagsWithMetadata(map[string]string{"component": "skills"})
	if err != nil {
		t.Fatalf("tagsWithMetadata: %v", err)
	}
	t.Logf("merged=%#v", merged)
	session.Histogram("codex.test.extension", 7, map[string]string{"component": "skills"})
	session.Counter("codex.test.extension.counter", 2, map[string]string{"component": "skills"})
	if got := client.activeTarget(); got != client {
		t.Fatalf("activeTarget=%p want=%p", got, client)
	}
	if err := client.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	reqs := doer.snapshot()
	if len(reqs) == 0 || !containsMetricName(reqs[0].body, "codex.test.extension.counter") {
		t.Fatalf("requests=%#v", reqs)
	}
}
