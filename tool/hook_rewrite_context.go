package tool

import "context"

type hookRewroteInputContextKey struct{}

// WithHookRewroteInput marks the dispatch context of a call whose PreToolUse
// hook changed its payload (Rust #64810 StepContext::hook_rewrote_input).
// Approvals that consume the same context must not reuse a risk score recorded
// for the original arguments under the unchanged call id.
func WithHookRewroteInput(ctx context.Context) context.Context {
	if ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, hookRewroteInputContextKey{}, true)
}

// HookRewroteInputFromContext reports whether a PreToolUse hook changed the
// payload of the call carried by this context.
func HookRewroteInputFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	rewrote, _ := ctx.Value(hookRewroteInputContextKey{}).(bool)
	return rewrote
}
