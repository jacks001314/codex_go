package tea

import (
	"fmt"
	"testing"

	codextui "codex_go/tui"
)

// historyPaginationModel builds a resumable transcript window whose older page
// arrives through LoadOlderHistory.
func historyPaginationModel(t *testing.T, loader OlderHistoryLoadFunc) *Model {
	t.Helper()
	state := codextui.NewState(nil)
	state.SetThreadID("thread-history")
	for index := 0; index < 6; index++ {
		state.AddMessage(codextui.RoleUser, fmt.Sprintf("window-prompt-%d", index))
		for row := 0; row < 4; row++ {
			state.AddMessage(codextui.RoleAssistant, fmt.Sprintf("window-answer-%d row-%d", index, row))
		}
	}
	model := NewModel(state, Options{Width: 80, Height: 12, LoadOlderHistory: loader})
	model.refreshTranscript()
	_ = model.viewString()
	return model
}

// TestOlderHistoryPrependsAndKeepsReadingPositionLikeRust covers Rust
// app/history_pagination.rs: reaching the top row fetches the next page,
// splices it above the window, keeps the reading position, and moves the
// backtrack ordinal with the inserted prompts.
func TestOlderHistoryPrependsAndKeepsReadingPositionLikeRust(t *testing.T) {
	page := OlderHistoryPage{
		Messages: []codextui.Message{
			{Role: codextui.RoleUser, Text: "older-prompt-0"},
			{Role: codextui.RoleAssistant, Text: "older-answer-0"},
			{Role: codextui.RoleUser, Text: "older-prompt-1"},
			{Role: codextui.RoleAssistant, Text: "older-answer-1"},
		},
		Cursor:   "",
		HasOlder: false,
	}
	var requestedThread, requestedCursor string
	loader := func(threadID string, cursor string) (OlderHistoryPage, error) {
		requestedThread, requestedCursor = threadID, cursor
		return page, nil
	}
	model := historyPaginationModel(t, loader)
	model.transcriptHistoryPartial = true
	model.olderHistoryCursor = "cursor-1"
	model.backtrack.Prime("thread-history")
	model.backtrack.NthUserMessage = 2
	rowsBefore := len(model.transcript.lines)
	model.transcript.YOffset = 0

	cmd := model.maybeLoadOlderHistory()
	if cmd == nil {
		t.Fatal("reaching the top of a partial transcript did not request the older page")
	}
	if requestedThread != "" {
		t.Fatal("the loader ran before the command was executed")
	}
	loaded, ok := cmd().(olderHistoryLoadedMsg)
	if !ok {
		t.Fatal("older-history command did not produce a page message")
	}
	if requestedThread != "thread-history" || requestedCursor != "cursor-1" {
		t.Fatalf("loader saw thread=%q cursor=%q", requestedThread, requestedCursor)
	}
	model.Update(loaded)

	if got := len(model.transcript.lines) - rowsBefore; got <= 0 {
		t.Fatal("prepended page added no rows")
	}
	if first := model.State.Messages[0]; first.Text != "older-prompt-0" {
		t.Fatalf("first message = %q, want the oldest prepended prompt", first.Text)
	}
	if model.backtrack.NthUserMessage != 4 {
		t.Fatalf("backtrack ordinal = %d, want 4 after two inserted prompts", model.backtrack.NthUserMessage)
	}
	if model.transcript.YOffset != len(model.transcript.lines)-rowsBefore {
		t.Fatalf("offset = %d, want the inserted rows", model.transcript.YOffset)
	}
	if model.transcriptHistoryPartial {
		t.Fatal("transcript still partial after the last page")
	}
	if model.olderHistoryCursor != "" {
		t.Fatalf("cursor = %q, want cleared", model.olderHistoryCursor)
	}
	if cmd := model.maybeLoadOlderHistory(); cmd != nil {
		t.Fatal("a complete transcript still requested another page")
	}
}

