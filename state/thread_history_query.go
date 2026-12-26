package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"codex_go/rollout"
)

type ThreadHistorySortDirection string

const (
	ThreadHistorySortAsc  ThreadHistorySortDirection = "asc"
	ThreadHistorySortDesc ThreadHistorySortDirection = "desc"
)

type ThreadHistoryItemsView string

const (
	ThreadHistoryItemsNotLoaded ThreadHistoryItemsView = "notLoaded"
	ThreadHistoryItemsSummary   ThreadHistoryItemsView = "summary"
)

type ThreadHistoryErrorKind string

const (
	ThreadHistoryInvalidRequest ThreadHistoryErrorKind = "invalidRequest"
	ThreadHistoryUnsupported    ThreadHistoryErrorKind = "unsupported"
	ThreadHistoryNotFound       ThreadHistoryErrorKind = "notFound"
)

type ThreadHistoryError struct {
	Kind      ThreadHistoryErrorKind
	Operation string
	ThreadID  string
	Message   string
}

func (e *ThreadHistoryError) Error() string {
	if e == nil {
		return "thread history error"
	}
	if e.Message != "" {
		return e.Message
	}
	switch e.Kind {
	case ThreadHistoryUnsupported:
		return e.Operation + " is not supported yet"
	case ThreadHistoryNotFound:
		return "no rollout found for thread id " + e.ThreadID
	default:
		return "invalid thread history request"
	}
}

type ThreadHistoryItem struct {
	TurnID           string
	ItemID           string
	UpdatedAtOrdinal uint64
	CreatedAtMS      int64
	// StartedAtMS and CompletedAtMS carry the item lifecycle times recorded by
	// canonical item events (Rust #57172).
	StartedAtMS        *int64
	CompletedAtMS      *int64
	ItemJSON           json.RawMessage
	physicalThreadID   string
	physicalRolloutPos int64
}

type ThreadHistoryTurn struct {
	TurnID       string
	ClientTurnID *string
	// RootTurnID is the causal root recorded by Rust #51415; nil when the
	// writer predates lineage persistence.
	RootTurnID   *string
	Items        []ThreadHistoryItem
	ItemsView    ThreadHistoryItemsView
	Status       string
	ErrorJSON    json.RawMessage
	StartedAt    *int64
	CompletedAt  *int64
	DurationMS   *int64
	physicalID   string
	rolloutPos   int64
	firstUserID  *string
	finalAgentID *string
	// metadataSource is the source rollout and verified rollout-end ordinal of
	// a completed turn whose cached facts still match the projected history
	// (Rust #66420/#69503).
	metadataSource *ThreadHistoryMetadataSource
	// cursor is the inclusive turn cursor thread/metadata/list continues from.
	cursor *string
}

// ThreadHistoryMetadataSource names the rollout that supplied a turn's cached
// metadata and the verified completion ordinal within it (Rust #69503
// `StoredTurn.metadata_source`). A replacement turn can reuse a discarded
// turn's ordinal, so the ordinal alone cannot identify the facts.
type ThreadHistoryMetadataSource struct {
	RolloutID string
	Position  int64
}

// MetadataSource exposes the rollout and verified completion ordinal that key
// the turn's cached metadata, or nil when the turn cannot be trusted to match
// the cache.
func (t ThreadHistoryTurn) MetadataSource() *ThreadHistoryMetadataSource {
	if t.metadataSource == nil {
		return nil
	}
	clone := *t.metadataSource
	return &clone
}

// MetadataPosition exposes the verified position that keys the turn's cached
// metadata, or nil when the turn cannot be trusted to match the cache.
func (t ThreadHistoryTurn) MetadataPosition() *int64 {
	if t.metadataSource == nil {
		return nil
	}
	position := t.metadataSource.Position
	return &position
}

// Cursor exposes the inclusive turn cursor reported beside summary metadata.
func (t ThreadHistoryTurn) Cursor() *string {
	return t.cursor
}

type ThreadHistoryItemsPage struct {
	Items           []ThreadHistoryItem
	NextCursor      *string
	BackwardsCursor *string
}

type ThreadHistoryTurnsPage struct {
	Turns      []ThreadHistoryTurn
	NextCursor *string
	// ItemsRevision is the opaque revision of the thread's persisted items. It is
	// only reported for `notLoaded` pages whose first segment supplies the whole
	// history, so a client can compare it with the revision returned by resume
	// (Rust #66798).
	ItemsRevision   *string
	BackwardsCursor *string
}

// ThreadHistoryHead is the newest persisted turn and item cursors plus the
// items revision, read together so a paginated resume does not load item
// payloads (Rust #66798 ThreadHistoryHead).
type ThreadHistoryHead struct {
	TurnsBackwardsCursor *string
	ItemsBackwardsCursor *string
	ItemsRevision        *string
}

type ThreadHistoryListItemsParams struct {
	ThreadID string
	TurnID   *string
	// ItemIDs restricts the page to the named persisted items (Rust #52637
	// thread/items/read). Empty means no item filter.
	ItemIDs       []string
	Position      *ThreadHistoryListItemsPosition
	PageSize      int
	SortDirection ThreadHistorySortDirection
}

// ThreadHistoryListItemsPosition mirrors Rust's ListItemsPosition (#48151): the
// starting position of an item page is either the opaque cursor a previous call
// returned or an exclusive item anchor inside the requested turn's visible
// history.
type ThreadHistoryListItemsPosition struct {
	// Cursor is an opaque continuation cursor from a previous page.
	Cursor *string
	// Anchor is an exclusive item position; it requires a non-empty TurnID.
	Anchor *ThreadHistoryItemAnchor
}

// ThreadHistoryItemAnchor mirrors Rust's ThreadItemsListAnchor::Item.
type ThreadHistoryItemAnchor struct {
	ItemID string
}

