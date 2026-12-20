package appserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"codex_go/state"
)

// Reading saved turn metadata (Rust #66420
// `app-server/src/turn_metadata/reader.rs`). Facts are exposed only for turns
// whose completion position still matches the projected history, so a turn that
// was edited, resumed through realtime items or interrupted before completion
// stays on the full-item path.

const (
	// turnMetadataPageRecords is the default and maximum standalone page size.
	turnMetadataPageRecords = 128
	// turnMetadataEmbeddedRecords is the first page embedded in a turn summary.
	turnMetadataEmbeddedRecords = 16
	// turnMetadataReadWait bounds the wait for a cache reader, including first
	// connection setup, so history reads never queue behind the cache.
	turnMetadataReadWait = 50 * time.Millisecond
	// turnMetadataTurnPageSize is how many turns one standalone page scans.
	turnMetadataTurnPageSize = 16
)

// turnMetadataFactKey continues a page after one fact of one turn.
type turnMetadataFactKey struct {
	Ordinal int64 `json:"ordinal"`
	Index   int64 `json:"index"`
}

// turnMetadataCursor is the opaque continuation of a metadata listing. History
// validates the thread scope through its own anchor, so a thread-scoped cursor
// carries the anchor it continues from.
type turnMetadataCursor struct {
	// Anchor is the inclusive turn cursor a cross-turn listing continues from.
	Anchor *string `json:"anchor,omitempty"`
	// TurnID scopes a cursor that continues one turn's embedded page.
	TurnID string `json:"turnId,omitempty"`
	// After is the last fact this page returned.
	After *turnMetadataFactKey `json:"after,omitempty"`
	// Rollout is the source rollout the continued turn's facts came from
	// (Rust #69503). Older cursors omit it and resume against the thread ID.
	Rollout *string `json:"rollout,omitempty"`
}

func (c turnMetadataCursor) encode() (*string, error) {
	encoded, err := json.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("failed to encode metadata cursor: %w", err)
	}
	value := string(encoded)
	return &value, nil
}

// openReader returns a read-only cache handle for a page that carries verified
// metadata positions. It returns nil when no turn is eligible, when the cache is
// not initialized, or when setup does not finish inside the read wait.
func (c *TurnMetadataCache) openReader(turns []state.ThreadHistoryTurn) *sql.DB {
	if c == nil {
		return nil
	}
	eligible := false
	for _, turn := range turns {
		if turn.MetadataSource() != nil {
			eligible = true
			break
		}
	}
	if !eligible {
		return nil
	}
	opened := make(chan *sql.DB, 1)
	go func() {
		opened <- c.readerPool()
	}()
	select {
	case db := <-opened:
		return db
	case <-time.After(turnMetadataReadWait):
		return nil
	}
}

// readerPool opens the cache read-only once and reuses it afterwards. A cache
// whose format does not match is left to the writer to reinitialize.
func (c *TurnMetadataCache) readerPool() *sql.DB {
	if c == nil {
		return nil
	}
	c.readerMu.Lock()
	defer c.readerMu.Unlock()
	if c.reader != nil || c.closed {
		return c.reader
	}
	path := c.cachePath()
	if path == "" {
		return nil
	}
	db, err := c.sqlite.OpenReadOnly(context.Background(), path)
	if err != nil {
		return nil
	}
	var version int64
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != turnMetadataCacheFormat {
		_ = db.Close()
		return nil
	}
	c.reader = db
	return db
}

// listMetadata pages saved facts across a thread or one of its turns (Rust
// `TurnCache::list`).
func (r *Router) listThreadMetadata(params ThreadMetadataListParams) (*ThreadMetadataListResponse, error) {
	limit := turnMetadataPageRecords
	if params.Limit != nil {
		limit = *params.Limit
	}
	if limit < 1 {
		limit = 1
	}
	if limit > turnMetadataPageRecords {
		limit = turnMetadataPageRecords
	}
	var anchor *string
	var after *turnMetadataFactKey
	var sourceRollout *string
	if params.Cursor != nil {
		var cursor turnMetadataCursor
		if err := json.Unmarshal([]byte(*params.Cursor), &cursor); err != nil {
			return nil, invalidThreadMetadataCursor()
		}
		switch {
		case cursor.TurnID == "" && params.TurnID == nil && cursor.Anchor != nil:
			anchor, after = cursor.Anchor, cursor.After
			rollout := params.ThreadID
			if cursor.Rollout != nil && strings.TrimSpace(*cursor.Rollout) != "" {
				rollout = strings.TrimSpace(*cursor.Rollout)
			}
			sourceRollout = &rollout
		case cursor.TurnID != "" && params.TurnID != nil && cursor.TurnID == *params.TurnID:
			after = cursor.After
		default:
			return nil, invalidThreadMetadataCursor()
		}
	}
	page, err := r.state.ListThreadHistoryTurns(context.Background(), state.ThreadHistoryListTurnsParams{
		ThreadID:       params.ThreadID,
		Cursor:         anchor,
		PageSize:       turnMetadataTurnPageSize,
		SortDirection:  state.ThreadHistorySortDesc,
		ItemsView:      state.ThreadHistoryItemsNotLoaded,
		IncludeSources: true,
		TurnID:         params.TurnID,
	})
	if err != nil {
		return nil, paginatedThreadHistoryError(err, false)
	}
	db := r.turnMetadata.openReader(page.Turns)
	response := &ThreadMetadataListResponse{}
	for _, turn := range page.Turns {
		remaining := limit - len(response.Data)
		records := turnMetadataRecords(db, turn, turnMetadataAfterFor(turn, anchor, after, sourceRollout), remaining)
		if records == nil {
			response.UnavailableTurnIDs = append(response.UnavailableTurnIDs, turn.TurnID)
			continue
		}
		response.Data = append(response.Data, records.Data...)
		if records.NextCursor != nil {
			response.NextCursor = records.NextCursor
			return response, nil
		}
	}
	if page.NextCursor != nil {
		cursor := turnMetadataCursor{Anchor: page.NextCursor}
		next, err := cursor.encode()
		if err != nil {
			return nil, err
		}
		response.NextCursor = next
	}
	return response, nil
}

