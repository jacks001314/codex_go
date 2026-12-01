package tool

import (
	"context"
	"sync"
)

// WorkerSelfStop mirrors Rust #65025's `WorkerSelfStop`: a V3 worker can ask to
// stop in the same response that sends messages, so the stop belongs to one
// sampling attempt. The worker finishes its tool batch, and the automatic model
// follow-up is skipped only when no send_message call in that batch failed.
type WorkerSelfStop struct {
	mu         sync.Mutex
	requested  bool
	sendFailed bool
}

// NewWorkerSelfStop returns a fresh signal for one sampling attempt.
func NewWorkerSelfStop() *WorkerSelfStop {
	return &WorkerSelfStop{}
}

// RequestStop records a self-targeted interrupt_agent call.
func (s *WorkerSelfStop) RequestStop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requested = true
}

// MarkSendFailed records that a send_message call in this batch failed, so the
// worker must see the failure instead of going idle.
func (s *WorkerSelfStop) MarkSendFailed() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sendFailed = true
}

// Requested reports whether the worker asked to stop.
func (s *WorkerSelfStop) Requested() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requested
}

// SendFailed reports whether a send_message call in this batch failed.
func (s *WorkerSelfStop) SendFailed() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sendFailed
}

// StopsFollowUp reports whether the batch lets the worker go idle.
func (s *WorkerSelfStop) StopsFollowUp() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requested && !s.sendFailed
}

// SendFailureObserver is implemented by executors whose failed dispatch must
// fail the sampling attempt's self-stop, so the worker still sees the error
// (Rust #65025's trusted `send_message` check in `ToolRouter::dispatch`).
type SendFailureObserver interface {
	ObservesSendFailure() bool
}

// ObserveSendFailure reports a failed trusted send to the attempt's self-stop
// signal. Errors raised before the handler runs (a blocked hook or a denied
// review) count too, because the model must see them.
func ObserveSendFailure(ctx context.Context, executor Executor, err error) {
	if err == nil {
		return
	}
	observer, ok := executor.(SendFailureObserver)
	if !ok || !observer.ObservesSendFailure() {
		return
	}
	if signal := WorkerSelfStopFromContext(ctx); signal != nil {
		signal.MarkSendFailed()
	}
}

type workerSelfStopContextKey struct{}

// WithWorkerSelfStop attaches one sampling attempt's self-stop signal to the
// step context, so the multi-agent tools and the tool router observe the same
// value while the batch runs.
func WithWorkerSelfStop(ctx context.Context, signal *WorkerSelfStop) context.Context {
	if signal == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, workerSelfStopContextKey{}, signal)
}

// WorkerSelfStopFromContext reads the step's self-stop signal.
func WorkerSelfStopFromContext(ctx context.Context) *WorkerSelfStop {
	if ctx == nil {
		return nil
	}
	signal, _ := ctx.Value(workerSelfStopContextKey{}).(*WorkerSelfStop)
	return signal
}
