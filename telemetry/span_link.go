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
	// Sampled keeps the captured span's sampling decision so a span parented to
	// it continues that decision (Rust keeps the span context's trace flags).
	Sampled bool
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
	return SpanLink{TraceID: traceID, SpanID: spanID, TraceState: strings.TrimSpace(span.TraceState), Sampled: span.sampled}, true
}

// VerifiedCallbackParent validates a callback's W3C traceparent and returns a
// parent context inside this link's trace (Rust #65254
// `SpanLink::verified_callback_parent`). Only the callback's span id is trusted:
// the trace id must match the captured invocation, and the sampling decision and
// the tracestate stay the invocation's, so a callback can neither move the review
// into another trace nor change how it is sampled.
func (l SpanLink) VerifiedCallbackParent(traceparent string) (TraceContext, bool) {
	traceID := strings.TrimSpace(l.TraceID)
	if traceID == "" || !validCallbackTraceparent(traceparent) {
		return TraceContext{}, false
	}
	callback, ok := ParseTraceContext(traceparent, "")
	if !ok || callback.TraceID != traceID {
		return TraceContext{}, false
	}
	return TraceContext{
		TraceID:    traceID,
		SpanID:     callback.SpanID,
		Sampled:    l.Sampled,
		TraceState: strings.TrimSpace(l.TraceState),
	}, true
}

// validCallbackTraceparent checks the W3C wire format before the parser
// interprets it. The parser reads ids as numbers, so a short id would be
// silently zero-padded into a different span; Rust #65254 gates the same way.
func validCallbackTraceparent(traceparent string) bool {
	fields := strings.Split(traceparent, "-")
	widths := [...]int{2, 32, 16, 2}
	if len(fields) < len(widths) {
		return false
	}
	for index, width := range widths {
		if len(fields[index]) != width || strings.Trim(fields[index], "0123456789abcdef") != "" {
			return false
		}
	}
	// A version-00 traceparent carries exactly those four fields.
	return len(fields) == len(widths) || fields[0] != "00"
}
