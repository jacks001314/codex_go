package appserver

import (
	"context"
	"strings"
	"sync"
	"testing"

	"codex_go/model"
	"codex_go/session"
)

// Rust #65167: `thread/sample` streams provisional assistant text as
// `thread/sample/textDelta` notifications to the requesting connection when the
// caller opts in with `stream: true`.

// threadSampleTargetedSink records the connection a notification was delivered
// to, so the tests can prove deltas stay on the requesting connection.
type threadSampleTargetedSink struct {
	mu        sync.Mutex
	delivered []threadSampleDelivered
}

type threadSampleDelivered struct {
	connectionID string
	method       NotificationMethod
	params       any
}

func (s *threadSampleTargetedSink) Notify(notification *Notification) {
	s.record("", notification)
}

func (s *threadSampleTargetedSink) NotifyToConnection(connectionID string, notification *Notification) {
	s.record(connectionID, notification)
}

func (s *threadSampleTargetedSink) record(connectionID string, notification *Notification) {
	if s == nil || notification == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delivered = append(s.delivered, threadSampleDelivered{
		connectionID: connectionID,
		method:       notification.Method,
		params:       notification.Params,
	})
}

func (s *threadSampleTargetedSink) deltas() []*ThreadSampleTextDeltaNotification {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*ThreadSampleTextDeltaNotification
	for _, delivered := range s.delivered {
		if delivered.method != NotificationThreadSampleTextDelta {
			continue
		}
		if delta, ok := delivered.params.(*ThreadSampleTextDeltaNotification); ok && delta != nil {
			out = append(out, delta)
		}
	}
	return out
}

func (s *threadSampleTargetedSink) deltaConnections() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, delivered := range s.delivered {
		if delivered.method == NotificationThreadSampleTextDelta {
			out = append(out, delivered.connectionID)
		}
	}
	return out
}

// threadSampleStreamingAgent replays a scripted model stream through the
// request's stream handler before returning its response.
type threadSampleStreamingAgent struct {
	events     []*model.ResponsesStreamEvent
	response   *model.AgentResponse
	sawHandler bool
}

func (a *threadSampleStreamingAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.sawHandler = request.StreamHandler != nil
	for _, event := range a.events {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if request.StreamHandler != nil {
			request.StreamHandler(event)
		}
	}
	return a.response, nil
}

func threadSampleAddedMessageEvent(id string, text string, phase string) *model.ResponsesStreamEvent {
	return &model.ResponsesStreamEvent{
		Kind: model.ResponsesStreamEventOutputAdded,
		Item: threadSampleMessageItem(id, text, phase),
	}
}

func threadSampleDoneMessageEvent(id string, text string, phase string) *model.ResponsesStreamEvent {
	return &model.ResponsesStreamEvent{
		Kind: model.ResponsesStreamEventOutputDone,
		Item: threadSampleMessageItem(id, text, phase),
	}
}

func threadSampleMessageItem(id string, text string, phase string) *model.AgentItem {
	item := &model.AgentItem{ID: id, Type: "agent_message", Text: text}
	if phase != "" {
		item.Data = map[string]any{"phase": phase}
	}
	return item
}

func threadSampleOutputTextEvent(delta string) *model.ResponsesStreamEvent {
	return &model.ResponsesStreamEvent{Kind: model.ResponsesStreamEventOutputText, Delta: delta}
}

func newThreadSampleStreamRouter(t *testing.T, agent model.AgentRunner) (*RuntimeRouter, *threadSampleTargetedSink, string) {
	t.Helper()
	home := t.TempDir()
	store := session.NewStore(home)
	record := &session.Record{
		ID: "thread-sample-stream",
		Metadata: session.Metadata{
			CWD:          home,
			Model:        "gpt-test",
			RolloutTurns: []session.TurnSnapshot{{ID: "turn-latest", Status: "completed"}},
		},
		Items: []session.Item{{Role: "user", Text: "earlier question"}},
	}
	if err := store.Create(record); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store), Agent: agent, DefaultCWD: home})
	if err := router.threads.RetainLiveThread(store, record); err != nil {
		t.Fatal(err)
	}
	sink := &threadSampleTargetedSink{}
	router.SetNotificationSink(sink)
	initializeThreadSampleConnection(t, router, "conn-1")
	return router, sink, string(record.ID)
}

