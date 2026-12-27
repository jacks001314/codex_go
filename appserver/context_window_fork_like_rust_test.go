package appserver

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/protocol"
	"codex_go/session"
)

func testForkWindowConfig(historyNotes, tokenBudget bool) *config.Config {
	return &config.Config{Values: map[string]any{
		"tools": map[string]any{
			"history": historyNotes,
			"notes":   map[string]any{"enabled": historyNotes, "recent": "none"},
		},
		"features": map[string]any{"token_budget": tokenBudget},
	}}
}

func seedForkWindowRecord(t *testing.T, store *session.Store, id string, subagent bool) (*session.Record, autoCompactWindowIDs) {
	t.Helper()
	now := time.Now().UTC()
	first := protocol.NewContextWindowID().String()
	previous := protocol.NewContextWindowID().String()
	current := protocol.NewContextWindowID().String()
	record := &session.Record{
		ID: session.ThreadID(id), SessionID: id,
		CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{
			HistoryMode:   string(ThreadHistoryPaginated),
			AgentPath:     "/root",
			ContextWindow: json.RawMessage(`{"window_id":"` + current + `"}`),
			Extra: map[string]any{
				"auto_compact_window_number":              uint64(2),
				"auto_compact_context_window_id":          current,
				"auto_compact_first_context_window_id":    first,
				"auto_compact_previous_context_window_id": previous,
			},
		},
	}
	if subagent {
		record.Metadata.ThreadSource = string(ThreadSourceSubagent)
		record.Metadata.AgentPath = "/worker"
	}
	if err := store.Create(record); err != nil {
		t.Fatalf("Create(%s) error = %v", id, err)
	}
	return record, autoCompactWindowIDs{First: first, Previous: previous, Current: current}
}

func TestForkWindowRestoreMatrixLikeRust(t *testing.T) {
	for _, subagent := range []bool{false, true} {
		for _, historyNotes := range []bool{false, true} {
			for _, tokenBudget := range []bool{false, true} {
				role := "root"
				if subagent {
					role = "subagent"
				}
				t.Run(role+"/history_notes="+boolName(historyNotes)+"/token_budget="+boolName(tokenBudget), func(t *testing.T) {
					store := session.NewStore(t.TempDir())
					_, parentIDs := seedForkWindowRecord(t, store, "parent-fork-window", subagent)
					forked, err := store.Fork("parent-fork-window", session.ForkOptions{NewID: "child-fork-window", Mode: session.ForkAll})
					if err != nil {
						t.Fatalf("Fork error = %v", err)
					}
					cfg := testForkWindowConfig(historyNotes, tokenBudget)
					wantReset := historyNotes || (subagent && tokenBudget)
					resetForkConversationWindowForConfig(forked, cfg)
					if !wantReset {
						if got := stringFromAny(forked.Metadata.Extra["auto_compact_context_window_id"]); got != parentIDs.Current {
							t.Fatalf("no-reset current window = %q, want %q", got, parentIDs.Current)
						}
						if got := stringFromAny(forked.Metadata.Extra["auto_compact_first_context_window_id"]); got != parentIDs.First {
							t.Fatalf("no-reset first window = %q, want %q", got, parentIDs.First)
						}
						if got := stringFromAny(forked.Metadata.Extra["auto_compact_previous_context_window_id"]); got != parentIDs.Previous {
							t.Fatalf("no-reset previous window = %q, want %q", got, parentIDs.Previous)
						}
						if boolFromMap(forked.Metadata.Extra, forkRestoreContextWindowExtraKey) {
							t.Fatal("no-reset fork unexpectedly received restore marker")
						}
					} else {
						if got := intFromAny(forked.Metadata.Extra["auto_compact_window_number"]); got != 0 {
							t.Fatalf("reset window number = %d, want 0", got)
						}
						current := stringFromAny(forked.Metadata.Extra["auto_compact_context_window_id"])
						first := stringFromAny(forked.Metadata.Extra["auto_compact_first_context_window_id"])
						if current == "" || current == parentIDs.Current || first != current {
							t.Fatalf("reset lineage current=%q first=%q, want fresh initial window", current, first)
						}
						if _, exists := forked.Metadata.Extra["auto_compact_previous_context_window_id"]; exists {
							t.Fatal("reset fork retained previous window")
						}
						if !boolFromMap(forked.Metadata.Extra, forkRestoreContextWindowExtraKey) {
							t.Fatal("reset fork did not persist restore marker")
						}
					}
				})
			}
		}
	}
}

