package telemetry

import "strings"

// Rust parity: codex-rs/otel/src/trace_context.rs::SpanLink. A link names a span
// that outlives its source, so a request can point at the work it updated
// without becoming its child. codex-core captures the running task span when a
// task starts and adds the link to the input span a steer request opens
// (core/src/session/turn_input.rs, #65315), which keeps the relationship visible
// even when trace-level input spans are disabled.

// SpanLink is the captured identity of another span.
type SpanLink struct {
	TraceID    string
	SpanID     string
	TraceState string
}

// CaptureSpanLink captures the span identity, mirroring SpanLink::capture. An
// absent span, or one without both ids, captures nothing: Rust only keeps a
// valid span context and treats `Span::none()` as no link.
func CaptureSpanLink(span *Span) (SpanLink, bool) {
	if span == nil {
		return SpanLink{}, false
	}
	traceID := strings.TrimSpace(span.TraceID)
	spanID := strings.TrimSpace(span.SpanID)
	if traceID == "" || spanID == "" {
		return SpanLink{}, false
	}
	return SpanLink{TraceID: traceID, SpanID: spanID, TraceState: strings.TrimSpace(span.TraceState)}, true
}
