package appserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/config"
	"codex_go/session"
	"codex_go/state"
	"codex_go/turn"
)

// Rust #65315 links an accepted steer request to the span of the turn it updates,
// so a steer that arrives in its own trace still points at that turn, while an
// initial submission and a rejected or stale steer emit no link.
func TestTurnSteerLinksActiveTurnSpanLikeRust(t *testing.T) {
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		payload := map[string]any{}
		_ = json.NewDecoder(request.Body).Decode(&payload)
		bodies = append(bodies, payload)
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	home := t.TempDir()
	configToml := fmt.Sprintf("[otel.trace_exporter.otlp-http]\nendpoint = %q\nprotocol = \"json\"\n", server.URL+"/v1/traces")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(configToml), 0o600); err != nil {
		t.Fatalf("WriteFile config.toml error = %v", err)
	}

	store := session.NewStore(t.TempDir())
	agent := newBlockingReviewRuntimeAgent()
	router := NewRuntimeRouter(RuntimeServices{
		Config:       config.NewConfigService(home),
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		Agent:        agent,
		ThreadStatus: NewThreadStatusManager(),
		SteerMailbox: turn.NewSteerMailbox(),
	})
	router.SetNotificationSink(NewNotificationBuffer())
	router.configureOtelMetrics(home, nil, state.NewTaskMetrics())
	if provider := router.currentOtelProvider(); provider == nil || provider.Tracer() == nil {
		t.Fatal("the OTLP provider was not built with a tracer")
	}

	threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: t.TempDir()}))
	if threadStart.Error != nil {
		t.Fatalf("thread start error: %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID
	turnStart := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{ThreadID: threadID, Prompt: "hi"}))
	if turnStart.Error != nil {
		t.Fatalf("turn start error: %+v", turnStart.Error)
	}
	turnID := turnStart.Result.(*turn.TurnStartResponse).Turn.ID
	_ = waitForBlockingReviewRuntimeAgentRequest(t, agent)
	steer := router.Handle(requestWithParams(t, IntID(3), MethodTurnSteer, turn.TurnSteerParams{
		ThreadID:       threadID,
		ExpectedTurnID: turnID,
		Prompt:         "also this",
	}))
	if steer.Error != nil {
		t.Fatalf("turn steer error: %+v", steer.Error)
	}
	stale := router.Handle(requestWithParams(t, IntID(4), MethodTurnSteer, turn.TurnSteerParams{
		ThreadID:       threadID,
		ExpectedTurnID: "turn-does-not-exist",
		Prompt:         "too late",
	}))
	if stale.Error == nil {
		t.Fatal("stale steer was accepted")
	}
	if err := router.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	spans := exportedLinkedTurnSpans(t, bodies)
	var sessionSpan map[string]any
	for key, span := range spans {
		if strings.HasPrefix(key, SessionLoopSpanName+"@") {
			sessionSpan = span
		}
	}
	if sessionSpan == nil {
		t.Fatalf("exported spans = %#v, want the thread session span", spanNames(spans))
	}
	spansByID := map[string]map[string]any{}
	for _, span := range spans {
		spansByID[fmt.Sprint(span["spanId"])] = span
	}
	linked := 0
	for key, span := range spans {
		if !strings.HasPrefix(key, TurnInputSpanName+"@") {
			continue
		}
		links, _ := span["links"].([]any)
		if len(links) == 0 {
			continue
		}
		attributes := spanAttributeStrings(span)
		linked++
		if len(links) != 1 {
			t.Fatalf("turn input span links = %#v, want one", links)
		}
		link := links[0].(map[string]any)
		if link["traceId"] != sessionSpan["traceId"] || link["spanId"] != sessionSpan["spanId"] {
			t.Fatalf("link = %#v, want the thread session span %#v", link, sessionSpan)
		}
		if attributes[turnInputTurnIDAttribute] != turnID {
			t.Fatalf("linked input span attributes = %#v, want the steered turn", attributes)
		}
		parent := spansByID[fmt.Sprint(span["parentSpanId"])]
		if parent == nil || parent["name"] != string(MethodTurnSteer) {
			t.Fatalf("link changed the input span parent: %#v", span)
		}
		if span["traceId"] == link["traceId"] {
			t.Fatalf("steer input span stayed in the turn trace: %#v", span)
		}
	}
	if linked != 1 {
		t.Fatalf("linked input spans = %d, want exactly the accepted steer: %#v", linked, spanNames(spans))
	}
}

// exportedLinkedTurnSpans flattens the exported batches into name@span-id keys.
func exportedLinkedTurnSpans(t *testing.T, bodies []map[string]any) map[string]map[string]any {
	t.Helper()
	spans := map[string]map[string]any{}
	for _, body := range bodies {
		resourceSpans, _ := body["resourceSpans"].([]any)
		for _, entry := range resourceSpans {
			scopeSpans, _ := entry.(map[string]any)["scopeSpans"].([]any)
			for _, scoped := range scopeSpans {
				encoded, _ := scoped.(map[string]any)["spans"].([]any)
				for _, raw := range encoded {
					span := raw.(map[string]any)
					spans[fmt.Sprintf("%v@%v", span["name"], span["spanId"])] = span
				}
			}
		}
	}
	return spans
}

func spanNames(spans map[string]map[string]any) []string {
	names := make([]string, 0, len(spans))
	for key := range spans {
		names = append(names, key)
	}
	return names
}

func spanAttributeStrings(span map[string]any) map[string]string {
	attributes := map[string]string{}
	encoded, _ := span["attributes"].([]any)
	for _, entry := range encoded {
		attribute, _ := entry.(map[string]any)
		value, _ := attribute["value"].(map[string]any)
		if text, ok := value["stringValue"].(string); ok {
			attributes[fmt.Sprint(attribute["key"])] = text
		}
	}
	return attributes
}