func TestForkWindowParentMarkerDoesNotPolluteChildLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	current := protocol.NewContextWindowID().String()
	parent := &session.Record{
		ID: "parent-marker", SessionID: "parent-marker",
		CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{
			HistoryMode:   string(ThreadHistoryPaginated),
			ContextWindow: json.RawMessage(`{"window_id":"` + current + `"}`),
			Extra: map[string]any{
				"auto_compact_window_number":           uint64(0),
				"auto_compact_context_window_id":       current,
				"auto_compact_first_context_window_id": current,
				forkRestoreContextWindowExtraKey:       true,
			},
		},
		Items: []session.Item{{ID: "u1", Type: "message", Role: "user", Text: "hello", CreatedAt: now}},
	}
	if err := store.Create(parent); err != nil {
		t.Fatalf("Create parent: %v", err)
	}
	forked, err := store.Fork("parent-marker", session.ForkOptions{NewID: "child-marker", Mode: session.ForkAll})
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if boolFromMap(forked.Metadata.Extra, forkRestoreContextWindowExtraKey) {
		t.Fatal("forkMetadata copied parent restore marker")
	}
	cfg := testForkWindowConfig(false, false)
	resetForkConversationWindowForConfig(forked, cfg)
	if boolFromMap(forked.Metadata.Extra, forkRestoreContextWindowExtraKey) {
		t.Fatal("no-reset child received parent restore marker")
	}
	if got := stringFromAny(forked.Metadata.Extra["auto_compact_context_window_id"]); got != current {
		t.Fatalf("no-reset child current window = %q, want inherited %q", got, current)
	}
}

func TestForkReadWindowRestoresSubagentResetAndRootHintLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	staleHint := session.Item{
		ID: "hint", Type: "function_call_output", Namespace: "agent", Name: "thread_hint",
		Text:      contextWindowDescription("/root", autoCompactWindowIDs{First: "old-first", Current: "old-current"}),
		CreatedAt: now,
	}
	parent, _ := seedForkWindowRecord(t, store, "parent-hint", false)
	parent.Items = []session.Item{staleHint, {ID: "parent-u", Type: "message", Role: "user", Text: "parent", CreatedAt: now}}
	if err := store.Save(parent); err != nil {
		t.Fatalf("Save parent: %v", err)
	}
	forked, err := store.Fork("parent-hint", session.ForkOptions{NewID: "child-hint", Mode: session.ForkAll})
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	cfg := testForkWindowConfig(true, false)
	resetForkConversationWindowForConfig(forked, cfg)
	childWindow := stringFromAny(forked.Metadata.Extra["auto_compact_context_window_id"])
	if got := strings.TrimSpace(forked.Items[0].Text); !strings.Contains(got, "First context window id: "+childWindow) || !strings.Contains(got, "Current context window id: "+childWindow) || strings.Contains(got, "old-current") {
		t.Fatalf("fork-time inherited hint not refreshed: %q", got)
	}

	// Verify a read of a persisted reset fork restores its window and refreshes
	// only the inherited prefix, leaving child-owned suffix items untouched.
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	forked.Items = []session.Item{
		staleHint,
		{ID: "child-u", Type: "message", Role: "user", Text: "child", CreatedAt: now},
	}
	forked.InheritedItems = 1
	read := router.refreshForkRestoredRecordHistory(forked)
	if got := strings.TrimSpace(read.Items[0].Text); !strings.Contains(got, "First context window id: "+childWindow) || !strings.Contains(got, "Current context window id: "+childWindow) || strings.Contains(got, "old-current") {
		t.Fatalf("read hint not refreshed: %q", got)
	}
	if got := read.Items[1].Text; got != "child" {
		t.Fatalf("child suffix changed: %q", got)
	}
	refreshed := router.refreshForkRestoredRecordHistory(forked)
	if got := strings.TrimSpace(refreshed.Items[0].Text); strings.Contains(got, "old-current") {
		t.Fatalf("refresh unexpectedly kept stale hint: %q", got)
	}
	router.ensureForkReadWindow(forked)
	lineage := router.autoCompactWindowIDsForThread("child-hint")
	if lineage.First != childWindow || lineage.Current != childWindow || lineage.Previous != "" {
		t.Fatalf("read restored lineage = %+v, want fresh %q", lineage, childWindow)
	}
	router.contextWindowMu.Lock()
	router.restoredWindows = nil
	router.windowNumbers = nil
	router.contextWindowIDs = nil
	router.firstContextWindowIDs = nil
	router.previousContextWindowIDs = nil
	router.contextWindowMu.Unlock()
	router.ensureForkReadWindow(forked)
	lineage = router.autoCompactWindowIDsForThread("child-hint")
	if lineage.First != childWindow || lineage.Current != childWindow || lineage.Previous != "" {
		t.Fatalf("ensureForkReadWindow lineage = %+v, want fresh %q", lineage, childWindow)
	}
}

