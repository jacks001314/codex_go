package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"codex_go/compact"
	"codex_go/config"
	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

func compactionTestItem(id, text string) compact.Item {
	return compact.Item{ID: id, Type: "message", Role: "user", Kind: "user_message", Text: text, Created: fixedTime()}
}

func summaryCompactionItem(text string) compact.Item {
	return compact.Item{ID: "summary-installed", Type: "message", Role: "user", Kind: "compaction_summary", Text: text, Created: fixedTime()}
}

func TestCompactionLiveHistoryPreservesSnapshotTailAndDurableSuffixLikeRust(t *testing.T) {
	now := fixedTime()
	targetItems := []session.Item{
		{ID: "u1", Type: "message", Role: "user", Text: "persisted one", CreatedAt: now},
		{ID: "u2", Type: "message", Role: "user", Text: "persisted two", CreatedAt: now},
		{ID: "suffix", Type: "message", Role: "user", Text: "concurrent suffix", CreatedAt: now},
	}
	snapshot := []compact.Item{
		compactionTestItem("u1", "persisted one"),
		compactionTestItem("u2", "persisted two"),
		compactionTestItem("tail", "unpersisted snapshot tail"),
	}
	live := compactionLiveHistoryForInstall(targetItems, snapshot, true)
	if len(live) != 4 {
		t.Fatalf("live history length = %d, want 4: %#v", len(live), live)
	}
	wantIDs := []string{"u1", "u2", "tail", "suffix"}
	for i, want := range wantIDs {
		if live[i].ID != want {
			t.Fatalf("live[%d] = %q, want %q (all=%#v)", i, live[i].ID, want, live)
		}
	}
}

func TestCompactionLiveHistoryDeduplicatesOverlappingSnapshotAndDurableItemsLikeRust(t *testing.T) {
	now := fixedTime()
	targetItems := []session.Item{
		{ID: "u1", Type: "message", Role: "user", Text: "one", CreatedAt: now},
		{ID: "tail", Type: "message", Role: "user", Text: "tail", CreatedAt: now},
	}
	snapshot := []compact.Item{
		compactionTestItem("u1", "one"),
		compactionTestItem("tail", "tail"),
	}
	live := compactionLiveHistoryForInstall(targetItems, snapshot, true)
	if len(live) != 2 || live[0].ID != "u1" || live[1].ID != "tail" {
		t.Fatalf("duplicate live history = %#v, want [u1 tail]", live)
	}
}

func TestBackgroundPrefixMatchesExplicitEmptyPrefixLikeRust(t *testing.T) {
	emptyPrefix := compact.CompactionPrefix{Generation: compact.HistoryVersion(nil), Len: 0}
	if !backgroundPrefixMatches(nil, emptyPrefix) {
		t.Fatal("explicit empty prefix did not match empty history")
	}
	if !backgroundPrefixMatches([]compact.Item{compactionTestItem("u1", "one")}, emptyPrefix) {
		t.Fatal("explicit empty prefix did not remain valid after append")
	}
	if backgroundPrefixMatches(nil, compact.CompactionPrefix{}) {
		t.Fatal("zero-generation prefix unexpectedly matched")
	}
}

func TestAsyncCompactionMaybeStartKeepsExplicitEmptyPrefixLikeRust(t *testing.T) {
	state := newAsyncCompactionState()
	input := backgroundCompactionInput{
		Prefix:    compact.CompactionPrefix{Generation: compact.HistoryVersion(nil), Len: 0},
		History:   []compact.Item{compactionTestItem("u1", "one")},
		ModelSlug: "gpt-5.4", AuthOwnerGeneration: 1,
	}
	started := false
	for i := 0; i < 2; i++ {
		ok := state.MaybeStart(context.Background(), input, func() uint64 { return 1 }, func(context.Context, backgroundCompactionInput) (*backgroundCompactionCandidate, error) {
			return &backgroundCompactionCandidate{Result: &compact.Result{Status: compact.StatusCompleted, Summary: "summary", NewHistory: []compact.Item{summaryCompactionItem("summary")}}}, nil
		})
		if i == 0 && !ok {
			t.Fatal("first explicit empty-prefix attempt did not start")
		}
		started = started || ok
	}
	if !started {
		t.Fatal("explicit empty-prefix attempt never started")
	}
	state.mu.Lock()
	last := state.lastAttempt
	state.mu.Unlock()
	if last == nil || last.PrefixLen != 0 || last.HistoryVersion != compact.HistoryVersion(nil) {
		t.Fatalf("attempt key = %#v, want explicit empty prefix", last)
	}
	state.cancel()
	state.tasks.Wait()
}

