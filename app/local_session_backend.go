package app

import (
	"context"
	"errors"
	"sync"

	"codex_go/appserver"
	"codex_go/session"
	"codex_go/state"
)

// interactiveLocalSessionBackend owns the embedded TUI's app-server router and
// state runtime. Rust keeps both alive for the AppServerSession lifetime; local
// navigation, side forks, and history pagination must share that same runtime.
type interactiveLocalSessionBackend struct {
	store   *session.Store
	router  *appserver.Router
	runtime *state.StateRuntime
	history *interactiveLocalHistoryRegistry

	closeOnce sync.Once
}

func openInteractiveLocalSessionBackend(ctx context.Context, store *session.Store) (*interactiveLocalSessionBackend, error) {
	if store == nil {
		return nil, errors.New("session store is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	codexHome := sessionCodexHome(store)
	sqliteConfig, err := state.SqliteConfigForCodexHome(codexHome)
	if err != nil {
		return nil, err
	}
	runtime, err := state.InitStateRuntime(ctx, sqliteConfig, "openai")
	if err != nil {
		return nil, err
	}
	backend := &interactiveLocalSessionBackend{
		store:   store,
		runtime: runtime,
		history: &interactiveLocalHistoryRegistry{threads: map[string]*interactiveLocalHistoryState{}},
	}
	if err := state.WaitForRolloutBackfill(ctx, runtime, codexHome, state.RolloutBackfillOptions{}); err != nil {
		_ = runtime.Close()
		return nil, err
	}
	backend.router = appserver.NewRouter(store)
	backend.router.SetStateRuntime(runtime)
	return backend, nil
}

func (b *interactiveLocalSessionBackend) Close() {
	if b == nil {
		return
	}
	b.closeOnce.Do(func() {
		if b.router != nil {
			_ = b.router.Close()
		}
		if b.runtime != nil {
			_ = b.runtime.Close()
		}
	})
}
