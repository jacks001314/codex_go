package codexapi

import (
	"encoding/json"
	"strings"
	"testing"
)

// Rust #65158: a Git result that lands during connection setup replaces the
// snapshot the frame was going to send, without touching any other field.
func TestRefreshTurnMetadataWorkspacesPicksUpLateGitResultsLikeRust(t *testing.T) {
	hasChanges := false
	current := metadataDocWithWorkspaces(t, map[string]ClientWorkspaceMetadata{
		"/repo": {LatestGitCommitHash: "abc123"},
	})
	refreshed := RefreshTurnMetadataWorkspaces(current, map[string]ClientWorkspaceMetadata{
		"/repo": {LatestGitCommitHash: "abc123", HasChanges: &hasChanges},
	})
	if refreshed == nil {
		t.Fatal("a changed snapshot must refresh the document")
	}
	document := decodeMetadataDoc(t, refreshed)
	if document[TurnIDKey] != "turn-1" {
		t.Fatalf("frame fields must survive the refresh: %#v", document)
	}
	workspaces := documentWorkspaces(document)
	if workspaces["/repo"].HasChanges == nil || *workspaces["/repo"].HasChanges {
		t.Fatalf("late has_changes = %#v, want false", workspaces["/repo"].HasChanges)
	}
	if again := RefreshTurnMetadataWorkspaces(refreshed, workspaces); again != nil {
		t.Fatalf("an unchanged snapshot must not rewrite the document: %#v", again)
	}
}

// Rust #65158: when the refreshed snapshot only fits by dropping a remote URL the
// earlier frame already sent, the earlier snapshot is kept.
func TestRefreshTurnMetadataWorkspacesKeepsSentRemoteURLsLikeRust(t *testing.T) {
	sent := map[string]ClientWorkspaceMetadata{
		"/repo": {AssociatedRemoteURLs: map[string]string{"origin": "https://example.test/" + strings.Repeat("a", 40)}},
	}
	current := metadataDocWithWorkspaces(t, sent)
	late := map[string]ClientWorkspaceMetadata{
		"/repo": {
			AssociatedRemoteURLs: map[string]string{"origin": "https://example.test/" + strings.Repeat("a", 40)},
			LatestGitCommitHash:  strings.Repeat("f", MaxTurnMetadataBytes),
		},
	}
	if len(mustMarshal(t, turnMetadataWithWorkspaces(decodeMetadataDoc(t, current), late))) <= MaxTurnMetadataBytes {
		t.Fatal("the fixture must overflow the metadata limit")
	}
	refreshed := RefreshTurnMetadataWorkspaces(current, late)
	if refreshed == nil {
		t.Fatal("an overflow must still answer with a document to send")
	}
	workspaces := documentWorkspaces(decodeMetadataDoc(t, refreshed))
	if workspaces["/repo"].AssociatedRemoteURLs["origin"] != sent["/repo"].AssociatedRemoteURLs["origin"] {
		t.Fatalf("the sent remote URL must be kept: %#v", workspaces["/repo"].AssociatedRemoteURLs)
	}
	if workspaces["/repo"].LatestGitCommitHash != "" {
		t.Fatalf("the overflowing update must be dropped: %#v", workspaces["/repo"])
	}
}

// Rust #65158: a URL that never fit in the earlier snapshot must not block a late
// Git update.
func TestRefreshTurnMetadataWorkspacesAllowsUpdateWhenEarlierURLNeverFitLikeRust(t *testing.T) {
	late := map[string]ClientWorkspaceMetadata{
		"/repo": {LatestGitCommitHash: "def456"},
	}
	current := metadataDocWithWorkspaces(t, map[string]ClientWorkspaceMetadata{
		"/repo": {LatestGitCommitHash: "abc123"},
	})
	refreshed := RefreshTurnMetadataWorkspaces(current, late)
	if refreshed == nil {
		t.Fatal("the update must be applied")
	}
	if got := documentWorkspaces(decodeMetadataDoc(t, refreshed))["/repo"].LatestGitCommitHash; got != "def456" {
		t.Fatalf("commit = %q, want def456", got)
	}
}

func metadataDocWithWorkspaces(t *testing.T, workspaces map[string]ClientWorkspaceMetadata) map[string]string {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{
		TurnIDKey:     "turn-1",
		WorkspacesKey: workspaces,
	})
	if err != nil {
		t.Fatalf("marshal document: %v", err)
	}
	return map[string]string{ClientCodexTurnMetadataHeader: string(encoded)}
}

func decodeMetadataDoc(t *testing.T, metadata map[string]string) map[string]any {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal([]byte(metadata[ClientCodexTurnMetadataHeader]), &document); err != nil {
		t.Fatalf("decode document: %v", err)
	}
	return document
}

func mustMarshal(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(encoded)
}