func TestBackgroundCandidatePreservesConcurrentSuffixOnInstallLikeRust(t *testing.T) {
	history := []compact.Item{compactionTestItem("u1", "one"), compactionTestItem("u2", "two")}
	prefix := compact.CompactionPrefix{Generation: compact.HistoryVersion(history), Len: len(history)}
	candidate := &backgroundCompactionCandidate{
		Prefix: prefix,
		Result: &compact.Result{Status: compact.StatusCompleted, Summary: "summary", NewHistory: []compact.Item{summaryCompactionItem("summary")}},
	}
	appended := append(append([]compact.Item(nil), history...), compactionTestItem("suffix", "concurrent"))
	installed, ok := installBackgroundCompactionCandidate(appended, candidate, []compact.Item{{ID: "initial", Type: "message", Role: "developer", Text: "ctx", Created: fixedTime()}}, 1)
	if !ok {
		t.Fatal("candidate did not install with appended suffix")
	}
	if len(installed) != 3 || installed[0].ID != "summary-installed" || installed[2].ID != "suffix" {
		t.Fatalf("installed history = %#v, want summary, initial context, suffix", installed)
	}
}

func TestInsertContextWindowHintFallbackUsesInitialContextBoundaryLikeRust(t *testing.T) {
	ctx := []compact.Item{
		{ID: "summary", Type: "message", Role: "user", Kind: "compaction_summary", Text: "summary", Created: fixedTime()},
		{ID: "u1", Type: "message", Role: "user", Text: "user", Created: fixedTime()},
	}
	hint := []compact.Item{{ID: "hint", Type: "message", Role: "developer", Text: "window", Created: fixedTime()}}
	got := insertContextWindowHint(ctx, hint, -1)
	if len(got) != 3 || got[0].ID != "summary" || got[1].ID != "hint" || got[2].ID != "u1" {
		t.Fatalf("fallback hint position = %#v, want hint before last real user message", got)
	}
}

func TestCompactionWindowSnapshotRestoresExactMaps(t *testing.T) {
	router := NewRuntimeRouter(RuntimeServices{})
	const threadID = "thread-window-snapshot"
	router.contextWindowMu.Lock()
	router.windowNumbers = map[string]uint64{threadID: 7}
	router.contextWindowIDs = map[string]string{threadID: "current-before"}
	router.firstContextWindowIDs = map[string]string{threadID: "first-before"}
	router.previousContextWindowIDs = map[string]string{threadID: "previous-before"}
	router.restoredWindows = map[string]bool{threadID: true}
	snapshot := router.captureAutoCompactWindowSnapshotLocked(threadID)
	router.windowNumbers[threadID] = 8
	router.contextWindowIDs[threadID] = "current-after"
	router.firstContextWindowIDs[threadID] = "first-after"
	router.previousContextWindowIDs[threadID] = "previous-after"
	router.restoredWindows[threadID] = false
	router.contextWindowMu.Unlock()

	router.restoreAutoCompactWindowSnapshot(threadID, snapshot)
	router.contextWindowMu.Lock()
	defer router.contextWindowMu.Unlock()
	if router.windowNumbers[threadID] != 7 || router.contextWindowIDs[threadID] != "current-before" || router.firstContextWindowIDs[threadID] != "first-before" || router.previousContextWindowIDs[threadID] != "previous-before" || !router.restoredWindows[threadID] {
		t.Fatalf("restored snapshot = %+v / maps %v %v %v %v", snapshot, router.windowNumbers, router.contextWindowIDs, router.firstContextWindowIDs, router.previousContextWindowIDs)
	}
}

