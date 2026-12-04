package appserver

import "encoding/json"

// Experimental per-turn metadata records derived from verified local history
// (Rust #65571 `app-server-protocol/src/protocol/v2/turn_metadata.rs`). Search
// occurrences and result links can span multiple entries for the same item, so
// one web-search item may produce more than one record; the singular query is
// carried only on the item's first record. Rust keeps the extraction and cache
// that consume these records behind `cfg(test)`, so Go models the wire records
// only.

// ThreadTurnSearchLink is one result link carried by a web-search record.
type ThreadTurnSearchLink struct {
	URL string `json:"url"`
	// Title is null when the stored item recorded no title.
	Title *string `json:"title"`
}

// ThreadTurnMetadataWebSearch is one web-search record page.
type ThreadTurnMetadataWebSearch struct {
	// Query is the search action's singular query, carried only on the item's
	// first record.
	Query *string `json:"query"`
	// Queries always serialize, even when empty.
	Queries []string `json:"queries"`
	// ViewedURL is set on the record that reports a visited URL.
	ViewedURL *string `json:"viewedUrl"`
	// Links always serialize, even when empty.
	Links []ThreadTurnSearchLink `json:"links"`
}

// ThreadTurnMetadataRecord is one record of a turn's metadata page. Rust tags
// the enum with `type` in camelCase, so a web-search record carries
// `"type":"webSearch"` beside the flattened record fields.
type ThreadTurnMetadataRecord struct {
	Type string `json:"type"`
	ThreadTurnMetadataWebSearch
}

// ThreadTurnMetadataWebSearchRecordType is the wire tag of a web-search record.
const ThreadTurnMetadataWebSearchRecordType = "webSearch"

// threadTurnMetadataWebSearchFields is the flattened wire body of a web-search
// record. Rust's `Vec` members serialize as arrays, so a Go nil slice is
// normalized to an empty array instead of null.
type threadTurnMetadataWebSearchFields struct {
	Query     *string                `json:"query"`
	Queries   []string               `json:"queries"`
	ViewedURL *string                `json:"viewedUrl"`
	Links     []ThreadTurnSearchLink `json:"links"`
}

func (w ThreadTurnMetadataWebSearch) wireFields() threadTurnMetadataWebSearchFields {
	queries := w.Queries
	if queries == nil {
		queries = []string{}
	}
	links := w.Links
	if links == nil {
		links = []ThreadTurnSearchLink{}
	}
	return threadTurnMetadataWebSearchFields{
		Query:     w.Query,
		Queries:   queries,
		ViewedURL: w.ViewedURL,
		Links:     links,
	}
}

// MarshalJSON keeps the record members Rust always emits.
func (w ThreadTurnMetadataWebSearch) MarshalJSON() ([]byte, error) {
	return json.Marshal(w.wireFields())
}

// threadTurnMetadataRecordWire keeps the flattened body beside the enum tag.
type threadTurnMetadataRecordWire struct {
	Type string `json:"type"`
	threadTurnMetadataWebSearchFields
}

// MarshalJSON emits the tagged record Rust serializes for `WebSearch`.
func (r ThreadTurnMetadataRecord) MarshalJSON() ([]byte, error) {
	return json.Marshal(threadTurnMetadataRecordWire{
		Type:                              r.Type,
		threadTurnMetadataWebSearchFields: r.ThreadTurnMetadataWebSearch.wireFields(),
	})
}