// turnMetadataAfterFor keeps a cross-turn continuation scoped to the anchored
// turn: only the turn whose cursor the listing continued from may resume, and
// only when the facts came from the cursor's source rollout (Rust #69503).
func turnMetadataAfterFor(turn state.ThreadHistoryTurn, anchor *string, after *turnMetadataFactKey, source *string) *turnMetadataFactKey {
	if after == nil {
		return nil
	}
	// A turn-scoped listing publishes no per-turn cursor (Rust keeps
	// `StoredTurn.cursor` unset when `turn_id` scopes the page), so both sides
	// being absent is the match that lets the continuation resume.
	cursor := turn.Cursor()
	if cursor == nil || anchor == nil {
		if cursor != nil || anchor != nil {
			return nil
		}
	} else if *cursor != *anchor {
		return nil
	}
	// A replacement turn can reuse the discarded turn's ordinal, so the anchor
	// alone does not identify which rollout's facts the cursor saw.
	if source != nil {
		metadataSource := turn.MetadataSource()
		if metadataSource == nil || metadataSource.RolloutID != *source {
			return nil
		}
	}
	return after
}

// turnMetadataRecords reads one turn's facts after a key. It returns nil when
// the turn has no verified position or when the cache cannot answer for it,
// which tells clients to fall back to the turn's original items.
func turnMetadataRecords(db *sql.DB, turn state.ThreadHistoryTurn, after *turnMetadataFactKey, limit int) *ThreadTurnMetadataPage {
	source := turn.MetadataSource()
	if db == nil || source == nil {
		return nil
	}
	ordinal, index := int64(-9223372036854775808), int64(-1)
	if after != nil {
		ordinal, index = after.Ordinal, after.Index
	}
	// An absent turn is unavailable; a matched turn without facts yields a single
	// row whose ordinal is NULL.
	rows, err := db.Query(`
SELECT f.ordinal, f.fact_index, f.payload, f.item_id FROM turns t
LEFT JOIN facts f ON f.turn = t.id AND f.ordinal IS NOT t.final_agent_ordinal
    AND (f.ordinal > ? OR (f.ordinal = ? AND f.fact_index > ?))
WHERE t.rollout = ? AND t.turn_id = ? AND t.position = ?
  AND NOT EXISTS (SELECT 1 FROM facts WHERE turn = t.id AND payload IS NULL
                  AND ordinal IS NOT t.final_agent_ordinal)
ORDER BY f.ordinal, f.fact_index LIMIT ?`,
		ordinal, ordinal, index, source.RolloutID, turn.TurnID, source.Position, limit+1)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var page *ThreadTurnMetadataPage
	for rows.Next() {
		var factOrdinal, factIndex sql.NullInt64
		var payload []byte
		var itemID sql.NullString
		if err := rows.Scan(&factOrdinal, &factIndex, &payload, &itemID); err != nil {
			return nil
		}
		if page == nil {
			page = &ThreadTurnMetadataPage{}
		}
		if !factOrdinal.Valid {
			break
		}
		if len(page.Data) == limit {
			next := turnMetadataCursor{TurnID: turn.TurnID, After: after}
			if cursor := turn.Cursor(); cursor != nil {
				rollout := source.RolloutID
				next = turnMetadataCursor{Anchor: cursor, After: after, Rollout: &rollout}
			} else if after == nil {
				return nil
			}
			encoded, err := next.encode()
			if err != nil {
				return nil
			}
			page.NextCursor = encoded
			break
		}
		var record ThreadTurnMetadataRecord
		if len(payload) == 0 || json.Unmarshal(payload, &record) != nil {
			return nil
		}
		page.Data = append(page.Data, ThreadMetadataEntry{
			TurnID:           turn.TurnID,
			SourceItemID:     turnMetadataSourceItemID(itemID),
			FirstSeenOrdinal: factOrdinal.Int64,
			Record:           record,
		})
		after = &turnMetadataFactKey{Ordinal: factOrdinal.Int64, Index: factIndex.Int64}
	}
	if err := rows.Err(); err != nil {
		return nil
	}
	return page
}

func invalidThreadMetadataCursor() error {
	return jsonRPCInvalidRequest("invalid metadata cursor for this listing")
}

// turnMetadataSourceItemID reports the originating item when the stored fact
// recorded one; completion-captured facts have no source item.
func turnMetadataSourceItemID(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	itemID := value.String
	return &itemID
}