func TestCompactionMetadataWritesNewContextWindowLikeRust(t *testing.T) {
	now := fixedTime()
	request := &compact.Request{Trigger: compact.TriggerManual, Reason: compact.ReasonUserRequested, Phase: compact.PhaseStandaloneTurn}
	ids := autoCompactWindowIDs{First: "first", Previous: "previous", Current: "current"}
	reward := &session.Record{ID: "thread-compaction-context-window", Items: []session.Item{{ID: "u1", Type: "message", Role: "user", Text: "u", CreatedAt: now}}}
	if err := applyCompactionRecordMetadata(reward, nil, &compact.Result{Status: compact.StatusCompleted, Summary: "s"}, request, &runtimeCompactRequest{ThreadID: string(reward.ID)}, now, nil, nil, compact.Policy{}, 200000, 3, ids, nil, ""); err != nil {
		t.Fatalf("applyCompactionRecordMetadata error = %v", err)
	}
	var got struct {
		WindowID string `json:"window_id"`
	}
	if err := json.Unmarshal(reward.Metadata.ContextWindow, &got); err != nil {
		t.Fatalf("ContextWindow JSON error = %v (%s)", err, reward.Metadata.ContextWindow)
	}
	if got.WindowID != "current" || stringFromAny(reward.Metadata.Extra["auto_compact_context_window_id"]) != "current" {
		t.Fatalf("compaction window metadata = %s extra=%#v", reward.Metadata.ContextWindow, reward.Metadata.Extra)
	}
	if gotNumber := intFromAny(reward.Metadata.Extra["auto_compact_window_number"]); gotNumber != 3 {
		t.Fatalf("compaction window number = %d, want 3 (extra=%#v)", gotNumber, reward.Metadata.Extra)
	}
}

func TestCompactionReferenceForkClearsHistoryBaseAndKeepsWindowLikeRust(t *testing.T) {
	now := fixedTime()
	parentID := session.ThreadID("thread-parent-compact-fork")
	childID := session.ThreadID("thread-child-compact-fork")
	store := session.NewStore(t.TempDir())
	cwd := t.TempDir()
	if err := store.Create(&session.Record{
		ID: parentID, SessionID: string(parentID), CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: cwd, Model: "gpt-5.4", HistoryMode: string(ThreadHistoryPaginated), AgentPath: "/root", Extra: map[string]any{}},
		Items: []session.Item{
			{ID: "parent-u1", Type: "message", Role: "user", Text: "parent message one", CreatedAt: now},
			{ID: "parent-a1", Type: "agent_message", Role: "assistant", Text: "parent answer one", CreatedAt: now},
		},
	}); err != nil {
		t.Fatal(err)
	}
	child, err := store.Fork(parentID, session.ForkOptions{NewID: childID, Mode: session.ForkAll})
	if err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter:  NewRouter(store),
		CompactRunner: &recordingCompactRunner{summary: "reference fork summary"},
		DefaultCWD:    cwd,
		Models:        model.NewModelService(model.NewStaticModelsManager(model.ModelsResponse{Models: []model.ModelInfo{{Slug: "gpt-5.4", ContextWindow: 200000}}})),
	})
	router.SetNotificationSink(NewNotificationBuffer())
	if _, err := router.compactThread(context.Background(), &runtimeCompactRequest{
		ThreadID: string(childID), TurnID: "turn-fork-compact", Trigger: compact.TriggerManual, Reason: compact.ReasonUserRequested, Phase: compact.PhaseStandaloneTurn,
		Model: "gpt-5.4", ReplacementModel: "gpt-5.4", WindowModel: "gpt-5.4", RemoteOnly: true,
		ReplacementParams: &turn.TurnStartParams{ThreadID: string(childID), Model: "gpt-5.4", CWD: cwd},
	}); err != nil {
		t.Fatalf("compactThread reference fork error = %v", err)
	}
	got, err := store.Read(childID, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.HistoryBase != nil || got.InheritedItems != 0 || got.InheritedTurns != 0 {
		t.Fatalf("compacted reference fork kept inherited base: base=%#v inherited=%d/%d", got.HistoryBase, got.InheritedItems, got.InheritedTurns)
	}
	if got.ForkedFromID != parentID {
		t.Fatalf("compacted reference fork lost ForkedFromID: %q", got.ForkedFromID)
	}
	joined := ""
	for _, item := range got.Items {
		joined += "\n" + item.Text
	}
	if !strings.Contains(joined, "reference fork summary") {
		t.Fatalf("compacted reference fork dropped summary: %s", joined)
	}
	if got.Metadata.Extra["history_base"] != nil || got.Metadata.Extra["last_inherited_turn_id"] != nil {
		t.Fatalf("compacted reference fork kept inherited metadata: %#v", got.Metadata.Extra)
	}
	if stringFromAny(got.Metadata.Extra["auto_compact_context_window_id"]) == "" {
		t.Fatalf("compacted reference fork lost current window: %#v", got.Metadata.Extra)
	}
	_ = child
}

