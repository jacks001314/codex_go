package appserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"codex_go/modelfacingid"
	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/state"
	"codex_go/turn"
)

func environmentAlias(value string) *string { return &value }

// TestEnvironmentRemovalUsesRecordedModelIDLikeRust pins Rust #65218: the
// snapshot keeps registered IDs as keys, but an unavailable update names the
// alias the model actually saw.
func TestEnvironmentRemovalUsesRecordedModelIDLikeRust(t *testing.T) {
	previous := environmentWorldStateSection{
		UsesModelIDs: true,
		Environments: map[string]environmentWorldStateEnvironment{
			"env-a": {CWD: "/a", Status: environmentStatusAvailable, ModelID: environmentAlias("env7")},
		},
	}
	current := environmentWorldStateSection{
		PerEnvironment: true,
		Environments:   map[string]environmentWorldStateEnvironment{},
	}
	updated, fragment := current.renderDiff(previous, true, nil)
	if !updated.UsesModelIDs {
		t.Fatal("the naming mode was lost when the last environment detached")
	}
	if !strings.Contains(fragment, `<environment id="env7" status="unavailable" />`) {
		t.Fatalf("removal fragment = %q, want the recorded alias", fragment)
	}
	if strings.Contains(fragment, "env-a") {
		t.Fatalf("removal fragment leaked the registered ID: %q", fragment)
	}
}

// TestEnvironmentFullRenderUsesModelIDLikeRust checks the initial and
// compaction rendering paths use the session-scoped alias.
func TestEnvironmentFullRenderUsesModelIDLikeRust(t *testing.T) {
	section := environmentWorldStateSection{
		PerEnvironment: true,
		UsesModelIDs:   true,
		Environments: map[string]environmentWorldStateEnvironment{
			"env-a": {CWD: "/a", Status: environmentStatusAvailable, Shell: "sh", ModelID: environmentAlias("env7")},
		},
	}
	fragment := section.renderFull(environmentWorldStateRemovals{}, "")
	if !strings.Contains(fragment, `<environment id="env7"`) {
		t.Fatalf("full render = %q, want the model-facing alias", fragment)
	}
	if strings.Contains(fragment, "env-a") {
		t.Fatalf("full render leaked the registered ID: %q", fragment)
	}
}

// TestEnvironmentInconsistentSnapshotIsIgnoredLikeRust pins Rust #65218's
// guard against a saved section whose aliases do not agree with its naming
// mode: no removal can be derived from it.
func TestEnvironmentInconsistentSnapshotIsIgnoredLikeRust(t *testing.T) {
	previous := environmentWorldStateSection{
		UsesModelIDs: true,
		Environments: map[string]environmentWorldStateEnvironment{
			"env-a": {CWD: "/a", Status: environmentStatusAvailable},
		},
	}
	current := environmentWorldStateSection{
		PerEnvironment: true,
		Environments:   map[string]environmentWorldStateEnvironment{},
	}
	updated, fragment := current.renderDiff(previous, true, nil)
	if fragment != "" {
		t.Fatalf("inconsistent snapshot produced a fragment: %q", fragment)
	}
	if updated.UsesModelIDs {
		t.Fatal("an inconsistent snapshot revived the naming mode")
	}
}

// TestEnvironmentSectionAssignsStableModelIDLikeRust checks the turn section
// resolves and reuses the session alias for a selected environment.
func TestEnvironmentSectionAssignsStableModelIDLikeRust(t *testing.T) {
	home := t.TempDir()
	store := session.NewStore(home)
	now := time.Now().UTC()
	record := &session.Record{
		ID:        "thread-model-ids",
		SessionID: "thread-model-ids",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata:  session.Metadata{CWD: home, Model: "gpt-5.4"},
	}
	if err := store.Create(record); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	modelIDs := state.NewMemorySessionModelIDStore()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		ModelIDs:     modelIDs,
		DefaultCWD:   home,
	})
	t.Cleanup(func() { _ = router.Close() })
	params := &turn.TurnStartParams{ThreadID: "thread-model-ids", CWD: home}
	section := router.environmentWorldStateSectionForTurn(context.Background(), params, nil, "", "", false, false, true, sandbox.FileSystemContextFull, nil)
	entry, ok := section.Environments[localEnvironmentID]
	if !ok {
		t.Fatalf("environments = %#v, want the local environment", section.Environments)
	}
	if entry.ModelID == nil || *entry.ModelID == "" || !section.UsesModelIDs {
		t.Fatalf("local environment alias = %#v, uses_model_ids = %v", entry.ModelID, section.UsesModelIDs)
	}
	alias := *entry.ModelID
	key, err := modelfacingid.NewModelIDKey(modelfacingid.RegisteredEnvironmentID(localEnvironmentID))
	if err != nil {
		t.Fatal(err)
	}
	expected, err := modelIDs.GetOrAssign(context.Background(), "thread-model-ids", key)
	if err != nil {
		t.Fatal(err)
	}
	if alias != expected.String() {
		t.Fatalf("alias = %q, want %q", alias, expected.String())
	}
	again := router.environmentWorldStateSectionForTurn(context.Background(), params, nil, "", "", false, false, true, sandbox.FileSystemContextFull, nil)
	if second := again.Environments[localEnvironmentID].ModelID; second == nil || *second != alias {
		t.Fatalf("repeated alias = %#v, want %q", second, alias)
	}
	if !strings.Contains(again.renderFull(environmentWorldStateRemovals{}, ""), `id="`+alias+`"`) {
		t.Fatalf("rendered environment does not use alias %q", alias)
	}
}
