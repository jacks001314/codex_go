package appserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/rollout"
	"codex_go/session"
)

type externalAgentImportSyncFixture struct {
	t          *testing.T
	home       string
	repo       string
	store      *session.Store
	router     *RuntimeRouter
	sourcePath string
}

func newExternalAgentImportSyncFixture(t *testing.T) *externalAgentImportSyncFixture {
	t.Helper()
	home := t.TempDir()
	repo := filepath.Join(home, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	fixture := &externalAgentImportSyncFixture{
		t:          t,
		home:       home,
		repo:       repo,
		store:      session.NewStore(filepath.Join(home, "sessions-store")),
		sourcePath: filepath.Join(home, "source.jsonl"),
	}
	fixture.router = NewDefaultRuntimeRouter(fixture.store, home)
	fixture.writeSource(fixture.sourcePath, [][2]string{{"user", "original external message"}})
	return fixture
}

func (f *externalAgentImportSyncFixture) writeSource(path string, messages [][2]string) {
	f.t.Helper()
	var raw []byte
	for index, message := range messages {
		row, err := json.Marshal(map[string]any{
			"type":      message[0],
			"cwd":       f.repo,
			"timestamp": time.Date(2026, 8, 1, 1, index, 0, 0, time.UTC).Format(time.RFC3339),
			"message":   map[string]any{"content": message[1]},
		})
		if err != nil {
			f.t.Fatal(err)
		}
		raw = append(raw, row...)
		raw = append(raw, '\n')
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *externalAgentImportSyncFixture) appendSource(path string, role string, text string) {
	f.t.Helper()
	row, err := json.Marshal(map[string]any{
		"type": role, "cwd": f.repo, "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"message": map[string]any{"content": text},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := file.Write(append(row, '\n')); err != nil {
		_ = file.Close()
		f.t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		f.t.Fatal(err)
	}
}

func (f *externalAgentImportSyncFixture) importPaths(paths ...string) config.ExternalAgentConfigImportTypeResult {
	f.t.Helper()
	details := config.NewMigrationDetails()
	for _, path := range paths {
		details.Sessions = append(details.Sessions, config.SessionMigration{Path: path, CWD: f.repo})
	}
	results := f.router.importExternalAgentSessions(&config.ExternalAgentConfigImportParams{
		MigrationItems: []config.ExternalAgentConfigMigrationItem{{ItemType: config.MigrationSessions, Details: details}},
	})
	if len(results) != 1 {
		f.t.Fatalf("session import results = %#v", results)
	}
	return results[0]
}

func (f *externalAgentImportSyncFixture) importOne(path string) string {
	f.t.Helper()
	result := f.importPaths(path)
	if len(result.Failures) != 0 || len(result.Successes) != 1 || result.Successes[0].Target == nil {
		f.t.Fatalf("session import result = %#v", result)
	}
	return *result.Successes[0].Target
}

func (f *externalAgentImportSyncFixture) assertDeferred(path string, ledgerBefore []byte) {
	f.t.Helper()
	result := f.importPaths(path)
	if len(result.Successes) != 0 || len(result.Failures) != 0 {
		f.t.Fatalf("deferred import result = %#v", result)
	}
	ledgerAfter, err := os.ReadFile(filepath.Join(f.home, externalSessionImportLedgerFileForTest))
	if err != nil {
		f.t.Fatal(err)
	}
	if string(ledgerAfter) != string(ledgerBefore) {
		f.t.Fatalf("deferred import changed ledger\nbefore=%s\nafter=%s", ledgerBefore, ledgerAfter)
	}
}

func (f *externalAgentImportSyncFixture) record(threadID string) *session.Record {
	f.t.Helper()
	record, err := f.store.Read(session.ThreadID(threadID), true, true)
	if err != nil {
		f.t.Fatal(err)
	}
	return record
}

func assertExternalTranscript(t *testing.T, record *session.Record, expected [][2]string) {
	t.Helper()
	var actual [][2]string
	markers := 0
	for _, item := range record.Items {
		if isExternalAgentImportMarker(&item) {
			markers++
			continue
		}
		if hidden, _ := item.Metadata["hiddenFromThread"].(bool); hidden {
			continue
		}
		actual = append(actual, [2]string{item.Role, item.Text})
	}
	if len(actual) != len(expected) {
		t.Fatalf("transcript = %#v, want %#v", actual, expected)
	}
	for index := range expected {
		if actual[index] != expected[index] {
			t.Fatalf("transcript = %#v, want %#v", actual, expected)
		}
	}
	if markers != 1 {
		t.Fatalf("import marker count = %d, want 1", markers)
	}
}

const externalSessionImportLedgerFileForTest = "external_agent_session_imports.json"

func TestExternalAgentImportSyncColdExactPrefixAppendsSuffixToSameThreadAndCheckpoints(t *testing.T) {
	fixture := newExternalAgentImportSyncFixture(t)
	original := fixture.importOne(fixture.sourcePath)
	fixture.appendSource(fixture.sourcePath, "assistant", "late external assistant reply")

	if appended := fixture.importOne(fixture.sourcePath); appended != original {
		t.Fatalf("appended target = %q, want %q", appended, original)
	}
	page, err := fixture.store.List(session.ListOptions{PageSize: 10, IncludeHistory: true})
	if err != nil || len(page.Records) != 1 {
		t.Fatalf("threads = %+v err=%v", page, err)
	}
	assertExternalTranscript(t, fixture.record(original), [][2]string{
		{"user", "original external message"},
		{"assistant", "late external assistant reply"},
	})
	_, currentHash, err := config.ExternalSessionContentSHA256(fixture.sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	mapping, err := config.FindExternalSessionImport(fixture.home, fixture.sourcePath)
	if err != nil || !mapping.Found || mapping.Ambiguous || mapping.ImportedThreadID != original || mapping.SourceContentSHA256 != currentHash {
		t.Fatalf("checkpoint mapping = %#v err=%v", mapping, err)
	}
}

func TestExternalAgentImportSyncConcurrentChangedSessionsCheckpointWithoutLostUpdate(t *testing.T) {
	fixture := newExternalAgentImportSyncFixture(t)
	secondPath := filepath.Join(fixture.home, "second.jsonl")
	fixture.writeSource(secondPath, [][2]string{{"user", "second original external message"}})
	initial := fixture.importPaths(fixture.sourcePath, secondPath)
	if len(initial.Failures) != 0 || len(initial.Successes) != 2 {
		t.Fatalf("initial imports = %#v", initial)
	}
	wantTargets := []string{*initial.Successes[0].Target, *initial.Successes[1].Target}
	sort.Strings(wantTargets)
	fixture.appendSource(fixture.sourcePath, "assistant", "late external assistant reply")
	fixture.appendSource(secondPath, "assistant", "second late external assistant reply")

	var wg sync.WaitGroup
	var mu sync.Mutex
	var targets []string
	for _, path := range []string{fixture.sourcePath, secondPath} {
		path := path
		wg.Add(1)
		go func() {
			defer wg.Done()
			result := fixture.importPaths(path)
			if len(result.Failures) != 0 || len(result.Successes) != 1 || result.Successes[0].Target == nil {
				fixture.t.Errorf("changed import %s = %#v", path, result)
				return
			}
			mu.Lock()
			targets = append(targets, *result.Successes[0].Target)
			mu.Unlock()
		}()
	}
	wg.Wait()
	sort.Strings(targets)
	if len(targets) != 2 || targets[0] != wantTargets[0] || targets[1] != wantTargets[1] {
		t.Fatalf("appended targets = %#v, want %#v", targets, wantTargets)
	}
	for _, path := range []string{fixture.sourcePath, secondPath} {
		_, currentHash, err := config.ExternalSessionContentSHA256(path)
		if err != nil {
			t.Fatal(err)
		}
		mapping, err := config.FindExternalSessionImport(fixture.home, path)
		if err != nil || mapping.SourceContentSHA256 != currentHash {
			t.Fatalf("mapping for %s = %#v err=%v", path, mapping, err)
		}
	}
}

func TestExternalAgentImportSyncActiveTargetIsDeferredWithoutCheckpoint(t *testing.T) {
	fixture := newExternalAgentImportSyncFixture(t)
	original := fixture.importOne(fixture.sourcePath)
	ledgerBefore, err := os.ReadFile(filepath.Join(fixture.home, externalSessionImportLedgerFileForTest))
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.router.services.ThreadRouter.retainLiveThread(fixture.record(original)); err != nil {
		t.Fatal(err)
	}
	defer fixture.router.services.ThreadRouter.releaseLiveThreads([]session.ThreadID{session.ThreadID(original)})
	fixture.router.requireThreadStatus().UpsertThread(original, false)
	fixture.appendSource(fixture.sourcePath, "user", "later external user message")

	fixture.assertDeferred(fixture.sourcePath, ledgerBefore)
	assertExternalTranscript(t, fixture.record(original), [][2]string{{"user", "original external message"}})
}

func TestExternalAgentImportSyncColdDivergedTargetIsDeferredWithoutCheckpoint(t *testing.T) {
	fixture := newExternalAgentImportSyncFixture(t)
	original := fixture.importOne(fixture.sourcePath)
	native := []session.Item{
		{ID: "native-user", Type: "user_message", Role: "user", Text: "native Codex message", CreatedAt: time.Now().UTC()},
		{ID: "native-assistant", Type: "assistant_message", Role: "assistant", Text: "native Codex answer", CreatedAt: time.Now().UTC()},
	}
	if _, err := fixture.store.AppendItems(session.ThreadID(original), native); err != nil {
		t.Fatal(err)
	}
	ledgerBefore, err := os.ReadFile(filepath.Join(fixture.home, externalSessionImportLedgerFileForTest))
	if err != nil {
		t.Fatal(err)
	}
	fixture.appendSource(fixture.sourcePath, "user", "later external user message")

	fixture.assertDeferred(fixture.sourcePath, ledgerBefore)
	assertExternalTranscript(t, fixture.record(original), [][2]string{
		{"user", "original external message"},
		{"user", "native Codex message"},
		{"assistant", "native Codex answer"},
	})
}

func TestExternalAgentImportSyncChangedHashWithEqualTranscriptIsDeferredWithoutCheckpoint(t *testing.T) {
	fixture := newExternalAgentImportSyncFixture(t)
	original := fixture.importOne(fixture.sourcePath)
	ledgerBefore, err := os.ReadFile(filepath.Join(fixture.home, externalSessionImportLedgerFileForTest))
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(fixture.sourcePath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("\n"); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	fixture.assertDeferred(fixture.sourcePath, ledgerBefore)
	assertExternalTranscript(t, fixture.record(original), [][2]string{{"user", "original external message"}})
}

func TestExternalAgentImportSyncAmbiguousLegacyTargetsAreDeferredWithoutCheckpoint(t *testing.T) {
	fixture := newExternalAgentImportSyncFixture(t)
	original := fixture.importOne(fixture.sourcePath)
	ledgerPath := filepath.Join(fixture.home, externalSessionImportLedgerFileForTest)
	raw, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	var ledger struct {
		Records []map[string]any `json:"records"`
	}
	if err := json.Unmarshal(raw, &ledger); err != nil {
		t.Fatal(err)
	}
	duplicate := make(map[string]any, len(ledger.Records[0]))
	for key, value := range ledger.Records[0] {
		duplicate[key] = value
	}
	duplicate["imported_thread_id"] = "01800000-0001-7000-8000-000000000001"
	ledger.Records = append(ledger.Records, duplicate)
	ambiguous, err := json.MarshalIndent(ledger, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	ambiguous = append(ambiguous, '\n')
	if err := os.WriteFile(ledgerPath, ambiguous, 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.appendSource(fixture.sourcePath, "user", "later external user message")
	ledgerBefore, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}

	fixture.assertDeferred(fixture.sourcePath, ledgerBefore)
	assertExternalTranscript(t, fixture.record(original), [][2]string{{"user", "original external message"}})
}

func (f *externalAgentImportSyncFixture) appendSummary(text string) {
	f.t.Helper()
	rows := []map[string]any{
		{"type": "system", "subtype": "compact_boundary"},
		{
			"type": "user", "cwd": f.repo, "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
			"isCompactSummary": true, "message": map[string]any{"content": text},
		},
	}
	var raw []byte
	for _, row := range rows {
		encoded, err := json.Marshal(row)
		if err != nil {
			f.t.Fatal(err)
		}
		raw = append(raw, encoded...)
		raw = append(raw, '\n')
	}
	file, err := os.OpenFile(f.sourcePath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := file.Write(raw); err != nil {
		_ = file.Close()
		f.t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		f.t.Fatal(err)
	}
}

func TestExternalAgentImportSyncCompactionsPreserveScrollbackAndResumeFromLatestSummary(t *testing.T) {
	fixture := newExternalAgentImportSyncFixture(t)
	fixture.appendSource(fixture.sourcePath, "assistant", "old assistant")
	fixture.appendSummary("first summary")
	original := fixture.importOne(fixture.sourcePath)
	fixture.appendSource(fixture.sourcePath, "user", "second user")
	fixture.appendSource(fixture.sourcePath, "assistant", "second assistant")
	fixture.appendSummary("latest summary")
	fixture.appendSource(fixture.sourcePath, "user", "later user")
	fixture.appendSource(fixture.sourcePath, "assistant", "late assistant")
	if appended := fixture.importOne(fixture.sourcePath); appended != original {
		t.Fatalf("appended target = %q, want %q", appended, original)
	}
	record := fixture.record(original)
	// Verify the public turns helper sees each compaction as one display message.
	if turns := turnsFromRecord(record); len(turns) != 5 {
		t.Fatalf("display turns = %d, want 5: %#v", len(turns), turns)
	}
	assertExternalTranscript(t, record, [][2]string{
		{"user", "original external message"},
		{"assistant", "old assistant"},
		{"user", "first summary"},
		{"user", "second user"},
		{"assistant", "second assistant"},
		{"user", "latest summary"},
		{"user", "later user"},
		{"assistant", "late assistant"},
	})
	modelHistory := session.InputItemsFromRecord(record, &session.HistoryBuildOptions{IncludeToolOutputs: true})
	if len(modelHistory) != 3 {
		t.Fatalf("model history len = %d, want latest summary + later user + assistant: %#v", len(modelHistory), modelHistory)
	}
	raw, _ := json.Marshal(modelHistory[0])
	if !strings.Contains(string(raw), "latest summary") || !strings.Contains(string(raw), `"content_item_kinds":["compaction.summary"]`) || !strings.Contains(string(raw), `"provenance":{"hook":false,"type":"harness"}`) {
		t.Fatalf("model summary payload = %s", raw)
	}
	joined, _ := json.Marshal(modelHistory)
	for _, omitted := range []string{"original external message", "old assistant", "first summary", "second user", "second assistant"} {
		if strings.Contains(string(joined), omitted) {
			t.Fatalf("model history replayed old input %q: %s", omitted, joined)
		}
	}
	if record.Metadata.Extra["auto_compact_window_number"] != float64(2) && record.Metadata.Extra["auto_compact_window_number"] != uint64(2) && record.Metadata.Extra["auto_compact_window_number"] != int64(2) {
		t.Fatalf("window number = %#v, want 2", record.Metadata.Extra["auto_compact_window_number"])
	}
	path, err := fixture.router.services.ThreadRouter.findThreadRolloutPath(session.ThreadID(original), false)
	if err != nil {
		t.Fatal(err)
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	var compactRows []rollout.Line
	for _, line := range lines {
		if line.Type == "compacted" {
			compactRows = append(compactRows, line)
		}
	}
	if len(compactRows) != 2 {
		t.Fatalf("compacted rows = %d, want 2", len(compactRows))
	}
	for i, line := range compactRows {
		var fields map[string]any
		if err := json.Unmarshal(line.Payload, &fields); err != nil {
			t.Fatal(err)
		}
		if fields["message"] != "" || fields["window_number"] == nil || fields["resume_metadata"] != nil {
			t.Fatalf("imported compacted row %d = %#v", i, fields)
		}
	}
	tokenCounts := 0
	for _, line := range lines {
		if line.Type == "event_msg" && strings.Contains(string(line.Payload), `"type":"token_count"`) {
			tokenCounts++
		}
	}
	if tokenCounts < 2 {
		t.Fatalf("token_count rows = %d, want initial and appended counts", tokenCounts)
	}
}

func TestExternalAgentImportSyncLegacyTargetAppendsNewCheckpointSummary(t *testing.T) {
	fixture := newExternalAgentImportSyncFixture(t)
	original := fixture.importOne(fixture.sourcePath)

	// Retrofit the target to the old importer shape: plain summary message, no
	// import checkpoint or compaction marker. Its uncompacted prefix still
	// counts toward a legacy window.
	legacy := fixture.record(original)
	legacy.Items = []session.Item{
		{ID: "old-user", Type: "message", Role: "user", Text: "original external message", CreatedAt: time.Now().UTC()},
		{ID: "old-answer", Type: "agent_message", Role: "assistant", Text: "an old answer that still counts toward the legacy window", CreatedAt: time.Now().UTC()},
		{ID: "old-summary", Type: "message", Role: "user", Text: "legacy summary", CreatedAt: time.Now().UTC()},
	}
	if err := fixture.store.Save(legacy); err != nil {
		t.Fatal(err)
	}
	path, err := fixture.router.services.ThreadRouter.findThreadRolloutPath(session.ThreadID(original), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := fixture.router.services.ThreadRouter.createThreadRollout(legacy, legacy.CreatedAt); err != nil {
		t.Fatal(err)
	}

	// The source now carries a verified checkpoint summary and a new answer.
	var body strings.Builder
	rows := []map[string]any{
		{"type": "user", "cwd": fixture.repo, "timestamp": "2026-08-01T01:00:00Z", "message": map[string]any{"content": "original external message"}},
		{"type": "assistant", "cwd": fixture.repo, "timestamp": "2026-08-01T01:00:01Z", "message": map[string]any{"content": "an old answer that still counts toward the legacy window"}},
		{"type": "system", "subtype": "compact_boundary"},
		{"type": "user", "cwd": fixture.repo, "timestamp": "2026-08-01T01:00:02Z", "isCompactSummary": true, "message": map[string]any{"content": "legacy summary"}},
		{"type": "assistant", "cwd": fixture.repo, "timestamp": "2026-08-01T01:00:03Z", "message": map[string]any{"content": "new answer"}},
	}
	for _, row := range rows {
		encoded, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		body.Write(encoded)
		body.WriteByte('\n')
	}
	if err := os.WriteFile(fixture.sourcePath, []byte(body.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if appended := fixture.importOne(fixture.sourcePath); appended != original {
		t.Fatalf("appended target = %q, want %q", appended, original)
	}
	cold := fixture.record(original)
	var visible [][2]string
	for _, item := range cold.Items {
		if hidden, _ := item.Metadata["hiddenFromThread"].(bool); hidden {
			continue
		}
		if isExternalAgentImportMarker(&item) {
			continue
		}
		visible = append(visible, [2]string{item.Role, item.Text})
	}
	wantVisible := [][2]string{
		{"user", "original external message"},
		{"assistant", "an old answer that still counts toward the legacy window"},
		{"user", "legacy summary"},
		{"assistant", "new answer"},
	}
	if len(visible) != len(wantVisible) {
		t.Fatalf("legacy target transcript = %#v, want %#v", visible, wantVisible)
	}
	for i := range wantVisible {
		if visible[i] != wantVisible[i] {
			t.Fatalf("legacy target transcript = %#v, want %#v", visible, wantVisible)
		}
	}
	// Rust append never re-adds the import marker to an existing target.
	for _, item := range cold.Items {
		if isExternalAgentImportMarker(&item) {
			t.Fatalf("legacy target gained an import marker: %#v", item)
		}
	}
	for i := range cold.Items {
		if session.ImportedCompactionMarker(&cold.Items[i]) {
			t.Fatalf("legacy target summary unexpectedly carries a cut marker: %#v", cold.Items[i])
		}
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	// The legacy target already carries the plain summary, so only the new
	// answer is appended and no checkpoint is synthesized (Rust append_tests.rs
	// appending_to_a_legacy_import_counts_its_uncompacted_prefix).
	for _, line := range lines {
		if line.Type == "compacted" {
			t.Fatalf("legacy target unexpectedly gained a checkpoint: %s", line.Payload)
		}
	}
	// Legacy target kept its uncompacted prefix, so the recomputed usage must
	// include it, matching Rust append_tests.rs
	// appending_to_a_legacy_import_counts_its_uncompacted_prefix.
	info := rollout.ExternalAgentImportTokenCount(lines)
	usage, _ := info["last_token_usage"].(map[string]any)
	total, _ := usage["total_tokens"].(int64)
	if total == 0 {
		if f, ok := usage["total_tokens"].(float64); ok {
			total = int64(f)
		}
	}
	summaryBytes := len("legacy summary")
	newAnswerBytes := len("new answer")
	prefixBytes := len("original external message") + len("an old answer that still counts toward the legacy window")
	want := int64((summaryBytes + newAnswerBytes + prefixBytes + 3) / 4)
	if total != want {
		t.Fatalf("recomputed tokens = %d, want %d (info=%#v)", total, want, info)
	}
}

func TestExternalAgentAppendPlanMatchesLegacyTargetAndRejectsBadCheckpoints(t *testing.T) {
	oldTarget := []session.Item{
		{ID: "u1", Type: "message", Role: "user", Text: "old user request"},
		{ID: "a1", Type: "agent_message", Role: "assistant", Text: "old answer"},
		{ID: "s1", Type: "message", Role: "user", Text: "summary"},
	}
	importSummary := func(window uint64, text string, marker bool) session.Item {
		metadata := map[string]any{
			"externalImportWindowNumber": window,
			"hiddenFromThread":           true,
			"compaction_output":          true,
		}
		if marker {
			metadata["externalImportCompaction"] = true
		}
		return session.Item{ID: "summary-model", Type: "message", Role: "user", Text: text, Metadata: metadata}
	}
	source := []session.Item{
		{ID: "u1", Type: "message", Role: "user", Text: "old user request"},
		{ID: "a1", Type: "agent_message", Role: "assistant", Text: "old answer"},
		{ID: "summary-display", Type: "user_message", Role: "user", Text: "summary", Metadata: map[string]any{"displayOnly": true, "kind": "compaction_summary"}},
		importSummary(1, "summary", true),
		{ID: "new-answer", Type: "agent_message", Role: "assistant", Text: "new answer"},
	}
	suffix, ok := externalAgentAppendPlan(source, oldTarget)
	if !ok {
		t.Fatal("legacy target with plain summary should append against a checked source summary")
	}
	var texts []string
	for _, item := range suffix {
		texts = append(texts, item.Text)
	}
	if strings.Join(texts, "|") != "new answer" {
		t.Fatalf("suffix = %#v, want only new answer (legacy summary already present)", texts)
	}
	// Without the summary in the target, the suffix starts at the display
	// summary that precedes the verified model checkpoint.
	shorter := oldTarget[:2]
	suffix, ok = externalAgentAppendPlan(source, shorter)
	if !ok {
		t.Fatal("target without summary should append the summary pair and new answer")
	}
	texts = texts[:0]
	for _, item := range suffix {
		texts = append(texts, item.Text)
	}
	if strings.Join(texts, "|") != "summary|summary|new answer" {
		t.Fatalf("suffix = %#v, want display summary, model summary and new answer", texts)
	}
	// A checkpointed target with the wrong window must be refused.
	wrongWindow := append([]session.Item{}, oldTarget...)
	wrongWindow[2] = importSummary(2, "summary", true)
	if _, ok := externalAgentAppendPlan(source, wrongWindow); ok {
		t.Fatal("wrong checkpoint window must be refused")
	}
	// A target carrying an imported cut marker at a source position without a
	// checkpoint must be refused (cannot silently drop model history).
	markedTarget := append([]session.Item{}, oldTarget...)
	markedTarget[2] = importSummary(1, "summary", true)
	uncheckedSource := append([]session.Item{}, source[:3]...)
	if _, ok := externalAgentAppendPlan(uncheckedSource, markedTarget); ok {
		t.Fatal("source with no checkpoint must refuse a checkpointed target")
	}
	// A target with an imported marker at a plain source position is refused.
	targetWithMarkerOnly := append([]session.Item{}, oldTarget...)
	targetWithMarkerOnly[2] = importSummary(1, "summary", false)
	if _, ok := externalAgentAppendPlan(uncheckedSource, targetWithMarkerOnly); ok {
		t.Fatal("plain source must refuse a target carrying an imported cut marker")
	}
}