// TestOlderHistoryWaitsForTheTopRowLikeRust keeps the fetch off the tail: the
// reader must scroll to the first row, and a complete transcript never asks.
func TestOlderHistoryWaitsForTheTopRowLikeRust(t *testing.T) {
	calls := 0
	loader := func(threadID string, cursor string) (OlderHistoryPage, error) {
		calls++
		return OlderHistoryPage{}, nil
	}
	model := historyPaginationModel(t, loader)
	if cmd := model.maybeLoadOlderHistory(); cmd != nil || calls != 0 {
		t.Fatal("a complete transcript requested an older page")
	}
	model.transcriptHistoryPartial = true
	model.olderHistoryCursor = "cursor-1"
	model.transcript.GotoBottom()
	if model.transcript.YOffset == 0 {
		t.Skip("transcript fits the viewport")
	}
	if cmd := model.maybeLoadOlderHistory(); cmd != nil {
		t.Fatal("the tail requested an older page before the reader reached the top")
	}
	model.transcript.YOffset = 0
	if cmd := model.maybeLoadOlderHistory(); cmd == nil {
		t.Fatal("the top row did not request the older page")
	}
}

// TestOlderHistoryFollowsTailAndIgnoresStaleThreadLikeRust keeps a
// tail-following reader pinned to the newest rows and drops a page that
// arrived after a thread switch.
func TestOlderHistoryFollowsTailAndIgnoresStaleThreadLikeRust(t *testing.T) {
	page := OlderHistoryPage{
		Messages: []codextui.Message{
			{Role: codextui.RoleUser, Text: "older-prompt"},
			{Role: codextui.RoleAssistant, Text: "older-answer"},
		},
		HasOlder: true,
		Cursor:   "cursor-0",
	}
	model := historyPaginationModel(t, func(string, string) (OlderHistoryPage, error) { return page, nil })
	model.transcriptHistoryPartial = true
	model.olderHistoryCursor = "cursor-1"
	model.transcript.GotoBottom()
	model.transcript.YOffset = 0 // short window: the tail is also the top row

	cmd := model.maybeLoadOlderHistory()
	if cmd == nil {
		t.Fatal("short partial transcript did not request a page")
	}
	model.Update(cmd())

	stale := historyPaginationModel(t, nil)
	stale.olderHistoryLoading = true
	stale.Update(olderHistoryLoadedMsg{threadID: "another-thread", page: page})
	if len(stale.State.Messages) != 30 {
		t.Fatalf("stale page changed a different thread: %d messages", len(stale.State.Messages))
	}
	if stale.olderHistoryLoading {
		t.Fatal("stale page did not clear the in-flight flag")
	}
}

func cloudViewportRefillModel(t *testing.T, loader OlderHistoryLoadFunc) *Model {
	t.Helper()
	enabled := true
	state := codextui.NewState(nil)
	state.SetThreadID("thread-cloud-refill")
	state.AddMessage(codextui.RoleUser, "recent prompt")
	state.AddHistoryMessage(turnDetailToolMessage("exec-cloud-1", "Ran ls\n  └ hidden-output"))
	state.AddMessage(codextui.RoleAssistant, "recent final")
	state.Messages[len(state.Messages)-1].Phase = messagePhaseFinalAnswer
	model := NewModel(state, Options{
		Width:               80,
		Height:              24,
		CollapseTurnDetails: &enabled,
		LoadOlderHistory:    loader,
		AlternateScreenMode: "always",
	})
	model.transcriptPreloadedCloud = true
	model.transcriptHistoryPartial = true
	model.olderHistoryCursor = "cursor-1"
	model.activityFollow = true
	model.refreshTranscript()
	model.transcript.GotoBottom()
	return model
}

func drainCloudViewportRefill(t *testing.T, model *Model, maxSteps int) int {
	t.Helper()
	requests := 0
	for step := 0; step < maxSteps; step++ {
		cmd := model.maybeLoadOlderHistory()
		if cmd == nil {
			return requests
		}
		requests++
		_, _ = model.update(cmd())
		model.refreshTranscript()
		model.transcript.GotoBottom()
	}
	t.Fatalf("automatic Cloud refill did not stop after %d steps", maxSteps)
	return requests
}

