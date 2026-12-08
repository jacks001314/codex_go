package appserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/session"
	"codex_go/tool"
)

func newCommandSessionsTestRouter(t *testing.T, threadID string, featureOn bool) (*RuntimeRouter, *tool.UnifiedExecManager) {
	t.Helper()
	if !featureOn {
		return newCommandSessionsTestRouterWithFeature(t, threadID, nil)
	}
	enabled := true
	return newCommandSessionsTestRouterWithFeature(t, threadID, &enabled)
}

func newCommandSessionsTestRouterWithFeature(t *testing.T, threadID string, enabled *bool) (*RuntimeRouter, *tool.UnifiedExecManager) {
	t.Helper()
	store := session.NewStore(filepath.Join(t.TempDir(), "sessions"))
	now := time.Now().UTC()
	record := &session.Record{ID: session.ThreadID(threadID), SessionID: threadID, CreatedAt: now, UpdatedAt: now, RecencyAt: now}
	if err := store.Create(record); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	home := t.TempDir()
	if enabled != nil {
		contents := fmt.Sprintf("[features]\ncommand_sessions_world_state = %t\n", *enabled)
		if err := os.WriteFile(config.ConfigPath(home), []byte(contents), 0o600); err != nil {
			t.Fatalf("WriteFile config error = %v", err)
		}
	}
	manager := tool.NewUnifiedExecManager()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Config:       config.NewConfigService(home),
		UnifiedExec:  manager,
		DefaultCWD:   t.TempDir(),
	})
	return router, manager
}

func commandSessionsText(t *testing.T, item any) string {
	t.Helper()
	texts := messageInputTextsForRole([]any{item}, "developer")
	if len(texts) != 1 {
		t.Fatalf("developer texts = %#v, want one section", texts)
	}
	return texts[0]
}

// Rust's CommandSessionsState serde shape uses snake_case fields, a map keyed
// by the numeric session id, and capitalised lifecycle variants.
func TestCommandSessionsSnapshotUsesRustLineFormat(t *testing.T) {
	snapshot := newCommandSessionsSnapshot([]commandSessionSnapshot{{
		SessionID: 1000,
		Status:    commandSessionStatusRunning,
		InUse:     true,
	}})
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	const want = `{"sessions":{"1000":{"session_id":1000,"status":"Running","in_use":true}},"omitted":0,"polling_unavailable":false}`
	if string(encoded) != want {
		t.Fatalf("snapshot = %s, want %s", encoded, want)
	}

	// Legacy snapshots wrote lowercase lifecycle values; they stay readable and
	// normalize to the Rust variant names.
	decoded, ok := decodeCommandSessionsSnapshot([]byte(`{"sessions":{"1000":{"session_id":1000,"status":"running","in_use":true}},"omitted":0,"polling_unavailable":false}`))
	if !ok {
		t.Fatal("legacy lowercase snapshot was not decoded")
	}
	if got := decoded.Sessions["1000"].Status; got != commandSessionStatusRunning {
		t.Fatalf("decoded status = %q, want %q", got, commandSessionStatusRunning)
	}
}

func startCommandSessionsBackgroundProcess(t *testing.T, manager *tool.UnifiedExecManager, threadID string, seconds int) int {
	t.Helper()
	command := []string{"sh", "-c", fmt.Sprintf("sleep %d", seconds)}
	if runtime.GOOS == "windows" {
		command = []string{"powershell", "-NoProfile", "-Command", fmt.Sprintf("Start-Sleep -Seconds %d", seconds)}
	}
	result, err := manager.Exec(context.Background(), &tool.ShellRequest{
		Command:             command,
		UnifiedExecThreadID: threadID,
		YieldTimeMS:         250,
		CWD:                 t.TempDir(),
	}, "call-command-sessions")
	if err != nil {
		t.Fatalf("Exec() error = %v", err)
	}
	if result == nil || result.ProcessID == nil {
		t.Fatalf("Exec() result = %#v, want a retained session", result)
	}
	return *result.ProcessID
}

