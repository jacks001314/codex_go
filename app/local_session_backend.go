package app

import (
	"context"
	"encoding/json"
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
	store           *session.Store
	router          *appserver.Router
	runtime         *state.StateRuntime
	history         *interactiveHistoryRegistry
	preferSearchMcp bool
	dispatch        func(method appserver.Method, params any) (any, error)

	closeOnce sync.Once
}

func openInteractiveLocalSessionBackend(ctx context.Context, store *session.Store) (*interactiveLocalSessionBackend, error) {
	return openInteractiveLocalSessionBackendWithSearchMCPPreference(ctx, store, false)
}

func openInteractiveLocalSessionBackendWithSearchMCPPreference(ctx context.Context, store *session.Store, preferSearchMcp bool) (*interactiveLocalSessionBackend, error) {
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
		store:           store,
		runtime:         runtime,
		history:         &interactiveHistoryRegistry{threads: map[string]*interactiveHistoryState{}},
		preferSearchMcp: preferSearchMcp,
	}
	if err := state.WaitForRolloutBackfill(ctx, runtime, codexHome, state.RolloutBackfillOptions{}); err != nil {
		_ = runtime.Close()
		return nil, err
	}
	backend.router = appserver.NewRouter(store)
	backend.router.SetStateRuntime(runtime)
	return backend, nil
}

// searchMCPParams applies the launch-owned default to thread lifecycle
// requests. It mirrors Rust apply_search_preference: explicit choices survive,
// prediction forks and isolated temporary starts keep their original request.
func (b *interactiveLocalSessionBackend) searchMCPParams(params any) any {
	if b == nil || !b.preferSearchMcp {
		return params
	}
	return applySearchMCPPreference(params)
}

// searchMCPRequestParams returns the JSON payload the local backend actually
// sends to the router. Keeping this seam separate from the router makes wire
// assertions possible without depending on Router persistence behavior.
func (b *interactiveLocalSessionBackend) searchMCPRequestParams(params any) ([]byte, error) {
	return json.Marshal(b.searchMCPParams(params))
}

func (b *interactiveLocalSessionBackend) requestWithSearchMCP(method appserver.Method, params any) (any, error) {
	if b == nil || b.router == nil {
		return nil, errors.New("local session backend is unavailable")
	}
	params = b.searchMCPParams(params)
	if b.dispatch != nil {
		return b.dispatch(method, params)
	}
	return localSideRequest(b.router, appserver.IntID(1), method, params)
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