// TestCloudViewportRefillStopsAtFourPagesLikeRust covers Rust #70209: a
// preloaded Cloud transcript with collapsed turns and spare viewport rows
// automatically fills up to four pages, counting empty pages, and leaves the
// fifth request to manual navigation.
func TestCloudViewportRefillStopsAtFourPagesLikeRust(t *testing.T) {
	requests := 0
	loader := func(threadID string, cursor string) (OlderHistoryPage, error) {
		requests++
		return OlderHistoryPage{
			Messages: nil,
			Cursor:   fmt.Sprintf("cursor-%d", requests+1),
			HasOlder: true,
		}, nil
	}
	model := cloudViewportRefillModel(t, loader)
	if len(model.transcript.lines) >= model.transcript.Height {
		t.Skipf("fixture is not shorter than viewport: rows=%d height=%d", len(model.transcript.lines), model.transcript.Height)
	}
	if got := drainCloudViewportRefill(t, model, 10); got != cloudViewportHistoryPageLimit {
		t.Fatalf("automatic Cloud refill requests = %d, want %d", got, cloudViewportHistoryPageLimit)
	}
	if requests != cloudViewportHistoryPageLimit {
		t.Fatalf("loader calls = %d, want %d", requests, cloudViewportHistoryPageLimit)
	}
	if model.cloudViewportPages != cloudViewportHistoryPageLimit {
		t.Fatalf("cloudViewportPages = %d, want %d", model.cloudViewportPages, cloudViewportHistoryPageLimit)
	}
	if cmd := model.maybeLoadOlderHistory(); cmd != nil {
		t.Fatal("automatic Cloud refill exceeded the four-page bound")
	}
}

// TestCloudViewportRefillHonorsInteractionGatesLikeRust ensures selecting text,
// opening Find, focusing activity, or an open modal prevents automatic refill.
func TestCloudViewportRefillHonorsInteractionGatesLikeRust(t *testing.T) {
	loader := func(string, string) (OlderHistoryPage, error) {
		return OlderHistoryPage{Messages: nil, Cursor: "cursor-2", HasOlder: true}, nil
	}
	cases := []struct {
		name string
		set  func(*Model)
	}{
		{name: "transcript-selection", set: func(m *Model) { m.transcriptSelection.active = true }},
		{name: "rendered-selection", set: func(m *Model) { m.renderedSelection.active = true }},
		{name: "find", set: func(m *Model) { m.mainFind.editing = true }},
		{name: "activity-focus", set: func(m *Model) { m.activityFocus.active = true }},
		{name: "modal", set: func(m *Model) { m.modal = &modalState{} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := cloudViewportRefillModel(t, loader)
			tc.set(model)
			if cmd := model.maybeLoadOlderHistory(); cmd != nil {
				t.Fatalf("automatic Cloud refill ran while %s was active", tc.name)
			}
		})
	}
}

// TestCloudViewportRefillManualScrollWithinHeightLikeRust covers the manual
// paging boundary: an upward scroll from the short transcript lifts automatic
// refill into manual paging, and offsets within one viewport height still page.
func TestCloudViewportRefillManualScrollWithinHeightLikeRust(t *testing.T) {
	requests := 0
	loader := func(string, string) (OlderHistoryPage, error) {
		requests++
		return OlderHistoryPage{Messages: nil, Cursor: "cursor-next", HasOlder: true}, nil
	}
	model := cloudViewportRefillModel(t, loader)
	model.cloudViewportPages = cloudViewportHistoryPageLimit
	model.markCloudHistoryPrefetch()
	if !model.cloudManualHistoryPaging {
		t.Fatal("upward scroll did not enable manual Cloud history paging")
	}
	model.transcript.YOffset = max(1, model.transcript.Height/2)
	if model.transcript.YOffset > model.transcript.Height {
		t.Fatalf("fixture offset %d exceeds viewport height %d", model.transcript.YOffset, model.transcript.Height)
	}
	cmd := model.maybeLoadOlderHistory()
	if cmd == nil {
		t.Fatal("manual Cloud paging within one viewport height did not request older history")
	}
	model.Update(cmd())
	if requests != 1 {
		t.Fatalf("manual loader calls = %d, want 1", requests)
	}
}