// TestCommandSessionsWorldStateTracksWithoutFlagLikeRust pins the default-on
// behavior retained by Rust #65746. A turn with no sessions and no prior
// section omits the section, a turn without write_stdin keeps reporting them
// and marks polling unavailable, and an emptied snapshot still clears the
// stale handles.
func TestCommandSessionsWorldStateTracksWithoutFlagLikeRust(t *testing.T) {
	const threadID = "thread-command-sessions-no-flag"
	router, manager := newCommandSessionsTestRouter(t, threadID, false)
	defer manager.TerminateAll(threadID)

	empty, err := router.commandSessionsWorldStateSection(threadID, "turn-no-flag", router.effectiveConfigForSessionTelemetry(), false, time.Now().UTC(), false)
	if err != nil {
		t.Fatalf("empty commandSessionsWorldStateSection() error = %v", err)
	}
	if empty.Item != nil {
		t.Fatalf("section with no sessions and no prior section was published: %#v", commandSessionsText(t, empty.Item))
	}

	processID := startCommandSessionsBackgroundProcess(t, manager, threadID, 30)
	published, err := router.commandSessionsWorldStateSection(threadID, "turn-no-flag", router.effectiveConfigForSessionTelemetry(), false, time.Now().UTC(), false)
	if err != nil {
		t.Fatalf("commandSessionsWorldStateSection() error = %v", err)
	}
	if published.Item == nil {
		t.Fatal("retained session was not tracked with the default feature setting")
	}
	text := commandSessionsText(t, published.Item)
	if !strings.Contains(text, "\nrunning "+strconv.Itoa(processID)) {
		t.Fatalf("command sessions text = %q, missing retained session", text)
	}
	if !strings.Contains(text, "write_stdin unavailable") {
		t.Fatalf("command sessions text = %q, missing polling-unavailable notice", text)
	}

	if !manager.TerminateProcess(threadID, processID) {
		t.Fatal("terminating the retained session failed")
	}
	cleared, err := router.commandSessionsWorldStateSection(threadID, "turn-no-flag", router.effectiveConfigForSessionTelemetry(), false, time.Now().UTC(), false)
	if err != nil {
		t.Fatalf("cleared commandSessionsWorldStateSection() error = %v", err)
	}
	if cleared.Item == nil {
		t.Fatal("cleared snapshot did not publish an update")
	}
	if got := commandSessionsText(t, cleared.Item); !strings.Contains(got, "\nnone") || strings.Contains(got, "\nrunning ") {
		t.Fatalf("cleared command sessions text = %q, want stale handles cleared", got)
	}
}

// Rust #65746 keeps unified exec sessions usable while allowing their
// world-state projection to be disabled.
func TestCommandSessionsWorldStateCanBeDisabledLikeRust(t *testing.T) {
	const threadID = "thread-command-sessions-disabled"
	disabled := false
	router, manager := newCommandSessionsTestRouterWithFeature(t, threadID, &disabled)
	processID := startCommandSessionsBackgroundProcess(t, manager, threadID, 30)
	defer manager.TerminateAll(threadID)

	result, err := router.commandSessionsWorldStateSection(threadID, "turn-disabled", router.effectiveConfigForSessionTelemetry(), true, time.Now().UTC(), false)
	if err != nil {
		t.Fatalf("commandSessionsWorldStateSection() error = %v", err)
	}
	if result.Item != nil {
		t.Fatalf("disabled command sessions section exposed process %d: %q", processID, commandSessionsText(t, result.Item))
	}
	if sessions := manager.CommandSessions(threadID); len(sessions) != 1 || sessions[0].SessionID != processID {
		t.Fatalf("disabled projection changed the live unified exec session: %#v", sessions)
	}
}

