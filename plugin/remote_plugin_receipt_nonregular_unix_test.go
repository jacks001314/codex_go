//go:build !windows

package plugin

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRemotePluginReceiptRejectsSymlinkLikeRust(t *testing.T) {
	store, pluginID := receiptBoundsTestStore(t)
	path := store.remotePluginInstallMetadataPath(pluginID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create receipt dir: %v", err)
	}
	target := filepath.Join(t.TempDir(), "receipt.json")
	if err := os.WriteFile(target, []byte(`{"schema_version":1,"remote_plugin_id":"drive"}`), 0o644); err != nil {
		t.Fatalf("write receipt target: %v", err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := store.RemotePluginID(pluginID); err == nil {
		t.Fatal("symlinked receipt must not be read")
	}
}

func TestRemotePluginReceiptRejectsFIFOLikeRust(t *testing.T) {
	store, pluginID := receiptBoundsTestStore(t)
	path := store.remotePluginInstallMetadataPath(pluginID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create receipt dir: %v", err)
	}
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := store.RemotePluginID(pluginID)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("FIFO receipt must not be read")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reading a FIFO receipt blocked")
	}
}
