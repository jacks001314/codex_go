package appserver

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// Mirrors Rust #65571's protocol surface: the experimental per-turn metadata
// records use camelCase members, an optional singular query, and a `type` tag
// whose only variant is the camelCase `webSearch`.
func TestThreadTurnMetadataProtocolTypesLikeRust(t *testing.T) {
	root := rustAppserverRustRoot(t)
	source := readRustProtocolSource(t, filepath.Join(root, "app-server-protocol", "src", "protocol", "v2", "turn_metadata.rs"))
	for _, want := range []string{
		"pub struct ThreadTurnMetadataWebSearch {",
		"pub struct ThreadTurnSearchLink {",
		"pub enum ThreadTurnMetadataRecord {",
		"WebSearch(ThreadTurnMetadataWebSearch),",
		"Steer(ThreadTurnMetadataSteer),",
		"SteerInlineImage {",
		"Attachment(ThreadTurnMetadataAttachment),",
		"pub struct ThreadTurnMetadataSteer {",
		"pub struct ThreadTurnMetadataAttachment {",
		"pub content_index: u32,",
		"pub client_id: Option<String>,",
		"pub input: super::UserInput,",
		`#[serde(tag = "type", rename_all = "camelCase")]`,
		"pub query: Option<String>,",
		"pub queries: Vec<String>,",
		"pub viewed_url: Option<String>,",
		"pub links: Vec<ThreadTurnSearchLink>,",
		`pub url: String,`,
		"pub title: Option<String>,",
	} {
		if !strings.Contains(source, want) {
			t.Fatalf("Rust turn_metadata.rs no longer declares %q", want)
		}
	}

	query := "codex app server"
	viewed := "https://example.test/docs"
	title := "Docs"
	record := ThreadTurnMetadataRecord{
		Type: ThreadTurnMetadataWebSearchRecordType,
		ThreadTurnMetadataWebSearch: ThreadTurnMetadataWebSearch{
			Query:     &query,
			Queries:   []string{"codex app server"},
			ViewedURL: &viewed,
			Links:     []ThreadTurnSearchLink{{URL: viewed, Title: &title}, {URL: "https://example.test/bare"}},
		},
	}
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("marshal record: %v", err)
	}
	want := `{"type":"webSearch","query":"codex app server","queries":["codex app server"],` +
		`"viewedUrl":"https://example.test/docs","links":[` +
		`{"url":"https://example.test/docs","title":"Docs"},` +
		`{"url":"https://example.test/bare","title":null}]}`
	if string(encoded) != want {
		t.Fatalf("record = %s, want %s", encoded, want)
	}

	// A record without a singular query, visited URL, or links still serializes
	// the collection members Rust always emits, and Rust Vec members stay
	// arrays rather than null.
	sparse, err := json.Marshal(ThreadTurnMetadataRecord{Type: ThreadTurnMetadataWebSearchRecordType})
	if err != nil {
		t.Fatalf("marshal sparse record: %v", err)
	}
	if string(sparse) != `{"type":"webSearch","query":null,"queries":[],"viewedUrl":null,"links":[]}` {
		t.Fatalf("sparse record = %s", sparse)
	}

	var decoded ThreadTurnMetadataRecord
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode record: %v", err)
	}
	if decoded.Type != ThreadTurnMetadataWebSearchRecordType || decoded.Query == nil || *decoded.Query != query ||
		len(decoded.Queries) != 1 || len(decoded.Links) != 2 || decoded.Links[1].Title != nil {
		t.Fatalf("decoded record = %+v", decoded)
	}
}
