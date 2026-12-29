package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"codex_go/appserver"
	"codex_go/protocol"
	"codex_go/session"
	"codex_go/state"
	codextui "codex_go/tui"
	codextea "codex_go/tui/tea"
)

const (
	interactiveInitialHistoryTurnLimit = 5
	interactiveHistoryItemPageLimit    = 100
	interactiveHistoryTurnPageLimit    = 100
)

var errInteractivePaginatedHistoryUnavailable = errors.New("paginated history is unavailable")

type interactiveHistoryState struct {
	thread         *appserver.Thread
	nextTurnCursor *string
	// cloud marks a prepared Cloud transcript whose separate turn window can
	// require metadata-only extension before an item can be projected.
	cloud bool
}

type interactiveHistoryRegistry struct {
	mu      sync.Mutex
	threads map[string]*interactiveHistoryState
}

func (b *interactiveLocalSessionBackend) historyRegistry() *interactiveHistoryRegistry {
	if b == nil || b.history == nil {
		return nil
	}
	return b.history
}

func (b *interactiveLocalSessionBackend) stateRecord(ctx context.Context, threadID string) (*session.Record, error) {
	if b == nil || b.runtime == nil || b.store == nil {
		return nil, errInteractivePaginatedHistoryUnavailable
	}
	row, err := b.runtime.GetThreadRow(ctx, threadID)
	if err != nil {
		return nil, err
	}
	if row == nil || !strings.EqualFold(strings.TrimSpace(row.HistoryMode), string(appserver.ThreadHistoryPaginated)) {
		return nil, errInteractivePaginatedHistoryUnavailable
	}
	options := session.ListOptions{Archived: row.Archived, Relation: &session.RelationFilter{}}
	names := appserver.IndexedThreadNamesForRows(sessionCodexHome(b.store), []state.ThreadListRow{*row})
	records := appserver.RecordsFromStateRows([]state.ThreadListRow{*row}, names, options)
	if len(records) != 1 {
		return nil, errInteractivePaginatedHistoryUnavailable
	}
	return &records[0], nil
}

func (b *interactiveLocalSessionBackend) request(method appserver.Method, params any) (any, error) {
	if b == nil || b.router == nil {
		return nil, errInteractivePaginatedHistoryUnavailable
	}
	return localSideRequest(b.router, appserver.IntID(1), method, params)
}

func (b *interactiveLocalSessionBackend) turnsPage(threadID string, cursor *string, limit int) (*appserver.TurnsPage, error) {
	result, err := b.request(appserver.MethodThreadTurnsList, appserver.ThreadTurnsListParams{
		ThreadID:      threadID,
		Cursor:        cursor,
		Limit:         &limit,
		SortDirection: appserver.SortDesc,
		ItemsView:     appserver.TurnItemsNotLoaded,
	})
	if err != nil {
		return nil, err
	}
	page, ok := result.(*appserver.TurnsPage)
	if !ok || page == nil {
		return nil, errors.New("thread/turns/list returned an invalid response")
	}
	return page, nil
}

func (b *interactiveLocalSessionBackend) itemsPage(threadID string, cursor string) (*appserver.ThreadItemsListResponse, error) {
	var position *appserver.ThreadItemsListCursor
	if cursor = strings.TrimSpace(cursor); cursor != "" {
		position = &appserver.ThreadItemsListCursor{Opaque: cursor}
	}
	limit := interactiveHistoryItemPageLimit
	result, err := b.request(appserver.MethodThreadItemsList, appserver.ThreadItemsListParams{
		ThreadID:      threadID,
		Cursor:        position,
		Limit:         &limit,
		SortDirection: appserver.SortDesc,
	})
	if err != nil {
		return nil, err
	}
	page, ok := result.(*appserver.ThreadItemsListResponse)
	if !ok || page == nil {
		return nil, errors.New("thread/items/list returned an invalid response")
	}
	return page, nil
}

func prependInteractiveTurns(current *[]appserver.Turn, newestFirst []appserver.Turn) {
	known := make(map[string]bool, len(*current))
	for i := range *current {
		known[(*current)[i].ID] = true
	}
	older := make([]appserver.Turn, 0, len(newestFirst))
	for i := len(newestFirst) - 1; i >= 0; i-- {
		if !known[newestFirst[i].ID] {
			older = append(older, newestFirst[i])
			known[newestFirst[i].ID] = true
		}
	}
	*current = append(older, *current...)
}

func mergeInteractiveHistoryItems(state *interactiveHistoryState, threadID string, page *appserver.ThreadItemsListResponse, turnsPage func(string, *string, int) (*appserver.TurnsPage, error)) ([]appserver.Turn, error) {
	if state == nil || state.thread == nil || page == nil {
		return nil, errors.New("local history state is unavailable")
	}
	turnByID := func(id string) *appserver.Turn {
		for i := range state.thread.Turns {
			if state.thread.Turns[i].ID == id {
				return &state.thread.Turns[i]
			}
		}
		return nil
	}
	for _, entry := range page.Data {
		for turnByID(entry.TurnID) == nil && state.nextTurnCursor != nil {
			turnPage, err := turnsPage(threadID, state.nextTurnCursor, interactiveHistoryTurnPageLimit)
			if err != nil {
				return nil, err
			}
			state.nextTurnCursor = turnPage.NextCursor
			prependInteractiveTurns(&state.thread.Turns, turnPage.Data)
		}
	}

	pageTurns := map[string]*appserver.Turn{}
	pageOrder := make([]string, 0)
	for _, entry := range page.Data {
		turn := turnByID(entry.TurnID)
		if turn == nil {
			continue
		}
		splitFromNewerPage := len(turn.Items) > 0
		item, err := entry.ResolveThreadItem()
		if err != nil {
			return nil, err
		}
		duplicate := false
		for i := range turn.Items {
			if turn.Items[i].ID == item.ID {
				duplicate = true
				break
			}
		}
		if !duplicate {
			turn.Items = append([]appserver.ThreadItem{item}, turn.Items...)
		}
		pageTurn := pageTurns[turn.ID]
		if pageTurn == nil {
			copy := *turn
			copy.Items = nil
			if splitFromNewerPage {
				// The newer page owns the terminal marker for a split turn.
				copy.Status = appserver.TurnStatusInProgress
			}
			pageTurn = &copy
			pageTurns[turn.ID] = pageTurn
			pageOrder = append(pageOrder, turn.ID)
		}
		pageTurn.Items = append([]appserver.ThreadItem{item}, pageTurn.Items...)
	}
	ordered := make([]appserver.Turn, 0, len(pageOrder))
	for i := len(pageOrder) - 1; i >= 0; i-- {
		ordered = append(ordered, *pageTurns[pageOrder[i]])
	}
	return ordered, nil
}