func runThreadSampleRequest(t *testing.T, router *RuntimeRouter, params ThreadSampleParams) *Response {
	t.Helper()
	return router.Handle(&Request{
		JSONRPC:      "2.0",
		ID:           IntID(1),
		Method:       MethodThreadSample,
		ConnectionID: "conn-1",
		Params:       mustJSON(t, params),
	})
}

// TestThreadSampleStreamsProvisionalTextLikeRust mirrors Rust's streaming
// sample: commentary and reasoning never stream, deltas are attributed to the
// requesting connection with the original request id, and text a provider
// supplies at item completion streams once.
func TestThreadSampleStreamsProvisionalTextLikeRust(t *testing.T) {
	agent := &threadSampleStreamingAgent{
		events: []*model.ResponsesStreamEvent{
			threadSampleAddedMessageEvent("commentary", "", "commentary"),
			threadSampleOutputTextEvent("Progress"),
			threadSampleDoneMessageEvent("commentary", "Progress", "commentary"),
			{Kind: model.ResponsesStreamEventReasoningSummaryTextDelta, Delta: "Summary"},
			threadSampleAddedMessageEvent("prediction", "Con", ""),
			threadSampleOutputTextEvent("tinu"),
			threadSampleOutputTextEvent("e"),
			threadSampleDoneMessageEvent("prediction", "Continue", ""),
			threadSampleAddedMessageEvent("suffix", "", ""),
			threadSampleDoneMessageEvent("suffix", "!", ""),
			{Kind: model.ResponsesStreamEventOutputDone, Item: &model.AgentItem{Type: "reasoning"}},
		},
		response: &model.AgentResponse{
			ResponseID: "resp-stream",
			Items: []model.AgentItem{
				{Type: "agent_message", Text: "Continue"},
				{Type: "agent_message", Text: "!"},
			},
		},
	}
	router, sink, threadID := newThreadSampleStreamRouter(t, agent)

	response := runThreadSampleRequest(t, router, ThreadSampleParams{
		ThreadID: threadID, ExpectedTurnID: "turn-latest", Prompt: "Predict", Stream: true,
	})
	if response.Error != nil {
		t.Fatalf("thread/sample error = %+v", response.Error)
	}
	if !agent.sawHandler {
		t.Fatal("stream: true did not install a stream handler")
	}
	result := response.Result.(*ThreadSampleResponse)
	if result.Text == nil || *result.Text != "Continue!" {
		t.Fatalf("final text = %v", result.Text)
	}
	deltas := sink.deltas()
	if len(deltas) != 4 {
		t.Fatalf("deltas = %+v", deltas)
	}
	var streamed strings.Builder
	for _, delta := range deltas {
		if delta.RequestID.String() != "1" {
			t.Fatalf("delta request id = %q", delta.RequestID.String())
		}
		streamed.WriteString(delta.Delta)
	}
	if got := streamed.String(); got != "Continue!" {
		t.Fatalf("streamed text = %q", got)
	}
	for _, connectionID := range sink.deltaConnections() {
		if connectionID != "conn-1" {
			t.Fatalf("delta delivered to %q", connectionID)
		}
	}
}

// TestThreadSampleStreamsTextAtItemCompletionLikeRust covers a provider that
// supplies the whole message only when its item finishes.
func TestThreadSampleStreamsTextAtItemCompletionLikeRust(t *testing.T) {
	agent := &threadSampleStreamingAgent{
		events: []*model.ResponsesStreamEvent{
			threadSampleAddedMessageEvent("answer", "", ""),
			threadSampleDoneMessageEvent("answer", "only at completion", ""),
		},
		response: &model.AgentResponse{
			ResponseID: "resp-completion",
			Items:      []model.AgentItem{{Type: "agent_message", Text: "only at completion"}},
		},
	}
	router, sink, threadID := newThreadSampleStreamRouter(t, agent)
	response := runThreadSampleRequest(t, router, ThreadSampleParams{
		ThreadID: threadID, ExpectedTurnID: "turn-latest", Prompt: "Answer", Stream: true,
	})
	if response.Error != nil {
		t.Fatalf("thread/sample error = %+v", response.Error)
	}
	deltas := sink.deltas()
	if len(deltas) != 1 || deltas[0].Delta != "only at completion" {
		t.Fatalf("deltas = %+v", deltas)
	}
}