// Rust #59633: a dropped command handle stays visible with its lifecycle state,
// an unchanged snapshot is not re-appended, and the section reports when
// write_stdin is unavailable.
func TestCommandSessionsWorldStateRendersRetainedSessionsLikeRust(t *testing.T) {
	const threadID = "thread-command-sessions"
	router, manager := newCommandSessionsTestRouter(t, threadID, true)
	processID := startCommandSessionsBackgroundProcess(t, manager, threadID, 30)
	defer manager.TerminateAll(threadID)

	result, err := router.commandSessionsWorldStateSection(threadID, "turn-command-sessions", router.effectiveConfigForSessionTelemetry(), true, time.Now().UTC(), false)
	if err != nil {
		t.Fatalf("commandSessionsWorldStateSection() error = %v", err)
	}
	if result.Item == nil {
		t.Fatal("running retained session was not published")
	}
	text := commandSessionsText(t, result.Item)
	for _, want := range []string{
		"<command_sessions>",
		"\n" + "running " + strconv.Itoa(processID) + "\n",
		"</command_sessions>",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("command sessions text = %q, missing %q", text, want)
		}
	}

	again, err := router.commandSessionsWorldStateSection(threadID, "turn-command-sessions", router.effectiveConfigForSessionTelemetry(), true, time.Now().UTC(), false)
	if err != nil {
		t.Fatalf("second commandSessionsWorldStateSection() error = %v", err)
	}
	if again.Item != nil {
		t.Fatalf("unchanged snapshot re-emitted: %#v", commandSessionsText(t, again.Item))
	}

	unavailable, err := router.commandSessionsWorldStateSection(threadID, "turn-command-sessions", router.effectiveConfigForSessionTelemetry(), false, time.Now().UTC(), false)
	if err != nil {
		t.Fatalf("unavailable commandSessionsWorldStateSection() error = %v", err)
	}
	if unavailable.Item == nil {
		t.Fatal("polling-unavailable change was not published")
	}
	if got := commandSessionsText(t, unavailable.Item); !strings.Contains(got, "running "+strconv.Itoa(processID)+" | write_stdin unavailable") {
		t.Fatalf("polling-unavailable text = %q", got)
	}

	// Compaction starts a new window without the earlier fragment, so an
	// unchanged snapshot is re-rendered for the replacement context.
	forced, err := router.commandSessionsWorldStateSection(threadID, "turn-command-sessions", router.effectiveConfigForSessionTelemetry(), false, time.Now().UTC(), true)
	if err != nil {
		t.Fatalf("forced commandSessionsWorldStateSection() error = %v", err)
	}
	if forced.Item == nil {
		t.Fatal("compaction did not re-render the command sessions section")
	}
	if got, want := commandSessionsText(t, forced.Item), commandSessionsText(t, unavailable.Item); got != want {
		t.Fatalf("forced section = %q, want %q", got, want)
	}
}

// The snapshot keeps the lowest 16 session ids and reports the rest, and marks
// a session held by an interaction as in use (Rust CommandSessionsState::body).
func TestCommandSessionsWorldStateBodyLimitsLikeRust(t *testing.T) {
	sessions := make([]commandSessionSnapshot, 0, 18)
	for id := 1000; id < 1018; id++ {
		sessions = append(sessions, commandSessionSnapshot{SessionID: id, Status: commandSessionStatusRunning})
	}
	sessions[1].InUse = true
	kept, omitted := boundedCommandSessions(sessions)
	snapshot := newCommandSessionsSnapshot(kept)
	snapshot.Omitted = omitted
	body := renderCommandSessionsBody(snapshot)
	if !strings.Contains(body, "1001 (in use)") {
		t.Fatalf("in-use session body = %q", body)
	}
	if strings.Contains(body, "1016") {
		t.Fatalf("body kept more than 16 sessions: %q", body)
	}
	if !strings.Contains(body, "2 omitted") {
		t.Fatalf("omission notice = %q", body)
	}
	if strings.HasSuffix(body, "\n") {
		t.Fatalf("body must be trimmed like Rust: %q", body)
	}
}

// TestCommandSessionsBodyCondensesToOneLineLikeRust mirrors Rust #66229: ids are
// grouped by lifecycle state on one line, an in-use session carries `(in use)`
// instead of its own status line, and the omitted count and the polling notice
// append as bars after the groups.
func TestCommandSessionsBodyCondensesToOneLineLikeRust(t *testing.T) {
	snapshot := newCommandSessionsSnapshot([]commandSessionSnapshot{
		{SessionID: 1, Status: commandSessionStatusRunning, InUse: true},
		{SessionID: 2, Status: commandSessionStatusExited},
		{SessionID: 3, Status: commandSessionStatusRunning},
	})
	snapshot.PollingUnavailable = true
	if got, want := renderCommandSessionsBody(snapshot), "running 1 (in use) 3 | exited; poll to collect 2 | write_stdin unavailable"; got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
	empty := commandSessionsSnapshot{Sessions: map[string]commandSessionSnapshot{}}
	if got, want := renderCommandSessionsBody(empty), "none"; got != want {
		t.Fatalf("empty body = %q, want %q", got, want)
	}
	omitted := newCommandSessionsSnapshot([]commandSessionSnapshot{{SessionID: 4, Status: commandSessionStatusExited}})
	omitted.Omitted = 3
	if got, want := renderCommandSessionsBody(omitted), "exited; poll to collect 4 | 3 omitted"; got != want {
		t.Fatalf("omitted body = %q, want %q", got, want)
	}
}