type ThreadHistoryListTurnsParams struct {
	ThreadID      string
	Cursor        *string
	PageSize      int
	SortDirection ThreadHistorySortDirection
	ItemsView     ThreadHistoryItemsView
	// IncludeSources reads each completed turn's verified metadata position in
	// the same snapshot as its summary (Rust #66420 list_turns_with_sources).
	IncludeSources bool
	// TurnID scopes the page to one turn and reports a missing turn as invalid.
	TurnID *string
}

type historyCursorScope struct {
	Kind string `json:"kind"`
}

type historyCursor struct {
	RequestedThreadID string             `json:"requestedThreadId"`
	RolloutOrdinal    uint64             `json:"rolloutOrdinal"`
	IncludeAnchor     bool               `json:"includeAnchor"`
	Scope             historyCursorScope `json:"scope"`
}

const (
	historyCursorTurns = "turns"
	historyCursorItems = "itemsByCreatedAtOrdinal"
)

type threadHistoryLineageSegment struct {
	// RolloutID is the immutable physical rollout identifier encoded in the
	// canonical rollout filename. SQLite projection rows are keyed by it.
	RolloutID string
	Path      string
	Start     uint64
	End       *rollout.HistoryPosition
	Meta      *rollout.SessionMeta
	// MetadataEligible reports whether this segment's turns may key saved
	// metadata: it is a readable segment of the requested thread's own rollout
	// chain (Rust #69503 RolloutLineageSegment::metadata_eligible).
	MetadataEligible bool
}

