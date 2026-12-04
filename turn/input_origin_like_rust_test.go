package turn

import (
	"testing"

	"codex_go/tool"
)

// Rust #65370: only accepted input from one host-attested media call authorizes
// a tool call, and mixed sources collapse to ambiguous.
func TestInputOriginMergeLikeRust(t *testing.T) {
	callA := tool.VoiceRealtimeOrigin("call-a")
	callB := tool.VoiceRealtimeOrigin("call-b")
	typed := tool.NativeRealtimeOrigin{Kind: tool.NativeRealtimeOriginTyped}
	for _, testCase := range []struct {
		name string
		seq  []inputOrigin
		want tool.NativeRealtimeOrigin
	}{
		{"accepted voice", []inputOrigin{acceptedInputOrigin(callA)}, callA},
		{"accepted typed", []inputOrigin{acceptedInputOrigin(typed)}, typed},
		{"same call twice", []inputOrigin{acceptedInputOrigin(callA), acceptedInputOrigin(callA)}, callA},
		{"different calls", []inputOrigin{acceptedInputOrigin(callA), acceptedInputOrigin(callB)}, tool.NativeRealtimeOrigin{}},
		{"accepted then transcript", []inputOrigin{acceptedInputOrigin(callA), transcriptInputOrigin(callA)}, callA},
		{"transcript then accepted", []inputOrigin{transcriptInputOrigin(callA), acceptedInputOrigin(callA)}, callA},
		{"transcript only", []inputOrigin{transcriptInputOrigin(callA)}, tool.NativeRealtimeOrigin{}},
		{"raw steer after voice", []inputOrigin{acceptedInputOrigin(callA), unknownInputOrigin}, tool.NativeRealtimeOrigin{}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			origin := inputOrigin{}
			for _, next := range testCase.seq {
				origin = origin.record(next)
			}
			if got := origin.forTools(); got != testCase.want {
				t.Fatalf("forTools() = %#v, want %#v", got, testCase.want)
			}
		})
	}
}

// Rust #65370: every admitted steer keeps its own attribution, and draining the
// mailbox folds them in admission order. Injected input carries no verified
// source, so the drain reports ambiguous instead of inheriting an earlier origin.
func TestSteerMailboxInputOriginLikeRust(t *testing.T) {
	enqueue := func(t *testing.T, mailbox *SteerMailbox, origin *SteerOrigin) {
		t.Helper()
		if err := mailbox.Enqueue(&SteerEnqueueParams{
			ThreadID:   "thread",
			TurnID:     "turn",
			InputItems: []any{map[string]any{"text": "item"}},
			Origin:     origin,
		}); err != nil {
			t.Fatalf("Enqueue() error = %v", err)
		}
	}
	voice := AcceptedSteerOrigin(map[string]any{"media_call_id": "call-a"})

	sameCall := NewSteerMailbox()
	first, second := voice, voice
	enqueue(t, sameCall, &first)
	enqueue(t, sameCall, &second)
	if got := sameCall.DrainWithMetadata(&SteerDrainParams{ThreadID: "thread", TurnID: "turn"}).InputOrigin.forTools(); got != tool.VoiceRealtimeOrigin("call-a") {
		t.Fatalf("same-call drain forTools() = %#v", got)
	}

	typed := AcceptedSteerOrigin(nil)
	mixed := NewSteerMailbox()
	handoff, plain := voice, typed
	enqueue(t, mixed, &handoff)
	enqueue(t, mixed, &plain)
	if got := mixed.DrainWithMetadata(&SteerDrainParams{ThreadID: "thread", TurnID: "turn"}).InputOrigin.forTools(); got != (tool.NativeRealtimeOrigin{}) {
		t.Fatalf("mixed drain forTools() = %#v", got)
	}

	injected := NewSteerMailbox()
	enqueue(t, injected, nil)
	if got := injected.DrainWithMetadata(&SteerDrainParams{ThreadID: "thread", TurnID: "turn"}).InputOrigin.forTools(); got != (tool.NativeRealtimeOrigin{}) {
		t.Fatalf("injected drain forTools() = %#v", got)
	}
}

// Rust #65370 user_input_metadata: an accepted handoff carries its admission's
// attested media call, a realtime trigger without one is ambiguous, and every
// other turn start is typed input.
func TestTurnStartInputOriginLikeRust(t *testing.T) {
	voice := tool.VoiceRealtimeOrigin("call-a")
	typed := tool.NativeRealtimeOrigin{Kind: tool.NativeRealtimeOriginTyped}
	for _, testCase := range []struct {
		name       string
		trigger    string
		provenance map[string]any
		want       tool.NativeRealtimeOrigin
	}{
		{"typed prompt", "", nil, typed},
		{"realtime without attestation", "realTime", nil, tool.NativeRealtimeOrigin{}},
		{"attested handoff", "realtime", map[string]any{"media_call_id": "call-a"}, voice},
		{"handoff with unusable id", "realtime", map[string]any{"media_call_id": "not a call"}, tool.NativeRealtimeOrigin{}},
		// Rust TurnStartKind::Recovery: the recovered prompt is already in history and
		// its live provenance cannot be renewed, so the turn starts ambiguous.
		{"recovered turn", RecoveryTurnTrigger, nil, tool.NativeRealtimeOrigin{}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if got := turnStartInputOrigin(testCase.trigger, testCase.provenance).forTools(); got != testCase.want {
				t.Fatalf("forTools() = %#v, want %#v", got, testCase.want)
			}
		})
	}
}

// Rust #65370: a sampling attempt freezes the attribution captured with the
// history it sends, so input admitted afterwards cannot retarget its tool calls.
func TestToolDispatcherFreezesInputOriginPerAttemptLikeRust(t *testing.T) {
	dispatcher := NewToolDispatcher(&ToolDispatcherOptions{})
	dispatcher.RecordInputOrigin(acceptedInputOrigin(tool.VoiceRealtimeOrigin("call-a")))
	dispatcher.FreezeInputOrigin()
	first := &tool.Invocation{}
	dispatcher.addInvocationContext(first)
	if !first.NativeRealtimeOrigin.IsVoice() || first.NativeRealtimeOrigin.MediaCallID != "call-a" {
		t.Fatalf("first invocation origin = %#v", first.NativeRealtimeOrigin)
	}
	// A raw steer admitted mid-attempt makes the next attempt ambiguous but leaves
	// the already frozen batch alone.
	dispatcher.RecordInputOrigin(unknownInputOrigin)
	if got := dispatcher.stepInputOrigin; got != first.NativeRealtimeOrigin {
		t.Fatalf("frozen origin changed mid-attempt: %#v", got)
	}
	dispatcher.FreezeInputOrigin()
	second := &tool.Invocation{}
	dispatcher.addInvocationContext(second)
	if second.NativeRealtimeOrigin != (tool.NativeRealtimeOrigin{}) {
		t.Fatalf("second invocation origin = %#v, want ambiguous", second.NativeRealtimeOrigin)
	}
}
