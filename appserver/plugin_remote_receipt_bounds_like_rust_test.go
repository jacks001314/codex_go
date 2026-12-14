package appserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex_go/plugin"
)

// Rust #68024: oversized remote plugin ids are rejected before any bundle
// download, receipts go through the bounded reader, and cache writes serialize
// per codex home.

func TestRemoteBundleRejectsOversizedPluginIDBeforeDownloadLikeRust(t *testing.T) {
	client := &receiptTestClient{}
	version := "1.0.0"
	bundleURL := "https://example.invalid/bundle.tar.gz"
	candidate := remoteInstalledPlugin{ID: strings.Repeat("a", plugin.MaxRemotePluginIDBytes+1), Name: "linear"}
	candidate.Release.Version = &version
	candidate.Release.BundleDownloadURL = &bundleURL
	_, err := ensureRemoteInstalledPluginCacheWithKeys(context.Background(), client, t.TempDir(), remoteInstalledGlobalMarketplace, candidate, remotePluginArchiveSigningContext{}, nil)
	if err == nil || !strings.Contains(err.Error(), "remote plugin ID exceeds its byte limit") {
		t.Fatalf("ensureRemoteInstalledPluginCacheWithKeys() error = %v", err)
	}
	if client.calls != 0 {
		t.Fatalf("download attempted %d times before the id check", client.calls)
	}
}

func TestWriteRemotePluginInstallMetadataRejectsOversizedIDLikeRust(t *testing.T) {
	if err := writeRemotePluginInstallMetadata(t.TempDir(), strings.Repeat("a", plugin.MaxRemotePluginIDBytes+1)); err == nil {
		t.Fatal("oversized remote plugin id must not be persisted")
	}
}

func TestReadRemotePluginInstallMetadataBoundsReceiptLikeRust(t *testing.T) {
	pluginBase := t.TempDir()
	oversized := []byte(strings.Repeat(" ", int(plugin.MaxRemoteInstallMetadataBytes)+1))
	if err := os.WriteFile(filepath.Join(pluginBase, remotePluginInstallMetadataFilename), oversized, 0o644); err != nil {
		t.Fatalf("write receipt: %v", err)
	}
	if _, err := readRemotePluginInstallMetadata(pluginBase); err == nil || !strings.Contains(err.Error(), "remote installation metadata exceeds its byte limit") {
		t.Fatalf("readRemotePluginInstallMetadata() error = %v", err)
	}
}

func TestRemotePluginCacheWritesSerializePerHomeLikeRust(t *testing.T) {
	home := t.TempDir()
	first := lockRemotePluginCache(home)

	acquired := make(chan struct{})
	go func() {
		second := lockRemotePluginCache(home)
		second()
		close(acquired)
	}()
	select {
	case <-acquired:
		t.Fatal("a second writer acquired the same codex home while the first held it")
	case <-time.After(100 * time.Millisecond):
	}
	first()
	select {
	case <-acquired:
	case <-time.After(5 * time.Second):
		t.Fatal("the second writer did not acquire the codex home after release")
	}

	other := lockRemotePluginCache(t.TempDir())
	other()
}
