package session

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// StartupPersistence owns thread persistence while session startup is still
// fallible. It mirrors Rust's StartupPersistence handoff for Go:
//
//   - Acquire starts the writer acquisition independently of the caller's wait.
//   - Cancelling the waiter does not drop the acquisition. The resulting guard
//     stays owned here until cleanup takes it, so cleanup can wait for an
//     in-flight writer acquisition before discarding it.
//   - Take returns the guard to the caller that commits or discards it. The
//     receiver remains owned by StartupPersistence, mirroring Rust's OnceLock
//     receiver on SessionStartup.
//
// Go has no async Drop, so callers must drain a cancelled acquisition with
// Discard (or Take). Command paths do this in a background cleanup goroutine.
type StartupPersistence struct {
	mu sync.Mutex

	started    bool
	done       chan struct{}
	guard      *LiveThreadInitGuard
	acquireErr error

	taken           bool
	committed       bool
	discarding      bool
	discardFinished bool
	discardDone     chan struct{}
	discardErr      error
}

// NewStartupPersistence creates an idle persistence handoff. Calling Acquire
// starts the single allowed acquisition; Take before Acquire behaves like
// Rust's default guard for an ephemeral start with no receiver.
func NewStartupPersistence() *StartupPersistence {
	return &StartupPersistence{}
}

// Acquire starts open on its own goroutine and waits for it to finish or for
// ctx to end. Cancelling the waiter returns ctx.Err without cancelling or
// dropping the acquisition; ownership stays with this StartupPersistence.
func (p *StartupPersistence) Acquire(ctx context.Context, open func() (*LiveThreadInitGuard, error)) error {
	if p == nil {
		return errors.New("startup persistence is nil")
	}
	if open == nil {
		return errors.New("startup persistence acquisition is nil")
	}
	if ctx != nil && ctx.Err() != nil {
		// A cancelled caller still owns a startup slot: cleanup must observe the
		// failed acquisition rather than being mistaken for an ephemeral start.
		p.mu.Lock()
		if !p.started && !p.taken && !p.discarding {
			p.started = true
			p.acquireErr = ctx.Err()
			p.done = make(chan struct{})
			close(p.done)
		}
		p.mu.Unlock()
		return ctx.Err()
	}

	p.mu.Lock()
	if p.started || p.taken || p.discarding {
		alreadyStarted := errors.New("persistence already started")
		p.mu.Unlock()
		return alreadyStarted
	}
	p.started = true
	p.done = make(chan struct{})
	done := p.done
	p.mu.Unlock()

	go func() {
		var (
			guard *LiveThreadInitGuard
			err   error
		)
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					guard = nil
					err = fmt.Errorf("persistence acquisition panicked: %v", recovered)
				}
			}()
			guard, err = open()
		}()
		if err != nil && guard != nil {
			_ = guard.Discard()
			guard = nil
		}
		p.mu.Lock()
		p.guard = guard
		p.acquireErr = err
		p.mu.Unlock()
		close(done)
	}()

	if ctx == nil {
		<-done
	} else {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	return p.acquireErr
}

// Guard reports the acquired guard once Acquire has finished successfully.
// The guard remains owned by StartupPersistence; callers use this only for
// read access while initialization is still in flight.
func (p *StartupPersistence) Guard() *LiveThreadInitGuard {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.taken || p.committed || p.discarding {
		return nil
	}
	return p.guard
}

// Take waits for any in-flight acquisition and returns its guard. A cancelled
// wait leaves the guard here for a later cleanup call, matching Rust's
// take_persistence receiver semantics. Before Acquire, Take returns an empty
// guard for an ephemeral start.
func (p *StartupPersistence) Take(ctx context.Context) (*LiveThreadInitGuard, error) {
	return p.take(ctx, false)
}

func (p *StartupPersistence) take(ctx context.Context, forDiscard bool) (*LiveThreadInitGuard, error) {
	if p == nil {
		return nil, errors.New("startup persistence is nil")
	}
	p.mu.Lock()
	if !p.started {
		p.mu.Unlock()
		return &LiveThreadInitGuard{}, nil
	}
	if p.discarding && !forDiscard {
		if p.discardFinished {
			p.mu.Unlock()
			return &LiveThreadInitGuard{}, nil
		}
		p.mu.Unlock()
		return nil, errors.New("startup persistence is being discarded")
	}
	done := p.done
	p.mu.Unlock()

	if ctx == nil {
		<-done
	} else {
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.taken {
		return &LiveThreadInitGuard{}, nil
	}
	if p.discarding && !forDiscard {
		if p.discardFinished {
			return &LiveThreadInitGuard{}, nil
		}
		return nil, errors.New("startup persistence is being discarded")
	}
	p.taken = true
	if p.acquireErr != nil {
		return nil, p.acquireErr
	}
	if p.guard == nil {
		return nil, errors.New("persistence acquisition returned no live thread")
	}
	return p.guard, nil
}

// Commit takes ownership of the acquired guard and commits it. Acquisition
// errors are ignored here because callers only commit after Acquire succeeded;
// Discard is the path that cleans up an abandoned acquisition.
func (p *StartupPersistence) Commit() *LiveThread {
	guard, err := p.Take(context.Background())
	if err != nil || guard == nil {
		return nil
	}
	p.mu.Lock()
	p.committed = true
	p.mu.Unlock()
	return guard.Commit()
}

// Discard waits for any pending acquisition and discards the acquired guard.
// It is safe to call repeatedly and from concurrent cleanup paths. A cancelled
// waiter that returned early can therefore hand cleanup to a background
// goroutine without losing the writer.
func (p *StartupPersistence) Discard() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	leader := !p.discarding
	if leader {
		p.discarding = true
		p.discardDone = make(chan struct{})
	}
	done := p.discardDone
	p.mu.Unlock()

	if leader {
		guard, err := p.take(context.Background(), true)
		var discardErr error
		if guard != nil {
			p.mu.Lock()
			committed := p.committed
			p.mu.Unlock()
			if !committed {
				discardErr = guard.Discard()
			}
		}
		p.mu.Lock()
		// An acquisition error was already returned by Acquire; like Rust's
		// default guard after a failed acquisition, cleanup succeeds.
		if err != nil && p.acquireErr == nil {
			discardErr = errors.Join(discardErr, err)
		}
		p.discardErr = discardErr
		p.discardFinished = true
		p.mu.Unlock()
		close(done)
	} else {
		<-done
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.discardErr
}
