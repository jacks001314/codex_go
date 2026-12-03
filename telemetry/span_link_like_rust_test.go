package telemetry

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
)

// Rust #65315 keeps a steer request's input span related to the turn it updates
// through an OpenTelemetry link, so the link has to survive both OTLP transports
// and a non-recording span has to capture nothing.
func TestSpanLinkExportsLikeRust(t *testing.T) {
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(payload, &body); err != nil {
			t.Errorf("span batch json error = %v payload=%s", err, payload)
		}
		bodies = append(bodies, body)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := NewTracesClient(TracesClientOptions{
		ServiceName:    "codex-app-server",
		Endpoint:       server.URL + "/v1/traces",
		ExportInterval: -1,
		Now:            func() time.Time { return time.Unix(1_700_000_000, 0).UTC() },
	})
	if !client.Enabled() {
		t.Fatal("traces client is disabled")
	}
	tracer := client.Tracer()
	task := tracer.StartSpan("session_loop", map[string]string{ThreadIDAttribute: "thread-1"})
	link, ok := CaptureSpanLink(task)
	if !ok || link.TraceID != task.TraceID || link.SpanID != task.SpanID {
		t.Fatalf("captured link = %#v ok=%v, want the task span identity", link, ok)
	}
	if _, ok := CaptureSpanLink(nil); ok {
		t.Fatal("a missing span must not capture a link")
	}

	input := tracer.StartSpan("codex.turn_input", nil)
	input.AddLink(link)
	input.End()
	task.End()

	if err := client.Flush(context.Background()); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	if len(bodies) != 1 {
		t.Fatalf("batches = %d, want 1", len(bodies))
	}
	spans := bodies[0]["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
	var inputSpan map[string]any
	for _, entry := range spans {
		span := entry.(map[string]any)
		if span["name"] == "codex.turn_input" {
			inputSpan = span
		}
	}
	if inputSpan == nil {
		t.Fatalf("spans = %#v, want the steer input span", spans)
	}
	links, ok := inputSpan["links"].([]any)
	if !ok || len(links) != 1 {
		t.Fatalf("input span links = %#v, want one link", inputSpan["links"])
	}
	emitted := links[0].(map[string]any)
	if emitted["traceId"] != task.TraceID || emitted["spanId"] != task.SpanID {
		t.Fatalf("link = %#v, want the task span identity", emitted)
	}
	if inputSpan["parentSpanId"] != nil {
		t.Fatalf("link changed the input span parent: %#v", inputSpan)
	}
}

// The protobuf transport carries the same link.
func TestSpanLinkReachesProtoExportLikeRust(t *testing.T) {
	link := SpanLink{TraceID: "0af7651916cd43dd8448eb211c80319c", SpanID: "b7ad6b7169203331", TraceState: "vendor=value"}
	request := OTLPExportTracesRequest{ResourceSpans: []OTLPResourceSpans{{
		ScopeSpans: []OTLPScopeSpans{{Spans: []OTLPSpan{{
			TraceID:           "4bf92f3577b34da6a3ce929d0e0e4736",
			SpanID:            "00f067aa0ba902b7",
			Name:              "codex.turn_input",
			Kind:              SpanKindInternal,
			StartTimeUnixNano: "1700000000000000000",
			EndTimeUnixNano:   "1700000001000000000",
			Links:             []SpanLink{link},
		}}}},
	}}}
	encoded, err := request.protoRequest()
	if err != nil {
		t.Fatalf("protoRequest() error = %v", err)
	}
	spans := encoded.ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) != 1 || len(spans[0].Links) != 1 {
		t.Fatalf("proto spans = %#v, want one link", spans)
	}
	got := spans[0].Links[0]
	if got.GetTraceState() != link.TraceState {
		t.Fatalf("proto link trace state = %q, want %q", got.GetTraceState(), link.TraceState)
	}
	if len(got.GetTraceId()) != 16 || len(got.GetSpanId()) != 8 {
		t.Fatalf("proto link ids = %x/%x", got.GetTraceId(), got.GetSpanId())
	}
	if _, err := proto.Marshal(encoded); err != nil {
		t.Fatalf("marshal encoded request: %v", err)
	}
}
