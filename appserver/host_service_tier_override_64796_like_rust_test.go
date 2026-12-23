package appserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"codex_go/session"
	"codex_go/turn"
)

type stubAgentServiceTier struct{}

func (stubAgentServiceTier) Current(context.Context) <-chan ServiceTierRead {
	answer := make(chan ServiceTierRead, 1)
	answer <- ServiceTierRead{}
	close(answer)
	return answer
}

func (stubAgentServiceTier) Update(tier *string) *ServiceTierAcceptance {
	receipt := NewServiceTierAcceptance()
	receipt.Resolve(nil)
	return receipt
}

// Rust #64796 (core/src/session/step_activation.rs and turn_input.rs): a hosted
// child using the shared service tier rejects a per-turn tier override both
// when the turn starts and when active turn settings are updated, with one
// shared reason. The app-server maps the rejection to an invalid-request error
// carrying that reason.
func TestHostedChildRejectsMidTurnServiceTierOverrideLikeRust(t *testing.T) {
	now := time.Now().UTC()
	store := session.NewStore(t.TempDir())
	root := &session.Record{ID: "root", SessionID: "root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-test"}}
	if err := store.Create(root); err != nil {
		t.Fatal(err)
	}
	child := &session.Record{ID: "child", SessionID: "child", ParentThreadID: "root", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: root.Metadata.CWD, Model: "gpt-test"}}
	if err := store.Create(child); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store), ServiceTier: stubAgentServiceTier{}})

	tier := "default"
	_, startErr := router.handleTurnStart(requestWithParams(t, IntID(1), MethodTurnStart, turn.TurnStartParams{
		ThreadID:    "child",
		ServiceTier: &tier,
	}))
	if startErr == nil || !strings.Contains(startErr.Error(), hostSharedServiceTierOverrideRejection) {
		t.Fatalf("turn start error = %v, want the shared tier rejection", startErr)
	}
	_, updateErr := router.handleTurnSettingsUpdate(requestWithParams(t, IntID(2), MethodTurnSettingsUpdate, turn.TurnSettingsUpdateParams{
		ThreadID:    "child",
		TurnID:      "child-turn",
		ServiceTier: &tier,
	}))
	if updateErr == nil || !strings.Contains(updateErr.Error(), hostSharedServiceTierOverrideRejection) {
		t.Fatalf("turn settings update error = %v, want the shared tier rejection", updateErr)
	}
}