func (b *interactiveLocalSessionBackend) mergeHistoryItems(state *interactiveHistoryState, threadID string, page *appserver.ThreadItemsListResponse) ([]appserver.Turn, error) {
	return mergeInteractiveHistoryItems(state, threadID, page, b.turnsPage)
}

func (b *interactiveLocalSessionBackend) resumeSession(ctx context.Context, selection codextui.SessionSelection) (codextea.SessionResumeResponse, error) {
	threadID := strings.TrimSpace(selection.Target.ThreadID)
	if b != nil && b.preferSearchMcp {
		if _, err := b.requestWithSearchMCP(appserver.MethodThreadResume, appserver.ThreadResumeParams{ThreadID: threadID}); err != nil {
			return codextea.SessionResumeResponse{}, err
		}
	}
	record, err := b.stateRecord(ctx, threadID)
	if err != nil {
		return codextea.SessionResumeResponse{}, err
	}
	if err := validateResumeTargetSource(record.Metadata.Source, string(record.ParentThreadID)); err != nil {
		return codextea.SessionResumeResponse{}, err
	}
	if record.Archived {
		return codextea.SessionResumeResponse{}, archivedSessionStartError(record.ID)
	}
	path, _ := record.Metadata.Extra["rollout_path"].(string)
	thread := appserver.BuildThread(record, path, false)
	turns, err := b.turnsPage(threadID, nil, interactiveInitialHistoryTurnLimit)
	if err != nil {
		return codextea.SessionResumeResponse{}, err
	}
	thread.Turns = nil
	prependInteractiveTurns(&thread.Turns, turns.Data)
	state := &interactiveHistoryState{thread: thread, nextTurnCursor: turns.NextCursor}
	items, err := b.itemsPage(threadID, "")
	if err != nil {
		return codextea.SessionResumeResponse{}, err
	}
	if _, err := b.mergeHistoryItems(state, threadID, items); err != nil {
		return codextea.SessionResumeResponse{}, err
	}
	registry := b.historyRegistry()
	registry.mu.Lock()
	registry.threads[threadID] = state
	registry.mu.Unlock()

	summaries := codextui.SessionSummariesFromRecords(b.store, []session.Record{*record})
	var summary *codextui.SessionSummary
	if len(summaries) > 0 {
		summaries = codextui.StampSessionSummariesBackend(summaries, codextui.ProcessBackendID())
		summary = &summaries[0]
	}
	next := ""
	if items.NextCursor != nil {
		next = strings.TrimSpace(*items.NextCursor)
	}
	var tokenUsage *protocol.ThreadTokenUsage
	if restored := appserver.RestoredTokenUsageForRecord(record); restored != nil {
		value := remoteThreadTokenUsage(*restored)
		tokenUsage = &value
	}
	return codextea.SessionResumeResponse{
		Summary:            summary,
		Messages:           remoteTUIThreadMessagesFromThread(thread, reasoningProjectionChatWidget, false),
		Status:             remoteTUIStatusFromThread(thread),
		TokenUsage:         tokenUsage,
		HasOlderHistory:    next != "",
		OlderHistoryCursor: next,
	}, nil
}

func interactiveOlderHistoryLoaderWithBackend(backend *interactiveLocalSessionBackend, fallback codextea.OlderHistoryLoadFunc) codextea.OlderHistoryLoadFunc {
	return func(threadID string, cursor string) (codextea.OlderHistoryPage, error) {
		threadID = strings.TrimSpace(threadID)
		cursor = strings.TrimSpace(cursor)
		if backend == nil || cursor == "" {
			return fallback(threadID, cursor)
		}
		registry := backend.historyRegistry()
		registry.mu.Lock()
		defer registry.mu.Unlock()
		state := registry.threads[threadID]
		if state == nil {
			return fallback(threadID, cursor)
		}
		page, err := backend.itemsPage(threadID, cursor)
		if err != nil {
			return codextea.OlderHistoryPage{}, err
		}
		turns, err := backend.mergeHistoryItems(state, threadID, page)
		if err != nil {
			return codextea.OlderHistoryPage{}, err
		}
		next := ""
		if page.NextCursor != nil {
			next = strings.TrimSpace(*page.NextCursor)
		}
		return codextea.OlderHistoryPage{
			Messages: remoteTUIThreadMessagesFromOlderTurns(turns, reasoningProjectionChatWidget, false),
			Cursor:   next,
			HasOlder: next != "",
		}, nil
	}
}

func wrapInteractivePaginatedHistoryError(err error) error {
	if errors.Is(err, errInteractivePaginatedHistoryUnavailable) {
		return err
	}
	return fmt.Errorf("load paginated thread history: %w", err)
}
