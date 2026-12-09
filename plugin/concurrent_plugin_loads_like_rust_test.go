package plugin

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// Mirrors Rust #66483: every configured plugin load starts before any result is
// consumed, and results keep configured order.
func TestConcurrentPluginLoadsUnboundedAndOrderLikeRust(t *testing.T) {
	const count = 10
	var active atomic.Int64
	var maxActive atomic.Int64
	entered := make(chan struct{}, count)
	release := make(chan struct{})
	go func() {
		for index := 0; index < count; index++ {
			<-entered
		}
		close(release)
	}()
	results := loadPluginsConcurrently(count, func(index int) int {
		current := active.Add(1)
		for {
			seen := maxActive.Load()
			if current <= seen || maxActive.CompareAndSwap(seen, current) {
				break
			}
		}
		entered <- struct{}{}
		select {
		case <-release:
		case <-time.After(2 * time.Second):
		}
		active.Add(-1)
		return index * 10
	})
	if len(results) != count {
		t.Fatalf("results = %d, want %d", len(results), count)
	}
	for index, result := range results {
		if result != index*10 {
			t.Fatalf("result[%d] = %d, want %d (order must be preserved)", index, result, index*10)
		}
	}
	if got := maxActive.Load(); got != count {
		t.Fatalf("max concurrent loads = %d, want all %d", got, count)
	}
}

// Mirrors Rust #57819: a marketplace manifest loads its plugins concurrently but
// reports details in manifest order, which decides duplicate MCP precedence.
func TestMarketplaceManifestKeepsPluginOrderLikeRust(t *testing.T) {
	root := t.TempDir()
	const manifest = `{
  "name": "test",
  "plugins": [
    {"name": "plugin-02"},
    {"name": "plugin-00"},
    {"name": "plugin-01"}
  ]
}`
	manifestPath := filepath.Join(root, "marketplace.json")
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	details, err := loadMarketplaceManifest(Marketplace{Name: "test", RootPath: root}, manifestPath, disabledManifestCache())
	if err != nil {
		t.Fatalf("load marketplace manifest: %v", err)
	}
	want := []string{"plugin-02", "plugin-00", "plugin-01"}
	if len(details) != len(want) {
		t.Fatalf("details = %#v", details)
	}
	for index, name := range want {
		if details[index].Summary.Name != name {
			t.Fatalf("details[%d] = %q, want %q", index, details[index].Summary.Name, name)
		}
	}
}
