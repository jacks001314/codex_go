package tool

import "context"

// turnCancellationKey carries the owning turn's cancellation signal through a
// tool call. Code Mode cells run on a context detached from the step
// (`context.WithoutCancel`) so they can outlive their turn, so the invocation
// context is the only place a nested call can still observe that the turn was
// cancelled (Rust StepContext::turn_cancellation).
type turnCancellationKey struct{}

// WithTurnCancellation records the owning turn's done channel on ctx. A nil
// channel means the caller has no turn signal to share.
func WithTurnCancellation(ctx context.Context, done <-chan struct{}) context.Context {
	if done == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, turnCancellationKey{}, done)
}

// TurnCancellationRequested reports whether the owning turn has been cancelled,
// even when ctx itself was detached from that turn.
func TurnCancellationRequested(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	done, _ := ctx.Value(turnCancellationKey{}).(<-chan struct{})
	if done == nil {
		return false
	}
	select {
	case <-done:
		return true
	default:
		return false
	}
}
