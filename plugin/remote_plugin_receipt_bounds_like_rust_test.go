package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Rust #68024: receipts are bounded, non-regular files are rejected, and remote
// plugin ids are capped on both read and write.

func receiptBoundsTestStore(t *testing.T) (*PluginStore, *PluginId) {
	t.Helper()
	store, err := NewPluginStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewPluginStore() error = %v", err)
	}
	pluginID, err := NewPluginId("linear", "openai-curated")
	if err != nil {
		t.Fatalf("NewPluginId() error = %v", err)
	}
	if err := os.MkdirAll(store.PluginRoot(pluginID, "1.2.3"), 0o755); err != nil {
		t.Fatalf("create plugin root: %v", err)
	}
	return store, pluginID
}

func writeReceiptBoundsFile(t *testing.T, store *PluginStore, pluginID *PluginId, contents []byte) {
	t.Helper()
	path := store.remotePluginInstallMetadataPath(pluginID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create receipt dir: %v", err)
	}
	if err := os.WriteFile(path, contents, 0o644); err != nil {
		t.Fatalf("write receipt: %v", err)
	}
}

func TestRemotePluginReceiptRejectsOversizedMetadataLikeRust(t *testing.T) {
	store, pluginID := receiptBoundsTestStore(t)
	oversized := []byte(`{"schema_version":1,"remote_plugin_id":"` + strings.Repeat("a", int(MaxRemoteInstallMetadataBytes)) + `"}`)
	if int64(len(oversized)) <= MaxRemoteInstallMetadataBytes {
		t.Fatalf("fixture is %d bytes, want more than the limit", len(oversized))
	}
	writeReceiptBoundsFile(t, store, pluginID, oversized)
	if _, err := store.RemotePluginID(pluginID); err == nil || !strings.Contains(err.Error(), "remote installation metadata exceeds its byte limit") {
		t.Fatalf("RemotePluginID() error = %v", err)
	}
}

func TestRemotePluginReceiptRejectsOversizedRemotePluginIDLikeRust(t *testing.T) {
	store, pluginID := receiptBoundsTestStore(t)
	contents := []byte(`{"schema_version":1,"remote_plugin_id":"` + strings.Repeat("a", MaxRemotePluginIDBytes+1) + `"}`)
	writeReceiptBoundsFile(t, store, pluginID, contents)
	if _, err := store.RemotePluginID(pluginID); err == nil || !strings.Contains(err.Error(), "remote plugin ID exceeds its byte limit") {
		t.Fatalf("RemotePluginID() error = %v", err)
	}
}

func TestWriteRemotePluginIDRejectsOversizedIDLikeRust(t *testing.T) {
	store, pluginID := receiptBoundsTestStore(t)
	if err := store.WriteRemotePluginID(pluginID, strings.Repeat("a", MaxRemotePluginIDBytes+1)); err == nil || !strings.Contains(err.Error(), "remote plugin ID exceeds its byte limit") {
		t.Fatalf("WriteRemotePluginID() error = %v", err)
	}
	if err := store.WriteRemotePluginID(pluginID, strings.Repeat("b", MaxRemotePluginIDBytes)); err != nil {
		t.Fatalf("WriteRemotePluginID() at the limit error = %v", err)
	}
}

func TestRemotePluginReceiptMissingIsNotAnErrorLikeRust(t *testing.T) {
	store, pluginID := receiptBoundsTestStore(t)
	remoteID, err := store.RemotePluginID(pluginID)
	if err != nil || remoteID != "" {
		t.Fatalf("RemotePluginID() = (%q, %v), want the migration default", remoteID, err)
	}
}
