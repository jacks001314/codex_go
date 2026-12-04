package telemetry

import "testing"

// Rust #65254 (codex-rs/otel/src/callback_parent_tests.rs): a callback may
// supply the parent only when its traceparent is full-width hex and names the
// invocation's trace; the invocation keeps its own sampling and tracestate.
func TestSpanLinkVerifiedCallbackParentLikeRust(t *testing.T) {
	const valid = "00-00000000000000000000000000000001-0000000000000002-01"
	context, ok := ParseTraceContext(valid, "")
	if !ok {
		t.Fatalf("ParseTraceContext(%q) failed", valid)
	}
	invocation := SpanLink{TraceID: context.TraceID, SpanID: context.SpanID, TraceState: "vendor=invocation", Sampled: true}

	parent, ok := invocation.VerifiedCallbackParent(valid)
	if !ok {
		t.Fatalf("verified callback parent rejected %q", valid)
	}
	if parent.TraceID != context.TraceID || parent.SpanID != "0000000000000002" {
		t.Fatalf("parent = %+v, want the callback span inside the invocation trace", parent)
	}
	if parent.TraceState != "vendor=invocation" || !parent.Sampled {
		t.Fatalf("parent = %+v, want the invocation's tracestate and sampling", parent)
	}

	// A callback that names another span in the same trace verifies, and its own
	// unsampled flag and tracestate never replace the invocation's.
	callback := "00-00000000000000000000000000000001-3333333333333333-00"
	parent, ok = invocation.VerifiedCallbackParent(callback)
	if !ok {
		t.Fatalf("verified callback parent rejected %q", callback)
	}
	if parent.SpanID != "3333333333333333" || !parent.Sampled || parent.TraceState != "vendor=invocation" {
		t.Fatalf("parent = %+v, want the callback span with the invocation's flags", parent)
	}

	for _, malformed := range []string{
		"00-00000000000000000000000000000001-2-01",
		"00-1-0000000000000002-01",
		"00-00000000000000000000000000000001-+000000000000002-01",
		"00-00000000000000000000000000000001-0000000000000002-01-",
		"00-00000000000000000000000000000001-0000000000000002",
		"00-0000000000000000000000000000000A-0000000000000002-01",
		"0-00000000000000000000000000000001-0000000000000002-01",
	} {
		if _, ok := invocation.VerifiedCallbackParent(malformed); ok {
			t.Fatalf("malformed traceparent %q verified", malformed)
		}
	}

	// A well-formed header from another trace cannot move the review there.
	if _, ok := invocation.VerifiedCallbackParent("00-33333333333333333333333333333333-4444444444444444-01"); ok {
		t.Fatal("unrelated trace id verified")
	}
}