// A retained session that exits without being polled reports its uncollected
// result, and an unchanged force=false snapshot stays silent.
func TestCommandSessionsWorldStateReportsExitedSessionLikeRust(t *testing.T) {
	const threadID = "thread-command-sessions-exited"
	router, manager := newCommandSessionsTestRouter(t, threadID, true)
	defer manager.TerminateAll(threadID)
	processID := startCommandSessionsBackgroundProcess(t, manager, threadID, 11)
	deadline := time.Now().Add(40 * time.Second)
	for {
		sessions := manager.CommandSessions(threadID)
		if len(sessions) == 1 && sessions[0].Exited {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %d never reported exited: %#v", processID, sessions)
		}
		time.Sleep(50 * time.Millisecond)
	}
	result, err := router.commandSessionsWorldStateSection(threadID, "turn-command-sessions-exited", router.effectiveConfigForSessionTelemetry(), true, time.Now().UTC(), false)
	if err != nil {
		t.Fatalf("commandSessionsWorldStateSection() error = %v", err)
	}
	if result.Item == nil {
		t.Fatal("exited retained session was not published")
	}
	if got := commandSessionsText(t, result.Item); !strings.Contains(got, "exited; poll to collect "+strconv.Itoa(processID)) {
		t.Fatalf("exited session text = %q", got)
	}
}

// Turning the feature off still clears handles the model already saw (Rust
// #65746 DisabledCommandSessionsState), even while a live session remains.
func TestCommandSessionsWorldStateClearsStaleHandlesLikeRust(t *testing.T) {
	const threadID = "thread-command-sessions-stale"
	disabled := false
	router, manager := newCommandSessionsTestRouterWithFeature(t, threadID, &disabled)
	processID := startCommandSessionsBackgroundProcess(t, manager, threadID, 30)
	defer manager.TerminateAll(threadID)
	record, err := router.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil {
		t.Fatalf("threadRecord() error = %v", err)
	}
	state, err := session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		t.Fatalf("DecodeWorldState() error = %v", err)
	}
	stale, err := json.Marshal(newCommandSessionsSnapshot([]commandSessionSnapshot{{SessionID: 1000, Status: commandSessionStatusRunning}}))
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	state.CommandSessions = stale
	record.Metadata.WorldState, err = session.EncodeWorldState(state)
	if err != nil {
		t.Fatalf("EncodeWorldState() error = %v", err)
	}
	if err := router.runtimeSaveThreadRecord(record); err != nil {
		t.Fatalf("runtimeSaveThreadRecord() error = %v", err)
	}

	result, err := router.commandSessionsWorldStateSection(threadID, "turn-command-sessions-stale", router.effectiveConfigForSessionTelemetry(), true, time.Now().UTC(), false)
	if err != nil {
		t.Fatalf("commandSessionsWorldStateSection() error = %v", err)
	}
	if result.Item == nil {
		t.Fatal("stale handles were not cleared")
	}
	text := commandSessionsText(t, result.Item)
	if !strings.Contains(text, "\nnone\n") || strings.Contains(text, "1000") || strings.Contains(text, strconv.Itoa(processID)) {
		t.Fatalf("cleared command sessions text = %q", text)
	}

	again, err := router.commandSessionsWorldStateSection(threadID, "turn-command-sessions-stale", router.effectiveConfigForSessionTelemetry(), true, time.Now().UTC(), false)
	if err != nil {
		t.Fatalf("second commandSessionsWorldStateSection() error = %v", err)
	}
	if again.Item != nil {
		t.Fatal("cleared snapshot was published twice")
	}
}