func (r *StateRuntime) ThreadHistoryMode(ctx context.Context, threadID string) (string, bool, error) {
	if r == nil || r.stateDB == nil {
		return "", false, errors.New("state runtime is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var mode string
	err := r.stateDB.QueryRowContext(ctx, `SELECT history_mode FROM threads WHERE id = ?`, strings.TrimSpace(threadID)).Scan(&mode)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read thread history mode: %w", err)
	}
	return mode, true, nil
}

// threadHistoryItemsPageQuery mirrors Rust's thread-store `page_item_rows`
// statement (thread_history/segment_paging.rs). Rust #54351 forces
// `idx_thread_items_by_turn_page` for a turn-scoped item page: the thread-wide
// `idx_thread_items_page` can scan earlier turns when a turn's final page is
// underfilled, because the turn filter is only a post-filter on that index. The
// hint applies exactly where Rust applies it - a turn-scoped page that carries
// no item-id or updated-at anchor. Rust #58751 seeks each requested item ID
// through the primary-key autoindex instead of scanning the turn in rollout
// order, so item-id reads take precedence over the turn hint.
func threadHistoryItemsPageQuery(turnScoped bool, itemIDs bool) string {
	query := `
SELECT turn_id, item_id, rollout_ordinal, updated_at_ordinal, created_at_ms,
       started_at_ms, completed_at_ms, item_json
FROM thread_items`
	switch {
	case itemIDs:
		query += " INDEXED BY sqlite_autoindex_thread_items_1"
	case turnScoped:
		query += " INDEXED BY idx_thread_items_by_turn_page"
	}
	return query + `
WHERE thread_id = ? AND rollout_ordinal >= ?`
}

func (r *StateRuntime) ListThreadHistoryItems(ctx context.Context, params ThreadHistoryListItemsParams) (*ThreadHistoryItemsPage, error) {
	walk, db, err := r.prepareThreadHistoryPageWalk(ctx, params.ThreadID, "list_items")
	if err != nil {
		return nil, err
	}
	if params.PageSize <= 0 {
		return nil, invalidThreadHistory("page size must be positive")
	}
	direction := params.SortDirection
	if direction == "" {
		direction = ThreadHistorySortAsc
	}
	// Rust #61840 keeps item anchors eager because they search every segment.
	var anchorLineage []threadHistoryLineageSegment
	if params.Position != nil && params.Position.Anchor != nil {
		anchorLineage, err = walk.resolveAll()
		if err != nil {
			return nil, err
		}
	}
	cursor, err := itemsHistoryCursorForPosition(ctx, db, anchorLineage, &params)
	if err != nil {
		return nil, err
	}
	segments, err := newThreadHistoryPageSegments(walk, direction, cursor)
	if err != nil {
		return nil, err
	}
	rows := make([]ThreadHistoryItem, 0, params.PageSize+1)
	for {
		remaining := params.PageSize + 1 - len(rows)
		if remaining <= 0 {
			break
		}
		selected, nextErr := segments.next()
		if nextErr != nil {
			return nil, nextErr
		}
		if selected == nil {
			break
		}
		segment := selected.segment
		query := threadHistoryItemsPageQuery(params.TurnID != nil, len(params.ItemIDs) > 0)
		args := []any{segment.RolloutID, sqliteInt(segment.Start)}
		if segment.End != nil {
			query += ` AND rollout_ordinal < ?`
			args = append(args, sqliteInt(segment.End.EndOrdinalExclusive))
		}
		if params.TurnID != nil {
			query += ` AND turn_id = ?`
			args = append(args, *params.TurnID)
		}
		if len(params.ItemIDs) > 0 {
			placeholders := make([]string, 0, len(params.ItemIDs))
			for _, itemID := range params.ItemIDs {
				itemID = strings.TrimSpace(itemID)
				if itemID == "" {
					continue
				}
				placeholders = append(placeholders, "?")
				args = append(args, itemID)
			}
			if len(placeholders) > 0 {
				query += ` AND item_id IN (` + strings.Join(placeholders, ",") + `)`
			}
		}
		query, args = appendHistoryCursorClause(query, args, direction, selected.cursor)
		query += ` ORDER BY rollout_ordinal ` + historySQLDirection(direction) + ` LIMIT ?`
		args = append(args, remaining)
		result, queryErr := db.QueryContext(ctx, query, args...)
		if queryErr != nil {
			return nil, fmt.Errorf("list thread history items: %w", queryErr)
		}
		for result.Next() {
			var item ThreadHistoryItem
			var rolloutOrdinal, updatedOrdinal int64
			var startedAtMS, completedAtMS sql.NullInt64
			var itemJSON string
			if scanErr := result.Scan(&item.TurnID, &item.ItemID, &rolloutOrdinal, &updatedOrdinal, &item.CreatedAtMS, &startedAtMS, &completedAtMS, &itemJSON); scanErr != nil {
				_ = result.Close()
				return nil, fmt.Errorf("scan thread history item: %w", scanErr)
			}
			if rolloutOrdinal < 0 || updatedOrdinal < 0 {
				_ = result.Close()
				return nil, errors.New("invalid stored item rollout ordinal")
			}
			item.UpdatedAtOrdinal = uint64(updatedOrdinal)
			item.StartedAtMS = historyNullInt64Ptr(startedAtMS)
			item.CompletedAtMS = historyNullInt64Ptr(completedAtMS)
			item.ItemJSON = json.RawMessage(itemJSON)
			item.physicalThreadID = segment.RolloutID
			item.physicalRolloutPos = rolloutOrdinal
			rows = append(rows, item)
		}
		if queryErr = result.Err(); queryErr != nil {
			_ = result.Close()
			return nil, fmt.Errorf("list thread history items: %w", queryErr)
		}
		_ = result.Close()
	}
	next, backwards, rows, err := finishHistoryItemPage(params.ThreadID, rows, params.PageSize)
	if err != nil {
		return nil, err
	}
	return &ThreadHistoryItemsPage{Items: rows, NextCursor: next, BackwardsCursor: backwards}, nil
}

// ReadThreadHistoryHead returns the newest visible turn and item cursors plus the
// opaque revision of the thread's persisted items (Rust #66798
// `read_history_head`). A fork can start a new turn before writing any items, so
// the two cursors are resolved independently, and the revision is only reported
// when the leaf rollout supplies the entire history.
func (r *StateRuntime) ReadThreadHistoryHead(ctx context.Context, threadID string) (*ThreadHistoryHead, error) {
	walk, db, err := r.prepareThreadHistoryPageWalk(ctx, strings.TrimSpace(threadID), "read_history_head")
	if err != nil {
		return nil, err
	}
	segments, err := newThreadHistoryPageSegments(walk, ThreadHistorySortDesc, nil)
	if err != nil {
		return nil, err
	}
	head := &ThreadHistoryHead{}
	for {
		selected, nextErr := segments.next()
		if nextErr != nil {
			return nil, nextErr
		}
		if selected == nil {
			break
		}
		segment := selected.segment
		// Both indexed seeks and the revision share one SQLite snapshot; no item
		// payloads or pagination lookahead are needed for an inclusive cursor.
		query := `
SELECT
  (SELECT MAX(rollout_ordinal) FROM thread_turns WHERE thread_id = ? AND rollout_ordinal >= ?` + threadHistorySegmentEndClause(segment) + `),
  (SELECT MAX(rollout_ordinal) FROM thread_items WHERE thread_id = ? AND rollout_ordinal >= ?` + threadHistorySegmentEndClause(segment) + `),
  (SELECT items_revision FROM thread_history_projection_state
     WHERE thread_id = ? AND items_revision_byte_offset = next_rollout_byte_offset)`
		args := []any{segment.RolloutID, sqliteInt(segment.Start)}
		if segment.End != nil {
			args = append(args, sqliteInt(segment.End.EndOrdinalExclusive))
		}
		args = append(args, segment.RolloutID, sqliteInt(segment.Start))
		if segment.End != nil {
			args = append(args, sqliteInt(segment.End.EndOrdinalExclusive))
		}
		args = append(args, segment.RolloutID)
		var turnOrdinal, itemOrdinal sql.NullInt64
		var revision sql.NullString
		if scanErr := db.QueryRowContext(ctx, query, args...).Scan(&turnOrdinal, &itemOrdinal, &revision); scanErr != nil {
			return nil, fmt.Errorf("read thread history head: %w", scanErr)
		}
		// Walk newest first: a parent turn only wins when no newer segment has one.
		if head.TurnsBackwardsCursor == nil && turnOrdinal.Valid {
			cursor, cursorErr := serializeHistoryCursor(threadID, historyCursorTurns, turnOrdinal.Int64, true)
			if cursorErr != nil {
				return nil, cursorErr
			}
			head.TurnsBackwardsCursor = cursor
			if revision.Valid {
				head.ItemsRevision = nullStringPtr(revision)
			}
		}
		if head.ItemsBackwardsCursor == nil && itemOrdinal.Valid {
			cursor, cursorErr := serializeHistoryCursor(threadID, historyCursorItems, itemOrdinal.Int64, true)
			if cursorErr != nil {
				return nil, cursorErr
			}
			head.ItemsBackwardsCursor = cursor
		}
		if head.TurnsBackwardsCursor != nil && head.ItemsBackwardsCursor != nil {
			break
		}
	}
	if !walk.leafCoversHistory() {
		head.ItemsRevision = nil
	}
	return head, nil
}

// threadHistorySegmentEndClause renders a lineage segment's exclusive ordinal
// upper bound, or nothing for the newest segment.
func threadHistorySegmentEndClause(segment threadHistoryLineageSegment) string {
	if segment.End == nil {
		return ""
	}
	return " AND rollout_ordinal < ?"
}

func (r *StateRuntime) ListThreadHistoryTurns(ctx context.Context, params ThreadHistoryListTurnsParams) (*ThreadHistoryTurnsPage, error) {
	walk, db, err := r.prepareThreadHistoryPageWalk(ctx, params.ThreadID, "list_turns")
	if err != nil {
		return nil, err
	}
	if params.PageSize <= 0 {
		return nil, invalidThreadHistory("page size must be positive")
	}
	direction := params.SortDirection
	if direction == "" {
		direction = ThreadHistorySortDesc
	}
	cursor, err := parseHistoryCursor(params.Cursor, params.ThreadID, historyCursorTurns)
	if err != nil {
		return nil, err
	}
	segments, err := newThreadHistoryPageSegments(walk, direction, cursor)
	if err != nil {
		return nil, err
	}
	includeSources, err := r.listTurnsIncludesSources(walk, params.IncludeSources)
	if err != nil {
		return nil, err
	}
	rows := make([]ThreadHistoryTurn, 0, params.PageSize+1)
	// Rust #66798 reports the revision of the segment that supplied the newest
	// turn, so a page never mixes revisions across lineage segments.
	var itemsRevision *string
	for {
		remaining := params.PageSize + 1 - len(rows)
		if remaining <= 0 {
			break
		}
		selected, nextErr := segments.next()
		if nextErr != nil {
			return nil, nextErr
		}
		if selected == nil {
			break
		}
		segment := selected.segment
		// Rust #66798 reads the items revision in the same statement as the turn
		// rows, only for a page whose segment has no newer sibling to shadow it. The
		// projection state row's byte offset must still match its checkpoint, so a
		// revision left behind by an older writer reports nothing. Rust #67279 also
		// reports it for experimental `summary` pages, whose completed turns can
		// reuse cached items when the summary, resume and item reads agree.
		readRevision := (params.ItemsView == ThreadHistoryItemsNotLoaded ||
			(params.ItemsView == ThreadHistoryItemsSummary && params.IncludeSources)) && len(selected.newer) == 0
		revisionColumn := "NULL"
		if readRevision {
			revisionColumn = `(SELECT items_revision FROM thread_history_projection_state
       WHERE thread_id = thread_turns.thread_id
         AND items_revision_byte_offset = next_rollout_byte_offset)`
		}
		metadataColumn, metadataArgs := threadHistoryMetadataPositionColumn(includeSources, segment)
		query := `
SELECT turn_id, client_turn_id, root_turn_id, rollout_ordinal, status, error_json, started_at, completed_at,
       duration_ms, first_user_item_id, final_agent_item_id,` + metadataColumn + `,
       ` + revisionColumn + ` AS items_revision
FROM thread_turns
WHERE thread_id = ? AND rollout_ordinal >= ?`
		args := append(metadataArgs, segment.RolloutID, sqliteInt(segment.Start))
		if segment.End != nil {
			query += ` AND rollout_ordinal < ?`
			args = append(args, sqliteInt(segment.End.EndOrdinalExclusive))
		}
		if params.TurnID != nil {
			query += ` AND turn_id = ?`
			args = append(args, *params.TurnID)
		}
		for _, newer := range selected.newer {
			query += ` AND NOT EXISTS (SELECT 1 FROM thread_turns AS newer_turn WHERE newer_turn.thread_id = ? AND newer_turn.turn_id = thread_turns.turn_id AND newer_turn.rollout_ordinal >= ?`
			args = append(args, newer.RolloutID, sqliteInt(newer.Start))
			if newer.End != nil {
				query += ` AND newer_turn.rollout_ordinal < ?`
				args = append(args, sqliteInt(newer.End.EndOrdinalExclusive))
			}
			query += `)`
		}
		query, args = appendHistoryCursorClause(query, args, direction, selected.cursor)
		query += ` ORDER BY rollout_ordinal ` + historySQLDirection(direction) + ` LIMIT ?`
		args = append(args, remaining)
		result, queryErr := db.QueryContext(ctx, query, args...)
		if queryErr != nil {
			return nil, fmt.Errorf("list thread history turns: %w", queryErr)
		}
		for result.Next() {
			var turn ThreadHistoryTurn
			var ordinal int64
			var clientTurnID, rootTurnID, errorJSON sql.NullString
			var startedAt, completedAt, durationMS sql.NullInt64
			var firstUserID, finalAgentID sql.NullString
			var metadataPosition sql.NullInt64
			var revisionValue sql.NullString
			if scanErr := result.Scan(&turn.TurnID, &clientTurnID, &rootTurnID, &ordinal, &turn.Status, &errorJSON, &startedAt, &completedAt, &durationMS, &firstUserID, &finalAgentID, &metadataPosition, &revisionValue); scanErr != nil {
				_ = result.Close()
				return nil, fmt.Errorf("scan thread history turn: %w", scanErr)
			}
			if ordinal < 0 {
				_ = result.Close()
				return nil, errors.New("invalid stored turn rollout ordinal")
			}
			switch turn.Status {
			case "completed", "interrupted", "failed", "inProgress":
			default:
				_ = result.Close()
				return nil, fmt.Errorf("unknown stored turn status: %s", turn.Status)
			}
			turn.ErrorJSON = nullStringJSON(errorJSON)
			turn.ClientTurnID = nullStringPtr(clientTurnID)
			turn.RootTurnID = nullStringPtr(rootTurnID)
			turn.StartedAt = nullInt64Ptr(startedAt)
			turn.CompletedAt = nullInt64Ptr(completedAt)
			turn.DurationMS = nullInt64Ptr(durationMS)
			turn.firstUserID = nullStringPtr(firstUserID)
			turn.finalAgentID = nullStringPtr(finalAgentID)
			if metadataPosition.Valid {
				turn.metadataSource = &ThreadHistoryMetadataSource{
					RolloutID: segment.RolloutID,
					Position:  metadataPosition.Int64,
				}
			}
			turn.physicalID = segment.RolloutID
			turn.rolloutPos = ordinal
			turn.ItemsView = params.ItemsView
			if includeSources && params.TurnID == nil && params.ItemsView == ThreadHistoryItemsNotLoaded {
				turnCursor, cursorErr := serializeHistoryCursor(params.ThreadID, historyCursorTurns, ordinal, true)
				if cursorErr != nil {
					_ = result.Close()
					return nil, cursorErr
				}
				turn.cursor = turnCursor
			}
			if readRevision && itemsRevision == nil && revisionValue.Valid {
				itemsRevision = nullStringPtr(revisionValue)
			}
			rows = append(rows, turn)
		}
		if queryErr = result.Err(); queryErr != nil {
			_ = result.Close()
			return nil, fmt.Errorf("list thread history turns: %w", queryErr)
		}
		_ = result.Close()
		if params.TurnID != nil && len(rows) > 0 {
			break
		}
	}
	if params.TurnID != nil && len(rows) == 0 {
		return nil, invalidThreadHistory("turn not found: " + *params.TurnID)
	}
	next, backwards, rows, err := finishHistoryTurnPage(params.ThreadID, rows, params.PageSize)
	if err != nil {
		return nil, err
	}
	if params.ItemsView == ThreadHistoryItemsSummary {
		for i := range rows {
			items, loadErr := loadThreadHistorySummaryItems(ctx, db, walk, &rows[i])
			if loadErr != nil {
				return nil, loadErr
			}
			rows[i].Items = items
		}
	}
	if !walk.leafCoversHistory() {
		itemsRevision = nil
	}
	return &ThreadHistoryTurnsPage{Turns: rows, NextCursor: next, BackwardsCursor: backwards, ItemsRevision: itemsRevision}, nil
}

func (r *StateRuntime) prepareThreadHistoryRead(ctx context.Context, threadID, operation string) ([]threadHistoryLineageSegment, *sql.DB, error) {
	return r.prepareThreadHistoryReadForMode(ctx, threadID, operation, false)
}

// prepareThreadHistoryPageRead resolves lineage for client-visible history
// (items, turns, search, fork boundaries). Attached forks stop at the parent
// bookmark so inherited turns never appear as the child's activity (Rust
// #57256 `resolve_rollout_lineage_for_history_page`).
func (r *StateRuntime) prepareThreadHistoryPageRead(ctx context.Context, threadID, operation string) ([]threadHistoryLineageSegment, *sql.DB, error) {
	return r.prepareThreadHistoryReadForMode(ctx, threadID, operation, true)
}

// prepareThreadHistoryPageWalk is the lazy form of
// prepareThreadHistoryPageRead (Rust #61840): descending pages start at the
// leaf and resolve ancestors only when a page needs them, so an unused missing
// ancestor does not fail the read.
func (r *StateRuntime) prepareThreadHistoryPageWalk(ctx context.Context, threadID, operation string) (*threadHistoryLineageWalk, *sql.DB, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	threadID = strings.TrimSpace(threadID)
	mode, found, err := r.ThreadHistoryMode(ctx, threadID)
	if err != nil {
		return nil, nil, err
	}
	if !found || !strings.EqualFold(strings.TrimSpace(mode), "paginated") {
		return nil, nil, &ThreadHistoryError{Kind: ThreadHistoryUnsupported, Operation: operation}
	}
	db, err := r.ThreadHistoryDB(ctx)
	if err != nil {
		return nil, nil, err
	}
	walk := r.newThreadHistoryLineageWalk(ctx, threadID, true, true)
	walk.db = db
	return walk, db, nil
}

func (r *StateRuntime) prepareThreadHistoryReadForMode(ctx context.Context, threadID, operation string, historyPage bool) ([]threadHistoryLineageSegment, *sql.DB, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	threadID = strings.TrimSpace(threadID)
	mode, found, err := r.ThreadHistoryMode(ctx, threadID)
	if err != nil {
		return nil, nil, err
	}
	if !found || !strings.EqualFold(strings.TrimSpace(mode), "paginated") {
		return nil, nil, &ThreadHistoryError{Kind: ThreadHistoryUnsupported, Operation: operation}
	}
	lineage, err := r.resolveThreadHistoryLineage(ctx, threadID, historyPage)
	if err != nil {
		return nil, nil, err
	}
	db, err := r.ThreadHistoryDB(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, segment := range lineage {
		initialOrdinal := uint64(0)
		if segment.Meta.HistoryBase != nil {
			initialOrdinal = segment.Meta.HistoryBase.EndOrdinalExclusive
		}
		if err := r.MaterializeThreadHistory(ctx, db, segment.RolloutID, segment.Path, initialOrdinal, segment.Meta.SubagentHistoryStartOrdinal); err != nil {
			return nil, nil, err
		}
	}
	return lineage, db, nil
}

func (r *StateRuntime) resolveThreadHistoryLineage(ctx context.Context, requestedThreadID string, historyPage bool) ([]threadHistoryLineageSegment, error) {
	// Resolution stays pure here; prepareThreadHistoryReadForMode projects the
	// resolved segments itself, matching Rust's LineageWalk::finish.
	return r.newThreadHistoryLineageWalk(ctx, requestedThreadID, historyPage, false).resolveAll()
}

// resolveLineageRolloutCopy picks the rollout copy one lineage segment reads.
// The indexed copy is preferred; when it is missing, unreadable, belongs to
// another thread or is not paginated, another managed copy of the same thread
// is retried (Rust #58959/#58960, the same recovery rule as
// rollout.ResolveHistoryPrefix). The preferred copy's error is returned when no
// copy can serve the segment.
func (r *StateRuntime) resolveLineageRolloutCopy(ctx context.Context, rolloutID string, requestedThreadID string) (string, *rollout.SessionMeta, string, error) {
	rolloutID = strings.TrimSpace(rolloutID)
	requestedThreadID = strings.TrimSpace(requestedThreadID)
	if rolloutID == "" {
		return "", nil, "", invalidPaginatedLineage(requestedThreadID, "missing source rollout")
	}
	candidates := make([]string, 0, 4)
	seen := map[string]struct{}{}
	addCandidate := func(path string) {
		path = strings.TrimSpace(path)
		if path == "" {
			return
		}
		if existing, ok := rollout.ExistingRolloutPath(path); ok {
			path = existing
		}
		key := filepath.Clean(path)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		candidates = append(candidates, path)
	}
	// SQLite records the current path by logical thread id. It serves as the
	// preferred candidate only when its filename carries the requested physical
	// rollout id; a reverted thread's current path names a different rollout.
	if indexed, found, err := r.FindRolloutPathByID(ctx, rolloutID, nil); err != nil {
		return "", nil, "", err
	} else if found {
		// FindRolloutPathByID keys SQLite by logical thread id and therefore
		// returns the selected rollout after a revert. Only accept that row when
		// its immutable filename id is the rollout being resolved.
		if parsed, ok := rollout.ParseRolloutFileName(filepath.Base(indexed)); ok && parsed.RolloutID == rolloutID {
			addCandidate(indexed)
		}
	}
	if indexed, found, err := r.FindRolloutPathByID(ctx, requestedThreadID, nil); err == nil && found {
		if parsed, ok := rollout.ParseRolloutFileName(filepath.Base(indexed)); ok && parsed.RolloutID == rolloutID {
			addCandidate(indexed)
		}
	}
	if path, found, err := rollout.FindRolloutPathByRolloutID(r.sqlite.Home(), rolloutID); err != nil {
		return "", nil, "", err
	} else if found {
		addCandidate(path)
	}
	for _, logicalID := range []string{requestedThreadID, rolloutID} {
		if strings.TrimSpace(logicalID) == "" {
			continue
		}
		copies, copyErr := rollout.FindThreadRolloutCopies(r.sqlite.Home(), logicalID)
		if copyErr != nil {
			continue
		}
		for _, path := range copies {
			if parsed, ok := rollout.ParseRolloutFileName(filepath.Base(path)); ok && parsed.RolloutID == rolloutID {
				addCandidate(path)
			}
		}
	}
	var firstErr error
	for _, path := range candidates {
		meta, metaErr := lineageRolloutCopyMeta(path, rolloutID, requestedThreadID)
		if metaErr == nil {
			return path, meta, rolloutID, nil
		}
		if firstErr == nil {
			firstErr = metaErr
		}
	}
	if firstErr != nil {
		return "", nil, "", firstErr
	}
	return "", nil, "", invalidPaginatedLineage(requestedThreadID, "missing source rollout")
}

// resolveCurrentLeafRolloutCopy picks the rollout selected by SQLite for the
// requested logical thread, then verifies that the canonical filename supplies
// its immutable physical rollout id.
func (r *StateRuntime) resolveCurrentLeafRolloutCopy(ctx context.Context, requestedThreadID string) (string, *rollout.SessionMeta, string, error) {
	requestedThreadID = strings.TrimSpace(requestedThreadID)
	if indexed, found, err := r.FindRolloutPathByID(ctx, requestedThreadID, nil); err != nil {
		return "", nil, "", err
	} else if found {
		if existing, ok := rollout.ExistingRolloutPath(indexed); ok {
			parsed, parsedOK := rollout.ParseRolloutFileName(filepath.Base(existing))
			rolloutID := requestedThreadID
			if parsedOK && strings.TrimSpace(parsed.RolloutID) != "" {
				rolloutID = parsed.RolloutID
			}
			meta, metaErr := lineageRolloutCopyMeta(existing, rolloutID, requestedThreadID)
			if metaErr == nil {
				return existing, meta, rolloutID, nil
			}
			if !parsedOK {
				return "", nil, "", metaErr
			}
		}
	}
	copies, copyErr := rollout.FindThreadRolloutCopies(r.sqlite.Home(), requestedThreadID)
	if copyErr != nil {
		return "", nil, "", copyErr
	}
	var firstErr error
	for _, path := range copies {
		parsed, ok := rollout.ParseRolloutFileName(filepath.Base(path))
		if !ok {
			continue
		}
		rolloutID := parsed.RolloutID
		if rolloutID == "" {
			rolloutID = requestedThreadID
		}
		meta, metaErr := lineageRolloutCopyMeta(path, rolloutID, requestedThreadID)
		if metaErr == nil {
			return path, meta, rolloutID, nil
		}
		if firstErr == nil {
			firstErr = metaErr
		}
	}
	if firstErr != nil {
		return "", nil, "", firstErr
	}
	return "", nil, "", invalidPaginatedLineage(requestedThreadID, "missing source rollout")
}

// lineageRolloutCopyMeta validates that one rollout copy can serve a lineage
// segment.
func lineageRolloutCopyMeta(path string, rolloutID string, requestedThreadID string) (*rollout.SessionMeta, error) {
	meta, err := rollout.FirstSessionMeta(path)
	if err != nil {
		return nil, fmt.Errorf("read lineage metadata %s: %w", path, err)
	}
	// A cross-thread fork ancestor has meta.id == rollout_id (its logical thread
	// id). A same-thread revert replacement keeps meta.id as the requested
	// logical thread id while its filename carries a new rollout_id.
	if meta.ID != rolloutID && meta.ID != requestedThreadID {
		return nil, invalidPaginatedLineage(requestedThreadID, "source rollout belongs to another thread")
	}
	if !strings.EqualFold(strings.TrimSpace(meta.HistoryMode), "paginated") {
		return nil, invalidPaginatedLineage(requestedThreadID, "source rollout is not paginated")
	}
	return meta, nil
}

func parseHistoryCursor(value *string, threadID, scope string) (*historyCursor, error) {
	if value == nil {
		return nil, nil
	}
	var cursor historyCursor
	if err := json.Unmarshal([]byte(*value), &cursor); err != nil || cursor.RequestedThreadID != threadID || cursor.Scope.Kind != scope {
		return nil, invalidThreadHistory("invalid cursor: " + *value)
	}
	return &cursor, nil
}

// itemsHistoryCursorForPosition mirrors Rust's ListItemsPosition handling in
// segment paging (#48151): an opaque cursor is validated as before, while an
// item anchor is resolved inside the requested turn's visible history - the
// lineage's segments, so an inherited fork history is searched too - and excludes
// the anchor itself.
func itemsHistoryCursorForPosition(ctx context.Context, db *sql.DB, lineage []threadHistoryLineageSegment, params *ThreadHistoryListItemsParams) (*historyCursor, error) {
	if params == nil || params.Position == nil {
		return nil, nil
	}
	position := params.Position
	if position.Anchor == nil {
		return parseHistoryCursor(position.Cursor, params.ThreadID, historyCursorItems)
	}
	turnID := ""
	if params.TurnID != nil {
		turnID = strings.TrimSpace(*params.TurnID)
	}
	if turnID == "" {
		return nil, invalidThreadHistory("turnId is required when cursor is an item anchor")
	}
	anchorItemID := strings.TrimSpace(position.Anchor.ItemID)
	if anchorItemID != "" {
		for _, segment := range lineage {
			query := `SELECT rollout_ordinal FROM thread_items WHERE thread_id = ? AND item_id = ? AND turn_id = ? AND rollout_ordinal >= ?`
			args := []any{segment.RolloutID, anchorItemID, turnID, sqliteInt(segment.Start)}
			if segment.End != nil {
				query += ` AND rollout_ordinal < ?`
				args = append(args, sqliteInt(segment.End.EndOrdinalExclusive))
			}
			var ordinal int64
			err := db.QueryRowContext(ctx, query, args...).Scan(&ordinal)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("resolve thread history item anchor: %w", err)
			}
			if ordinal < 0 {
				break
			}
			return &historyCursor{
				RequestedThreadID: params.ThreadID,
				RolloutOrdinal:    uint64(ordinal),
				// The anchor itself is excluded from the page.
				IncludeAnchor: false,
				Scope:         historyCursorScope{Kind: historyCursorItems},
			}, nil
		}
	}
	return nil, invalidThreadHistory("cursor.itemId does not identify an item in the requested history scope")
}

func serializeHistoryCursor(threadID, scope string, ordinal int64, includeAnchor bool) (*string, error) {
	if ordinal < 0 {
		return nil, invalidThreadHistory("invalid cursor: negative rollout ordinal")
	}
	data, err := json.Marshal(historyCursor{RequestedThreadID: threadID, RolloutOrdinal: uint64(ordinal), IncludeAnchor: includeAnchor, Scope: historyCursorScope{Kind: scope}})
	if err != nil {
		return nil, err
	}
	value := string(data)
	return &value, nil
}

func appendHistoryCursorClause(query string, args []any, direction ThreadHistorySortDirection, cursor *historyCursor) (string, []any) {
	if cursor == nil {
		return query, args
	}
	comparator := ">"
	if direction == ThreadHistorySortDesc {
		comparator = "<"
	}
	if cursor.IncludeAnchor {
		comparator += "="
	}
	return query + ` AND rollout_ordinal ` + comparator + ` ?`, append(args, sqliteInt(cursor.RolloutOrdinal))
}

func historySQLDirection(direction ThreadHistorySortDirection) string {
	if direction == ThreadHistorySortDesc {
		return "DESC"
	}
	return "ASC"
}

func finishHistoryItemPage(threadID string, rows []ThreadHistoryItem, pageSize int) (*string, *string, []ThreadHistoryItem, error) {
	hasMore := len(rows) > pageSize
	if hasMore {
		rows = rows[:pageSize]
	}
	var backwards, next *string
	var err error
	if len(rows) > 0 {
		backwards, err = serializeHistoryCursor(threadID, historyCursorItems, rows[0].physicalRolloutPos, true)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	if hasMore && len(rows) > 0 {
		next, err = serializeHistoryCursor(threadID, historyCursorItems, rows[len(rows)-1].physicalRolloutPos, false)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	return next, backwards, rows, nil
}

func finishHistoryTurnPage(threadID string, rows []ThreadHistoryTurn, pageSize int) (*string, *string, []ThreadHistoryTurn, error) {
	hasMore := len(rows) > pageSize
	if hasMore {
		rows = rows[:pageSize]
	}
	var backwards, next *string
	var err error
	if len(rows) > 0 {
		backwards, err = serializeHistoryCursor(threadID, historyCursorTurns, rows[0].rolloutPos, true)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	if hasMore && len(rows) > 0 {
		next, err = serializeHistoryCursor(threadID, historyCursorTurns, rows[len(rows)-1].rolloutPos, false)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	return next, backwards, rows, nil
}

func loadThreadHistorySummaryItems(ctx context.Context, db *sql.DB, walk *threadHistoryLineageWalk, turn *ThreadHistoryTurn) ([]ThreadHistoryItem, error) {
	// Inherited summaries search every segment, so this stays eager (Rust #61840).
	lineage, err := walk.resolveAll()
	if err != nil {
		return nil, err
	}
	owner, firstUserID, finalAgentID := turn.physicalID, turn.firstUserID, turn.finalAgentID
	if turn.Status == "interrupted" && firstUserID == nil && finalAgentID == nil {
		for _, segment := range lineage {
			row := db.QueryRowContext(ctx, `
SELECT first_user_item_id, final_agent_item_id
FROM thread_turns
WHERE thread_id = ? AND turn_id = ? AND rollout_ordinal >= ? AND (? IS NULL OR rollout_ordinal < ?)`,
				segment.RolloutID, turn.TurnID, sqliteInt(segment.Start), nullableHistoryEnd(segment.End), nullableHistoryEnd(segment.End))
			var first, final sql.NullString
			if err := row.Scan(&first, &final); err == sql.ErrNoRows {
				continue
			} else if err != nil {
				return nil, fmt.Errorf("find source turn: %w", err)
			}
			owner, firstUserID, finalAgentID = segment.RolloutID, nullStringPtr(first), nullStringPtr(final)
			break
		}
	}
	var segment *threadHistoryLineageSegment
	for i := range lineage {
		if lineage[i].RolloutID == owner {
			segment = &lineage[i]
			break
		}
	}
	if segment == nil {
		return []ThreadHistoryItem{}, nil
	}
	rows, err := db.QueryContext(ctx, `
SELECT turn_id, item_id, rollout_ordinal, updated_at_ordinal, created_at_ms,
       started_at_ms, completed_at_ms, item_json
FROM thread_items
WHERE thread_id = ? AND turn_id = ? AND rollout_ordinal >= ?
  AND (? IS NULL OR rollout_ordinal < ?) AND (item_id = ? OR item_id = ?)
ORDER BY rollout_ordinal ASC`, owner, turn.TurnID, sqliteInt(segment.Start), nullableHistoryEnd(segment.End), nullableHistoryEnd(segment.End), firstUserID, finalAgentID)
	if err != nil {
		return nil, fmt.Errorf("load summary items: %w", err)
	}
	defer rows.Close()
	items := []ThreadHistoryItem{}
	for rows.Next() {
		var item ThreadHistoryItem
		var rolloutOrdinal, updatedOrdinal int64
		var startedAtMS, completedAtMS sql.NullInt64
		var itemJSON string
		if err := rows.Scan(&item.TurnID, &item.ItemID, &rolloutOrdinal, &updatedOrdinal, &item.CreatedAtMS, &startedAtMS, &completedAtMS, &itemJSON); err != nil {
			return nil, err
		}
		if rolloutOrdinal < 0 || updatedOrdinal < 0 {
			return nil, errors.New("invalid stored item ordinal")
		}
		item.UpdatedAtOrdinal = uint64(updatedOrdinal)
		item.StartedAtMS = historyNullInt64Ptr(startedAtMS)
		item.CompletedAtMS = historyNullInt64Ptr(completedAtMS)
		item.ItemJSON = json.RawMessage(itemJSON)
		item.physicalThreadID = owner
		item.physicalRolloutPos = rolloutOrdinal
		items = append(items, item)
	}
	return items, rows.Err()
}

// historyNullInt64Ptr converts a nullable lifecycle column; older rollouts
// recorded zero for an unknown time and Rust treats that as unrecorded.
func historyNullInt64Ptr(value sql.NullInt64) *int64 {
	if !value.Valid || value.Int64 == 0 {
		return nil
	}
	v := value.Int64
	return &v
}

func nullableHistoryEnd(end *rollout.HistoryPosition) any {
	if end == nil {
		return nil
	}
	return sqliteInt(end.EndOrdinalExclusive)
}

func invalidPaginatedLineage(threadID, detail string) error {
	return invalidThreadHistory(fmt.Sprintf("invalid paginated history lineage for %s: %s", threadID, detail))
}

func invalidThreadHistory(message string) error {
	return &ThreadHistoryError{Kind: ThreadHistoryInvalidRequest, Message: message}
}

// threadHistoryMetadataPositionColumn is the verified saved-metadata position
// for a turn row, or NULL when the turn's facts cannot describe the projected
// history (Rust #66420/#69503 page_turn_rows). A turn qualifies only when its
// segment is metadata-eligible, it completed before its rollout end, the thread
// projects no realtime items, no item was revised after the turn ended, and the
// whole turn falls inside the visible segment.
func threadHistoryMetadataPositionColumn(includeSources bool, segment threadHistoryLineageSegment) (string, []any) {
	if !includeSources || !segment.MetadataEligible {
		return ` NULL`, nil
	}
	column := `
       CASE WHEN status = 'completed' AND rollout_ordinal < rollout_end_ordinal
         AND NOT EXISTS (SELECT 1 FROM thread_realtime_items WHERE thread_id = thread_turns.thread_id)
         AND NOT EXISTS (SELECT 1 FROM thread_items
                         WHERE thread_id = thread_turns.thread_id AND turn_id = thread_turns.turn_id
                           AND updated_at_ordinal > thread_turns.rollout_end_ordinal)`
	var args []any
	// The range filter checks the start. Cached facts cover the whole turn.
	if segment.End != nil {
		column += ` AND rollout_end_ordinal < ?`
		args = append(args, sqliteInt(segment.End.EndOrdinalExclusive))
	}
	column += ` THEN rollout_end_ordinal END`
	return column, args
}

// listTurnsIncludesSources decides whether a turn page may key saved metadata:
// the caller asked for sources and the store can cache them (Rust #69503
// list_turns). Each lineage segment's own eligibility decides whether its rows
// read facts.
func (r *StateRuntime) listTurnsIncludesSources(walk *threadHistoryLineageWalk, requested bool) (bool, error) {
	if !requested || r == nil {
		return false, nil
	}
	if nfs, err := r.SQLite().IsNFS(); err != nil || nfs {
		return false, nil
	}
	return true, nil
}

func cloneRolloutHistoryPosition(value *rollout.HistoryPosition) *rollout.HistoryPosition {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func nullInt64Ptr(value sql.NullInt64) *int64 {
	if !value.Valid {
		return nil
	}
	result := value.Int64
	return &result
}

func nullStringPtr(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	result := value.String
	return &result
}

func nullStringJSON(value sql.NullString) json.RawMessage {
	if !value.Valid {
		return nil
	}
	return json.RawMessage(value.String)
}
