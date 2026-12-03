package appserver

import (
	"context"
	"fmt"
	"strings"

	"codex_go/state"
)

// copySessionModelIDs seeds an independent fork with the source session's
// aliases so references inherited from history keep resolving, then lets both
// sessions diverge under their own IDs (Rust #65438).
func copySessionModelIDs(ctx context.Context, store state.SessionModelIDStore, sourceSessionID, targetSessionID string) error {
	sourceSessionID = strings.TrimSpace(sourceSessionID)
	targetSessionID = strings.TrimSpace(targetSessionID)
	if store == nil || sourceSessionID == "" || targetSessionID == "" || sourceSessionID == targetSessionID {
		return nil
	}
	maps, err := store.Snapshot(ctx, sourceSessionID)
	if err != nil {
		return fmt.Errorf("snapshot session model IDs: %w", err)
	}
	if len(maps) == 0 {
		return nil
	}
	if err := store.Initialize(ctx, targetSessionID, maps); err != nil {
		return fmt.Errorf("initialize session model IDs: %w", err)
	}
	return nil
}

// copyForkSessionModelIDs copies aliases for a fork created by the runtime
// router. A router without an alias authority has never assigned aliases, so
// there is nothing to copy.
func (r *RuntimeRouter) copyForkSessionModelIDs(sourceSessionID, targetSessionID string) error {
	if r == nil {
		return nil
	}
	store, err := r.services.SessionModelIDs()
	if err != nil || store == nil {
		return nil
	}
	return copySessionModelIDs(context.Background(), store, sourceSessionID, targetSessionID)
}

// copyForkSessionModelIDs copies aliases for a fork created through the lower
// level router. Its state runtime is the alias authority when present.
func (r *Router) copyForkSessionModelIDs(sourceSessionID, targetSessionID string) error {
	if r == nil {
		return nil
	}
	var store state.SessionModelIDStore
	if r.modelIDs != nil {
		store = r.modelIDs
	} else if r.state != nil {
		store = r.state
	}
	return copySessionModelIDs(context.Background(), store, sourceSessionID, targetSessionID)
}