func TestCompactionStaleCandidateDoesNotAdvanceWindowAndUsesFallbackLikeRust(t *testing.T) {
	now := fixedTime()
	store := session.NewStore(t.TempDir())
	const threadID = "thread-stale-fallback"
	if err := store.Create(&session.Record{
		ID: threadID, SessionID: threadID, CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-5.4", Extra: map[string]any{"history_notes": true, "token_budget": true}},
		Items: []session.Item{
			{ID: "u1", Type: "message", Role: "user", Text: "one", CreatedAt: now},
			{ID: "u2", Type: "message", Role: "user", Text: "two", CreatedAt: now},
		},
	}); err != nil {
		t.Fatal(err)
	}
	runner := &recordingCompactRunner{summary: "foreground fallback summary"}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store), CompactRunner: runner, DefaultCWD: t.TempDir(),
		Models: model.NewModelService(model.NewStaticModelsManager(model.ModelsResponse{Models: []model.ModelInfo{{Slug: "gpt-5.4", ContextWindow: 200000}}})),
		Config: config.NewConfigService(t.TempDir()),
	})
	router.SetNotificationSink(NewNotificationBuffer())
	history := []compact.Item{compactionTestItem("u1", "one"), compactionTestItem("u2", "two")}
	prefix := compact.CompactionPrefix{Generation: compact.HistoryVersion(history), Len: len(history)}
	candidate := &backgroundCompactionCandidate{
		Prefix: prefix,
		Result: &compact.Result{Status: compact.StatusCompleted, Summary: "stale candidate", NewHistory: []compact.Item{summaryCompactionItem("STALE")}},
	}
	if _, ok := installBackgroundCompactionCandidate([]compact.Item{compactionTestItem("changed", "rewritten")}, candidate, nil, 1); ok {
		t.Fatal("stale candidate was installed")
	}
	if got, ok := installBackgroundCompactionCandidate(nil, candidate, nil, 1); ok || len(got) != 0 {
		t.Fatalf("stale candidate installed=%v history=%#v", ok, got)
	}
	// A ready candidate from a replaced history is not consumed as the current
	// window: the foreground path runs, installs one new window, and the stale
	// summary never appears.
	state := router.threads.asyncCompactionState(threadID)
	state.mu.Lock()
	state.lastAttempt = &compactionAttemptKey{
		HistoryVersion: compact.HistoryVersion([]compact.Item{compactionTestItem("different", "old")}), PrefixLen: 1, ModelSlug: "gpt-5.4",
		CompactionHash: router.modelCompHash("gpt-5.4"), AuthOwnerGeneration: router.authOwnerRevisionSnapshot(),
	}
	state.resultCh = make(chan *backgroundCompactionCandidate, 1)
	state.resultCh <- candidate
	state.mu.Unlock()
	params := &runtimeCompactRequest{
		ThreadID: threadID, TurnID: "turn-stale", Trigger: compact.TriggerAuto, Reason: compact.ReasonTokenLimit, Phase: compact.PhaseMidTurn,
		Model: "gpt-5.4", ReplacementModel: "gpt-5.4", WindowModel: "gpt-5.4",
		ReplacementParams: &turn.TurnStartParams{ThreadID: threadID, Model: "gpt-5.4", CWD: t.TempDir()},
		History:           history,
	}
	before := router.windowNumberForThread(threadID)
	if _, _, err := router.compactThreadWithHistory(context.Background(), params, nil); err != nil {
		t.Fatalf("compactThreadWithHistory() error = %v", err)
	}
	if got := router.windowNumberForThread(threadID); got != before+1 {
		t.Fatalf("window number = %d, want single advance %d", got, before+1)
	}
	if runner.request == nil {
		t.Fatal("foreground fallback did not run")
	}
	after, err := store.Read(threadID, true, true)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(compactTextsForTest(compactItemsFromSessionItems(after.Items)), "\n")
	if strings.Contains(joined, "STALE") {
		t.Fatalf("stale candidate content installed: %s", joined)
	}
	if !strings.Contains(joined, "foreground fallback summary") {
		t.Fatalf("foreground fallback summary missing: %s", joined)
	}
}

