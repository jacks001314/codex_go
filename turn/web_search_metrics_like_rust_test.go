package turn

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"codex_go/model"
	"codex_go/tool"
)

type recordedWebSearchHistogram struct {
	name  string
	value int
	tags  map[string]string
}

type recordingWebSearchStepMetrics struct {
	histograms []recordedWebSearchHistogram
	counters   []recordedWebSearchHistogram
}

func (m *recordingWebSearchStepMetrics) Counter(name string, inc int, tags map[string]string) {
	for i := 0; i < inc; i++ {
		m.counters = append(m.counters, recordedWebSearchHistogram{name: name, value: 1, tags: cloneMetricTags(tags)})
	}
}

func (m *recordingWebSearchStepMetrics) Histogram(name string, value int, tags map[string]string) {
	m.histograms = append(m.histograms, recordedWebSearchHistogram{name: name, value: value, tags: cloneMetricTags(tags)})
}

func (m *recordingWebSearchStepMetrics) HistogramWithBounds(name string, value int, _ []float64, tags map[string]string) {
	m.Histogram(name, value, tags)
}

func cloneMetricTags(tags map[string]string) map[string]string {
	if tags == nil {
		return nil
	}
	copied := make(map[string]string, len(tags))
	for key, value := range tags {
		copied[key] = value
	}
	return copied
}

func newWebSearchMetricsTestHandler(t *testing.T, payload string) *WebSearchHandler {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/codex/alpha/search" {
			t.Errorf("search path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(server.Close)
	return NewWebSearchHandler(&WebSearchOptions{
		SessionID:  "thread-payload-metrics",
		Model:      "mock-model",
		Provider:   model.APIProvider{BaseURL: server.URL + "/api/codex"},
		Auth:       model.BearerAuthHeaders("test-token", "", false),
		HTTPClient: server.Client(),
	})
}

func webSearchMetricsInvocation() *tool.Invocation {
	return &tool.Invocation{
		CallID:   "call-web-search-payload",
		ToolName: tool.NamespacedName(WebSearchNamespace, WebSearchRunTool),
		Payload: tool.Payload{
			Kind:      tool.PayloadFunction,
			Arguments: `{"search_query":[{"q":"payload histogram"}]}`,
		},
	}
}

// Rust #70850: a successful search reports the compact JSON byte length of the
// structured results array itself, not the decoded SearchResponse or its output
// text, and carries no extension tags of its own.
func TestWebSearchRecordsResultsPayloadBytesWithStepMetricsLikeRust(t *testing.T) {
	payload := `{"output":"ignored by the histogram","results":[{"type":"text_result","url":"https://example.com/a?x=1&y=2","title":"A <b> & C","rank":3,"meta":{"z":1,"a":[true,null]}}]}`
	handler := newWebSearchMetricsTestHandler(t, payload)
	metrics := &recordingWebSearchStepMetrics{}
	ctx := WithExtensionMetrics(context.Background(), metrics)
	output, err := handler.Execute(ctx, webSearchMetricsInvocation())
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	if output == nil || !output.Success {
		t.Fatalf("output = %#v", output)
	}
	if len(metrics.histograms) != 1 {
		t.Fatalf("histograms = %#v, want one observation", metrics.histograms)
	}
	record := metrics.histograms[0]
	const metric = "codex.web_search.results.payload_bytes"
	if record.name != metric {
		t.Fatalf("histogram name = %q, want %q", record.name, metric)
	}
	if record.tags != nil {
		t.Fatalf("histogram tags = %#v, want nil extension tags", record.tags)
	}
	// Rust serializes Vec<Value> with serde_json::to_vec (no HTML escaping and
	// sorted map keys in the default map backend).
	wantPayload := `[{"meta":{"a":[true,null],"z":1},"rank":3,"title":"A <b> & C","type":"text_result","url":"https://example.com/a?x=1&y=2"}]`
	if record.value != len(wantPayload) {
		t.Fatalf("histogram value = %d, want %d for %s", record.value, len(wantPayload), wantPayload)
	}
	if len(metrics.counters) != 0 {
		t.Fatalf("unexpected counters = %#v", metrics.counters)
	}
}

func TestWebSearchPayloadHistogramCountsEmptyPresentArrayAndSkipsAbsentResultsLikeRust(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		payload     string
		wantMetrics int
		wantValue   int
	}{
		{name: "empty array", payload: `{"output":"none","results":[]}`, wantMetrics: 1, wantValue: 2},
		{name: "missing results", payload: `{"output":"legacy endpoint"}`, wantMetrics: 0},
		{name: "null results", payload: `{"output":"legacy endpoint","results":null}`, wantMetrics: 0},
		{name: "scalar results rejected", payload: `{"output":"bad","results":3}`, wantMetrics: 0},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			handler := newWebSearchMetricsTestHandler(t, testCase.payload)
			metrics := &recordingWebSearchStepMetrics{}
			_, err := handler.Execute(WithExtensionMetrics(context.Background(), metrics), webSearchMetricsInvocation())
			if testCase.wantMetrics == 0 && err != nil {
				// Search failures become model-facing output, not Execute errors.
				t.Fatalf("Execute() returned Go error for model-facing search failure: %v", err)
			}
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			if len(metrics.histograms) != testCase.wantMetrics {
				t.Fatalf("histograms = %#v, want %d", metrics.histograms, testCase.wantMetrics)
			}
			if testCase.wantMetrics == 1 && metrics.histograms[0].value != testCase.wantValue {
				t.Fatalf("histogram value = %d, want %d", metrics.histograms[0].value, testCase.wantValue)
			}
		})
	}
}

