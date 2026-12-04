package appserver

import (
	"context"
	"testing"

	"codex_go/telemetry"
)

// Rust #65254: the verified MCP callback parent travels on the review context,
// and only a complete parent is installed there.
func TestGuardianElicitationCallbackParentContextLikeRust(t *testing.T) {
	if _, ok := guardianElicitationCallbackParent(context.Background()); ok {
		t.Fatal("a plain context must not carry a callback parent")
	}
	parent := telemetry.TraceContext{
		TraceID:    "00000000000000000000000000000001",
		SpanID:     "0000000000000002",
		Sampled:    true,
		TraceState: "vendor=invocation",
	}
	ctx := withGuardianElicitationCallbackParent(context.Background(), parent)
	got, ok := guardianElicitationCallbackParent(ctx)
	if !ok || got != parent {
		t.Fatalf("callback parent = %+v ok = %v", got, ok)
	}
	if withGuardianElicitationCallbackParent(nil, parent) != nil {
		t.Fatal("a nil context must stay nil")
	}
	incomplete := withGuardianElicitationCallbackParent(context.Background(), telemetry.TraceContext{TraceID: parent.TraceID})
	if incomplete.Value(guardianElicitationCallbackParentKey{}) != nil {
		t.Fatal("an incomplete parent was installed")
	}

	// The review span continues the callback span inside the invocation's trace.
	span := &telemetry.Span{}
	if !span.SetParentContext(got) {
		t.Fatal("SetParentContext() = false")
	}
	if span.TraceID != parent.TraceID || span.ParentSpanID != parent.SpanID {
		t.Fatalf("span = %+v, want the callback span under the invocation trace", span)
	}
}