func compactTextsForTest(items []compact.Item) []string {
	out := make([]string, 0, len(items))
	for i := range items {
		out = append(out, items[i].Text)
	}
	return out
}

func TestCompactionMutateErrorDoesNotPersistOrPolluteWindow(t *testing.T) {
	now := fixedTime()
	store := session.NewStore(t.TempDir())
	const threadID = "thread-mutate-error"
	original := &session.Record{
		ID: threadID, SessionID: threadID, CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{Extra: map[string]any{"keep": "yes"}},
		Items:    []session.Item{{ID: "u1", Type: "message", Role: "user", Text: "original", CreatedAt: now}},
	}
	if err := store.Create(original); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store)})
	router.contextWindowMu.Lock()
	router.windowNumbers = map[string]uint64{threadID: 4}
	router.contextWindowIDs = map[string]string{threadID: "before"}
	router.firstContextWindowIDs = map[string]string{threadID: "first"}
	router.previousContextWindowIDs = map[string]string{threadID: "prev"}
	router.restoredWindows = map[string]bool{threadID: true}
	router.contextWindowMu.Unlock()
	_, _, err := router.runtimeMutateThreadRecord(threadID, func(record *session.Record) (bool, error) {
		record.Items[0].Text = "mutated"
		return true, errors.New("boom")
	})
	if err == nil {
		t.Fatal("mutate error was swallowed")
	}
	after, err := store.Read(threadID, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if after.Items[0].Text != "original" || after.Metadata.Extra["keep"] != "yes" {
		t.Fatalf("failed mutation persisted partial change: %#v", after)
	}
}

func TestCompactionBuiltinAppendDoesNotOverwriteConcurrentSuffix(t *testing.T) {
	now := fixedTime()
	store := session.NewStore(t.TempDir())
	const threadID = "thread-concurrent-suffix"
	if err := store.Create(&session.Record{
		ID: threadID, SessionID: threadID, CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Items: []session.Item{{ID: "u1", Type: "message", Role: "user", Text: "one", CreatedAt: now}},
	}); err != nil {
		t.Fatal(err)
	}
	_, _, err := store.MutateRecord(threadID, func(record *session.Record) (bool, error) {
		record.Items = append(record.Items, session.Item{ID: "compacted", Type: "message", Role: "user", Text: "summary", CreatedAt: now})
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendItem(threadID, session.Item{ID: "suffix", Type: "message", Role: "user", Text: "suffix", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	got, err := store.Read(threadID, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Items) != 3 || got.Items[0].ID != "u1" || got.Items[1].ID != "compacted" || got.Items[2].ID != "suffix" {
		t.Fatalf("concurrent suffix lost: %#v", got.Items)
	}
}
