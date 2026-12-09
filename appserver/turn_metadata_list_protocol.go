package appserver

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Experimental saved-metadata paging (Rust #66420
// `app-server-protocol/src/protocol/v2/turn_metadata.rs`). `thread/turns/list`
// summaries carry the first page of a completed turn's saved facts, and
// `thread/metadata/list` browses them across a thread or continues an embedded
// page. A null `metadata` value or a turn named in `unavailableTurnIds` tells
// clients to fall back to the turn's original items.

// ThreadMetadataListParams selects one metadata page.
type ThreadMetadataListParams struct {
	ThreadID string `json:"threadId"`
	// TurnID scopes the list to one turn; repeated pages must repeat the scope.
	TurnID *string `json:"turnId,omitempty"`
	// Cursor continues this list or an embedded turn summary page.
	Cursor *string `json:"cursor,omitempty"`
	// Limit caps the records returned, defaulting to 128 and capped at 128.
	Limit *int `json:"limit,omitempty"`
}

func (p *ThreadMetadataListParams) Validate() error {
	if p == nil || strings.TrimSpace(p.ThreadID) == "" {
		return fmt.Errorf("%w: threadId is required", ErrInvalidRequest)
	}
	if p.Limit != nil && *p.Limit < 0 {
		return invalidLimitError()
	}
	return nil
}

// ThreadMetadataEntry is one saved fact. One original item can produce several
// entries across pages.
type ThreadMetadataEntry struct {
	TurnID string `json:"turnId"`
	// SourceItemID is the original history item for disclosure, or null for
	// facts captured at turn completion.
	SourceItemID *string `json:"sourceItemId"`
	// FirstSeenOrdinal is the rollout ordinal of the originating item or
	// completion event.
	FirstSeenOrdinal int64 `json:"firstSeenOrdinal"`
	// Record is the typed fact.
	Record ThreadTurnMetadataRecord `json:"record"`
}

// ThreadTurnMetadataPage is a page of facts for one turn. A null NextCursor
// marks the end of that turn's records.
type ThreadTurnMetadataPage struct {
	Data       []ThreadMetadataEntry `json:"data"`
	NextCursor *string               `json:"nextCursor"`
}

// MarshalJSON keeps the record list an array even when empty.
func (p ThreadTurnMetadataPage) MarshalJSON() ([]byte, error) {
	data := p.Data
	if data == nil {
		data = []ThreadMetadataEntry{}
	}
	return json.Marshal(struct {
		Data       []ThreadMetadataEntry `json:"data"`
		NextCursor *string               `json:"nextCursor"`
	}{Data: data, NextCursor: p.NextCursor})
}

// ThreadMetadataListResponse is one page across a thread or one of its turns.
type ThreadMetadataListResponse struct {
	// Data is newest turns first, in source order within each turn.
	Data []ThreadMetadataEntry `json:"data"`
	// NextCursor continues the same scope, including after an empty page.
	NextCursor *string `json:"nextCursor"`
	// UnavailableTurnIDs names the visible turns scanned on this page whose
	// metadata is pending or unavailable.
	UnavailableTurnIDs []string `json:"unavailableTurnIds"`
}

// MarshalJSON keeps both lists arrays even when empty.
func (r ThreadMetadataListResponse) MarshalJSON() ([]byte, error) {
	data := r.Data
	if data == nil {
		data = []ThreadMetadataEntry{}
	}
	unavailable := r.UnavailableTurnIDs
	if unavailable == nil {
		unavailable = []string{}
	}
	return json.Marshal(struct {
		Data               []ThreadMetadataEntry `json:"data"`
		NextCursor         *string               `json:"nextCursor"`
		UnavailableTurnIDs []string              `json:"unavailableTurnIds"`
	}{Data: data, NextCursor: r.NextCursor, UnavailableTurnIDs: unavailable})
}

// metadataAt returns the saved-metadata page aligned with turn index i.
func (p *TurnsPage) metadataAt(i int) *ThreadTurnMetadataPage {
	if p == nil || i < 0 || i >= len(p.Metadata) {
		return nil
	}
	return p.Metadata[i]
}

// marshalTurnsListTurn renders one `thread/turns/list` entry: the turn's own
// fields flattened beside a `metadata` member that is always present, null when
// the turn's saved facts are unavailable (Rust `ThreadTurnsListTurn`).
func marshalTurnsListTurn(turn *Turn, metadata *ThreadTurnMetadataPage) (json.RawMessage, error) {
	turnJSON, err := json.Marshal(turn)
	if err != nil {
		return nil, err
	}
	if len(turnJSON) < 2 || turnJSON[len(turnJSON)-1] != '}' {
		return nil, fmt.Errorf("turn %q did not marshal as a JSON object", turn.ID)
	}
	metadataJSON, err := json.Marshal(metadata)
	if err != nil {
		return nil, err
	}
	entry := make([]byte, 0, len(turnJSON)+len(metadataJSON)+16)
	entry = append(entry, turnJSON[:len(turnJSON)-1]...)
	entry = append(entry, `,"metadata":`...)
	entry = append(entry, metadataJSON...)
	entry = append(entry, '}')
	return entry, nil
}
