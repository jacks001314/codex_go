package codemode

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/grafana/sobek"
)

var errEngineExit = errors.New("code mode exit")

// sobekExecutionState records termination for one Execute call. Sobek
// interruption is asynchronous, so callbacks need their own boundary to avoid
// admitting output or replacing an uncatchable interrupt with a JS error.
type sobekExecutionState struct {
	mu               sync.Mutex
	terminationCause error
	terminating      atomic.Bool
	exitRequested    atomic.Bool
	// mcpResultDedup omits an MCP text fallback that duplicates
	// structuredContent when text() prints the result (Rust #63540).
	mcpResultDedup bool
	// markedResults holds the objects a nested call resolved as an MCP result,
	// the Go form of Rust's private `codex.mcp_result` marker: only a marked
	// object loses its duplicate fallback, so a copy prints in full.
	markedResults map[*sobek.Object]struct{}
}

func (s *sobekExecutionState) requestTermination(cause error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.terminationCause == nil {
		s.terminationCause = cause
	}
	s.terminating.Store(true)
	s.mu.Unlock()
}

func (s *sobekExecutionState) active() bool {
	return s != nil && !s.terminating.Load() && !s.exitRequested.Load()
}

func (s *sobekExecutionState) appendOutput(items *[]ContentItem, item ContentItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active() {
		return
	}
	*items = append(*items, item)
}

// markMCPResult records that the value was resolved from an MCP call result.
func (s *sobekExecutionState) markMCPResult(value sobek.Value) {
	if s == nil {
		return
	}
	object, ok := value.(*sobek.Object)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.markedResults == nil {
		s.markedResults = map[*sobek.Object]struct{}{}
	}
	s.markedResults[object] = struct{}{}
}

// markedMCPResult reports whether the object is one an MCP call result
// resolved, rather than a copy the script created.
func (s *sobekExecutionState) markedMCPResult(object *sobek.Object) bool {
	if s == nil || object == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.markedResults[object]
	return ok
}

func (s *sobekExecutionState) cause() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.terminationCause
}

// SobekEngine owns exactly one Sobek runtime. Execute must not be called
// concurrently; Interrupt is the only method intended for another goroutine.
type SobekEngine struct {
	mu      sync.Mutex
	runtime *sobek.Runtime
	state   *sobekExecutionState
	closed  bool
}

func NewSobekEngine() *SobekEngine { return &SobekEngine{} }

func (e *SobekEngine) Execute(ctx context.Context, request EngineRequest) (*EngineResult, error) {
	if e == nil {
		return nil, fmt.Errorf("sobek engine is nil")
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil, fmt.Errorf("sobek engine is closed")
	}
	if e.runtime != nil {
		e.mu.Unlock()
		return nil, fmt.Errorf("sobek engine is already executing")
	}
	runtime := sobek.New()
	state := &sobekExecutionState{mcpResultDedup: request.MCPResultDedup}
	e.runtime = runtime
	e.state = state
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.runtime = nil
		e.state = nil
		e.mu.Unlock()
	}()

	items := make([]ContentItem, 0)
	if err := installSobekHelpers(runtime, &items, state); err != nil {
		return nil, err
	}
	// Rust #62430: trusted tool helpers run in this cell's context, after the
	// built-in helpers and before the cell's own module.
	if err := runToolPreloads(runtime, request.EnabledTools, request.Preloads); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			state.requestTermination(ctx.Err())
			runtime.Interrupt(ctx.Err())
		case <-done:
		}
	}()

	wrapped := "(async () => {\n" + request.Source + "\n})()"
	value, err := runtime.RunString(wrapped)
	if err != nil {
		if state.exitRequested.Load() {
			return &EngineResult{ContentItems: cloneContentItems(items)}, nil
		}
		var interrupted *sobek.InterruptedError
		if errors.As(err, &interrupted) {
			if errors.Is(interrupted, errEngineExit) {
				return &EngineResult{ContentItems: cloneContentItems(items)}, nil
			}
			if cause := state.cause(); cause != nil {
				return nil, cause
			}
			if cause, ok := interrupted.Value().(error); ok {
				return nil, cause
			}
		}
		formatted := formatSobekExecutionError(err, state)
		if state.exitRequested.Load() {
			return &EngineResult{ContentItems: cloneContentItems(items)}, nil
		}
		if cause := state.cause(); cause != nil {
			return nil, cause
		}
		if formatted == nil {
			return nil, fmt.Errorf("javascript execution failed")
		}
		return nil, formatted
	}
	if state.exitRequested.Load() {
		return &EngineResult{ContentItems: cloneContentItems(items)}, nil
	}
	if cause := state.cause(); cause != nil {
		return nil, cause
	}
	if promise, ok := value.Export().(*sobek.Promise); ok {
		switch promise.State() {
		case sobek.PromiseStateRejected:
			text := formatSobekValue(promise.Result(), state)
			if state.exitRequested.Load() {
				return &EngineResult{ContentItems: cloneContentItems(items)}, nil
			}
			if cause := state.cause(); cause != nil {
				return nil, cause
			}
			return nil, errors.New(text)
		case sobek.PromiseStatePending:
			return nil, fmt.Errorf("javascript execution did not settle")
		}
	}
	return &EngineResult{ContentItems: cloneContentItems(items)}, nil
}

func (e *SobekEngine) Interrupt(cause error) {
	if e == nil {
		return
	}
	if cause == nil {
		cause = context.Canceled
	}
	e.mu.Lock()
	runtime := e.runtime
	state := e.state
	if state != nil {
		state.requestTermination(cause)
	}
	e.mu.Unlock()
	if runtime != nil {
		runtime.Interrupt(cause)
	}
}

func (e *SobekEngine) Close() error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	e.closed = true
	runtime := e.runtime
	state := e.state
	if state != nil {
		state.requestTermination(context.Canceled)
	}
	e.mu.Unlock()
	if runtime != nil {
		runtime.Interrupt(context.Canceled)
	}
	return nil
}

func formatSobekExecutionError(err error, state *sobekExecutionState) (formatted error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if state.terminating.Load() {
				formatted = nil
				return
			}
			panic(recovered)
		}
	}()
	// Rust's V8 runtime reports a script failure as the exception's own text:
	// a thrown string verbatim, an Error as `Name: message`. Wrapping it would
	// add a Go-only prefix the client renders after `Script error:\n`.
	return err
}

func formatSobekValue(value sobek.Value, state *sobekExecutionState) (text string) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if state.terminating.Load() {
				text = ""
				return
			}
			panic(recovered)
		}
	}()
	return value.String()
}
