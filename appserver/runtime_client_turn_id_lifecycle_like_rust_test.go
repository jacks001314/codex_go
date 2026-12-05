package appserver

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/rollout"
	"codex_go/session"
	"codex_go/turn"
)

// Rust #65807: a caller-supplied TurnStartParams.ClientTurnID reaches the
// persisted start and terminal lifecycle events. The nested attribution remains
// unchanged; completion and abort read the live turn because both are written
// before the active slot is released.
func TestRuntimeTurnLifecycleCarriesClientTurnIDLikeRust(t *testing.T) {
	for _, terminal := range []string{"complete", "abort"} {
		t.Run(terminal, func(t *testing.T) {
			home := t.TempDir()
			threadID := "thread-client-live"
			turnID := "turn-client-live"
			clientTurnID := "caller:runtime-turn/01"
			now := time.Unix(1700000000, 0).UTC()
			store := session.NewStore(filepath.Join(home, "sessions"))
			if err := store.Create(&session.Record{
				ID: session.ThreadID(threadID), SessionID: threadID,
				CreatedAt: now, UpdatedAt: now, RecencyAt: now,
				Metadata: session.Metadata{CWD: home, HistoryMode: "paginated"},
			}); err != nil {
				t.Fatal(err)
			}
			router := NewRuntimeRouter(RuntimeServices{
				ThreadRouter: NewRouter(store),
				Config:       config.NewConfigService(home),
				Turns:        turn.NewTurnService(),
			})
			t.Cleanup(func() { _ = router.Close() })
			record, err := store.Load(session.ThreadID(threadID))
			if err != nil {
				t.Fatal(err)
			}
			if err := router.services.ThreadRouter.createThreadRollout(record, now); err != nil {
				t.Fatal(err)
			}
			params := &turn.TurnStartParams{
				ThreadID:     threadID,
				ClientTurnID: clientTurnID,
				RootTurnID:   "root-client-live",
				TurnTrigger:  "composer",
			}
			if err := router.threads.RegisterTurn(threadID, turnID, func() {}, now.UnixMilli(), params); err != nil {
				t.Fatal(err)
			}
			attribution := turnAttributionForParams(params, turnID, params.RootTurnID)
			if err := router.appendRuntimeTurnStartedWithAttribution(threadID, turnID, params.RootTurnID, attribution, now); err != nil {
				t.Fatal(err)
			}
			switch terminal {
			case "complete":
				if err := router.appendRuntimeTurnComplete(threadID, turnID, params.RootTurnID, now.Add(time.Second), 1_000); err != nil {
					t.Fatal(err)
				}
			case "abort":
				if err := router.appendRuntimeTurnAborted(threadID, turnID, params.RootTurnID, "interrupted", now.Add(time.Second), 1_000); err != nil {
					t.Fatal(err)
				}
			}
			lines, _, err := rollout.Load(router.services.ThreadRouter.threadRolloutPath(record))
			if err != nil {
				t.Fatal(err)
			}
			seenStart, seenTerminal := false, false
			for _, line := range lines {
				if line.Type != "event_msg" {
					continue
				}
				var payload struct {
					Type         string `json:"type"`
					ClientTurnID string `json:"client_turn_id"`
				}
				if err := json.Unmarshal(line.Payload, &payload); err != nil {
					continue
				}
				switch payload.Type {
				case "task_started":
					seenStart = payload.ClientTurnID == clientTurnID
				case "task_complete", "turn_aborted":
					seenTerminal = payload.ClientTurnID == clientTurnID
				}
			}
			if !seenStart || !seenTerminal {
				t.Fatalf("lifecycle client ids = start:%t terminal:%t, want %q on both", seenStart, seenTerminal, clientTurnID)
			}
		})
	}
}