func TestForkHasInheritedHistoryBaseIgnoresRevertOriginLikeRust(t *testing.T) {
	legacyParent := &session.Record{ID: "child", ForkedFromID: "parent", HistoryBase: &session.HistoryPosition{ThreadID: "parent", EndOrdinalExclusive: 3}}
	if !forkHasInheritedHistoryBase(legacyParent) {
		t.Fatal("legacy fork base was not recognized")
	}
	reverted := &session.Record{
		ID: "child", ForkedFromID: "parent",
		HistoryBase: &session.HistoryPosition{ThreadID: "physical-old", EndOrdinalExclusive: 3},
		Metadata:    session.Metadata{Extra: map[string]any{historyBaseOriginRevertExtraKey: "revert"}},
	}
	if forkHasInheritedHistoryBase(reverted) {
		t.Fatal("revert-marked history base was mistaken for inherited fork history")
	}
}

func TestForkRefreshHintSemanticIdentityAndRawMetadataSyncLikeRust(t *testing.T) {
	now := time.Now().UTC()
	windowID := protocol.NewContextWindowID().String()
	stale := session.Item{
		ID: "hint", Type: "message", Role: "developer",
		Text:      contextWindowDescription("/root", autoCompactWindowIDs{First: "old-first", Current: "old-current"}),
		CreatedAt: now,
		Raw:       []byte(`{"type":"message","role":"developer","content":[{"type":"input_text","text":"old"}]}`),
		Data: map[string]any{
			"internal_chat_message_metadata_passthrough": map[string]any{
				"turn_id":            "turn-original",
				"content_item_kinds": []string{contextWindowKind},
			},
		},
		Metadata: map[string]any{"rawResponseItem": map[string]any{"type": "message", "stale": true}, "keep": "yes"},
	}
	// Ensure the hint is recognized by its authoritative developer metadata
	// (or rendered markers), not only by its stale text body.
	stale.Raw = []byte(`{"type":"message","role":"developer","content":[{"type":"input_text","text":"<context_window>old</context_window>"}]}`)
	plain := session.Item{ID: "user", Type: "message", Role: "user", Text: "keep me", CreatedAt: now}
	items := []session.Item{stale, plain}
	refreshed, changed := refreshRootForkContextWindowItems(items, windowID)
	if !changed || len(refreshed) != 2 {
		t.Fatalf("first refresh = changed:%v len:%d, want changed/2", changed, len(refreshed))
	}
	if refreshed[1].ID != plain.ID || refreshed[1].Raw != nil {
		t.Fatalf("non-hint item changed: %#v", refreshed[1])
	}
	if items[0].Text == refreshed[0].Text || items[0].Raw != nil && string(items[0].Raw) == string(refreshed[0].Raw) {
		t.Fatal("source slice was mutated by refresh")
	}
	if refreshed[0].Metadata["keep"] != "yes" {
		t.Fatalf("refresh dropped metadata keys: %#v", refreshed[0].Metadata)
	}
	rawItem, ok := refreshed[0].Metadata["rawResponseItem"].(map[string]any)
	if !ok || rawItem["stale"] == true {
		t.Fatalf("rawResponseItem was not synchronized with rewritten Raw: %#v", refreshed[0].Metadata["rawResponseItem"])
	}
	var rawObject map[string]any
	if err := json.Unmarshal(refreshed[0].Raw, &rawObject); err != nil {
		t.Fatalf("rewritten Raw decode error = %v", err)
	}
	text, _ := json.Marshal(rawObject["content"])
	if !strings.Contains(string(text), "Current context window id: "+windowID) {
		t.Fatalf("rewritten Raw missing new window id: %s", text)
	}

	again, changedAgain := refreshRootForkContextWindowItems(refreshed, windowID)
	if changedAgain {
		t.Fatal("semantically unchanged hint reported changed on second refresh")
	}
	if &again[0] == &refreshed[0] || again[0].ID != refreshed[0].ID {
		t.Fatalf("unchanged refresh copied item identity: %#v", again[0])
	}
}