// TestThreadSampleStreamStopsAtToolCallLikeRust covers Rust's custom tool call
// case: provisional text may already be on the wire, but the sample text stays
// null and no further text streams.
func TestThreadSampleStreamStopsAtToolCallLikeRust(t *testing.T) {
	agent := &threadSampleStreamingAgent{
		events: []*model.ResponsesStreamEvent{
			threadSampleAddedMessageEvent("answer", "", ""),
			threadSampleOutputTextEvent("Discard this partial answer"),
			threadSampleDoneMessageEvent("answer", "Discard this partial answer", ""),
			{
				Kind: model.ResponsesStreamEventOutputAdded,
				Item: &model.AgentItem{Type: "custom_tool_call", Name: "shell", CallID: "call-1"},
			},
			{
				Kind: model.ResponsesStreamEventOutputDone,
				Item: &model.AgentItem{Type: "custom_tool_call", Name: "shell", CallID: "call-1"},
			},
			threadSampleAddedMessageEvent("late", "ignored", ""),
			threadSampleOutputTextEvent("ignored"),
			threadSampleDoneMessageEvent("late", "ignored", ""),
		},
		response: &model.AgentResponse{
			ResponseID: "resp-tool",
			Items: []model.AgentItem{
				{Type: "agent_message", Text: "Discard this partial answer"},
				{Type: "custom_tool_call", Name: "shell", CallID: "call-1"},
			},
		},
	}
	router, sink, threadID := newThreadSampleStreamRouter(t, agent)
	response := runThreadSampleRequest(t, router, ThreadSampleParams{
		ThreadID: threadID, ExpectedTurnID: "turn-latest", Prompt: "Call the tool", Stream: true,
	})
	if response.Error != nil {
		t.Fatalf("thread/sample error = %+v", response.Error)
	}
	result := response.Result.(*ThreadSampleResponse)
	if result.Text != nil {
		t.Fatalf("text = %q, want null", *result.Text)
	}
	deltas := sink.deltas()
	if len(deltas) != 1 || deltas[0].Delta != "Discard this partial answer" {
		t.Fatalf("deltas = %+v", deltas)
	}
}

// TestThreadSampleStreamIsOptInLikeRust covers Rust's contract that omitting
// `stream` returns only the final response.
func TestThreadSampleStreamIsOptInLikeRust(t *testing.T) {
	agent := &threadSampleStreamingAgent{
		events: []*model.ResponsesStreamEvent{
			threadSampleAddedMessageEvent("answer", "buffered", ""),
			threadSampleDoneMessageEvent("answer", "buffered", ""),
		},
		response: &model.AgentResponse{
			ResponseID: "resp-buffered",
			Items:      []model.AgentItem{{Type: "agent_message", Text: "buffered"}},
		},
	}
	router, sink, threadID := newThreadSampleStreamRouter(t, agent)
	response := runThreadSampleRequest(t, router, ThreadSampleParams{
		ThreadID: threadID, ExpectedTurnID: "turn-latest", Prompt: "Answer",
	})
	if response.Error != nil {
		t.Fatalf("thread/sample error = %+v", response.Error)
	}
	if agent.sawHandler {
		t.Fatal("a buffered sample must not install a stream handler")
	}
	if deltas := sink.deltas(); len(deltas) != 0 {
		t.Fatalf("deltas = %+v", deltas)
	}
	result := response.Result.(*ThreadSampleResponse)
	if result.Text == nil || *result.Text != "buffered" {
		t.Fatalf("final text = %v", result.Text)
	}
}

// TestThreadSampleStreamLimitFailsRequestLikeRust covers Rust returning
// `sample output exceeds limit` from the interceptor once the provisional
// stream overshoots the output budget.
func TestThreadSampleStreamLimitFailsRequestLikeRust(t *testing.T) {
	agent := &threadSampleStreamingAgent{
		events: []*model.ResponsesStreamEvent{
			threadSampleAddedMessageEvent("answer", "", ""),
			threadSampleOutputTextEvent(strings.Repeat("x", threadSampleMaxOutput+1)),
		},
		response: &model.AgentResponse{ResponseID: "resp-limit"},
	}
	router, _, threadID := newThreadSampleStreamRouter(t, agent)
	response := runThreadSampleRequest(t, router, ThreadSampleParams{
		ThreadID: threadID, ExpectedTurnID: "turn-latest", Prompt: "Answer", Stream: true,
	})
	if response.Error == nil || !strings.Contains(response.Error.Message, "sample output exceeds limit") {
		t.Fatalf("response = %+v", response)
	}
}