func TestWebSearchPayloadHistogramIsSilentWithoutExporterOrOnSearchFailureLikeRust(t *testing.T) {
	// No ExtensionMetrics is attached: the handler must keep its normal output
	// and must not fall back to process-global telemetry.
	handler := newWebSearchMetricsTestHandler(t, `{"output":"ok","results":[1,2]}`)
	output, err := handler.Execute(context.Background(), webSearchMetricsInvocation())
	if err != nil || output == nil || !output.Success {
		t.Fatalf("output = %#v, error = %v", output, err)
	}

	for _, testCase := range []struct {
		name    string
		payload string
		status  int
	}{
		{name: "http failure", payload: "upstream error", status: http.StatusBadGateway},
		{name: "invalid json", payload: `{not json`, status: http.StatusOK},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if testCase.status != 0 {
					w.WriteHeader(testCase.status)
				}
				_, _ = io.WriteString(w, testCase.payload)
			}))
			defer server.Close()
			metrics := &recordingWebSearchStepMetrics{}
			failed := NewWebSearchHandler(&WebSearchOptions{
				SessionID: "thread-failure", Model: "mock-model",
				Provider: model.APIProvider{BaseURL: server.URL + "/api/codex"},
				Auth:     model.BearerAuthHeaders("test-token", "", false), HTTPClient: server.Client(),
			})
			output, err := failed.Execute(WithExtensionMetrics(context.Background(), metrics), webSearchMetricsInvocation())
			if err != nil || output == nil || output.Success {
				t.Fatalf("output = %#v, error = %v", output, err)
			}
			if len(metrics.histograms) != 0 {
				t.Fatalf("failed search histograms = %#v, want none", metrics.histograms)
			}
		})
	}
}

func TestWebSearchPayloadHistogramIgnoresSerializationFailureLikeRust(t *testing.T) {
	metrics := &recordingWebSearchStepMetrics{}
	recordWebSearchResultsPayloadBytes(WithExtensionMetrics(context.Background(), metrics), nil, []any{make(chan int)})
	if len(metrics.histograms) != 0 {
		t.Fatalf("serialization failure histograms = %#v, want none", metrics.histograms)
	}
}

func TestWebSearchPayloadHistogramRetainsMetricsOnDetachedInvocationLikeRust(t *testing.T) {
	metrics := &recordingWebSearchStepMetrics{}
	handler := newWebSearchMetricsTestHandler(t, `{"output":"ok","results":[{"x":1}]}`)
	invocation := webSearchMetricsInvocation()
	CaptureStepMetrics(WithExtensionMetrics(context.Background(), metrics), invocation)
	// Detached Code Mode cells pass a separate context; the invocation retains
	// the step metrics captured when the cell started.
	output, err := handler.Execute(context.Background(), invocation)
	if err != nil || output == nil || !output.Success {
		t.Fatalf("output = %#v, error = %v", output, err)
	}
	if len(metrics.histograms) != 1 || metrics.histograms[0].value != len(`[{"x":1}]`) {
		t.Fatalf("detached invocation histograms = %#v, want one value %d", metrics.histograms, len(`[{"x":1}]`))
	}
}

func TestWebSearchPayloadHistogramRepresentativeRustNumberAndEscapingCases(t *testing.T) {
	result := []any{map[string]any{"a": "x<y&z>", "n": float64(1), "f": float64(1.5), "neg": float64(-2), "sci": float64(1e21)}}
	payload, err := marshalWebSearchPayload(result)
	if err != nil {
		t.Fatal(err)
	}
	const want = `[{"a":"x<y&z>","f":1.5,"n":1,"neg":-2,"sci":1e+21}]`
	if string(payload) != want {
		t.Fatalf("payload = %s, want %s", payload, want)
	}
	var decoded []any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded, result) || math.IsNaN(float64(decoded[0].(map[string]any)["n"].(float64))) {
		t.Fatalf("round trip = %#v", decoded)
	}
}