func TestPersistedRecordWindowLineagePartialAndFallbackLikeRust(t *testing.T) {
	current := protocol.NewContextWindowID().String()
	first := protocol.NewContextWindowID().String()
	previous := protocol.NewContextWindowID().String()
	tests := []struct {
		name       string
		record     *session.Record
		wantOK     bool
		wantNumber uint64
		wantFirst  string
		wantPrev   string
		wantCur    string
	}{
		{
			name: "number authoritative when all ids invalid",
			record: &session.Record{Metadata: session.Metadata{
				ContextWindow: json.RawMessage(`{"window_id":"` + current + `"}`),
				Extra: map[string]any{
					"auto_compact_window_number":              uint64(3),
					"auto_compact_context_window_id":          "not-a-window",
					"auto_compact_first_context_window_id":    "also-not-a-window",
					"auto_compact_previous_context_window_id": "invalid",
				},
			}},
			wantOK: true, wantNumber: 3, wantFirst: current, wantCur: current,
		},
		{
			name: "current only without number restores window zero",
			record: &session.Record{Metadata: session.Metadata{Extra: map[string]any{
				"auto_compact_context_window_id": current,
			}}},
			wantOK: true, wantNumber: 0, wantFirst: current, wantCur: current,
		},
		{
			name: "first valid only carries current fallback",
			record: &session.Record{Metadata: session.Metadata{Extra: map[string]any{
				"auto_compact_first_context_window_id": first,
				"auto_compact_context_window_id":       "invalid",
			}}},
			wantOK: false, wantFirst: first,
		},
		{
			name: "previous valid only remains invalid without current",
			record: &session.Record{Metadata: session.Metadata{Extra: map[string]any{
				"auto_compact_previous_context_window_id": previous,
				"auto_compact_context_window_id":          "invalid",
			}}},
			wantOK: false, wantPrev: previous,
		},
		{
			name: "malformed extra ids fall back to valid session meta identity",
			record: &session.Record{Metadata: session.Metadata{
				ContextWindow: json.RawMessage(`{"window_id":"` + current + `"}`),
				Extra: map[string]any{
					"auto_compact_context_window_id":          "invalid",
					"auto_compact_first_context_window_id":    "invalid-first",
					"auto_compact_previous_context_window_id": "invalid-previous",
				},
			}},
			wantOK: true, wantNumber: 0, wantFirst: current, wantCur: current,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			number, ids, ok := persistedRecordWindowLineage(tc.record)
			if ok != tc.wantOK || number != tc.wantNumber || ids.First != tc.wantFirst || ids.Previous != tc.wantPrev || ids.Current != tc.wantCur {
				t.Fatalf("persistedRecordWindowLineage = (%d, %+v, %v), want (%d, first=%q previous=%q current=%q, %v)", number, ids, ok, tc.wantNumber, tc.wantFirst, tc.wantPrev, tc.wantCur, tc.wantOK)
			}
		})
	}
}

func TestForkRefreshOnlyRunsForResetMarkerAndPreservesNotesHintLikeRust(t *testing.T) {
	now := time.Now().UTC()
	child := &session.Record{
		ID: "child-no-reset", SessionID: "child-no-reset", ForkedFromID: "parent", InheritedItems: 1,
		Metadata: session.Metadata{Extra: map[string]any{
			"auto_compact_context_window_id": protocol.NewContextWindowID().String(),
		}},
		Items: []session.Item{{ID: "hint", Type: "message", Role: "developer", Text: contextWindowDescription("/root", autoCompactWindowIDs{First: "parent-first", Current: "parent-current"}), CreatedAt: now}},
	}
	router := NewRuntimeRouter(RuntimeServices{})
	got := router.refreshForkRestoredRecordHistory(child)
	if got.Items[0].Text != child.Items[0].Text {
		t.Fatalf("no-reset fork hint changed: %q -> %q", child.Items[0].Text, got.Items[0].Text)
	}
}
