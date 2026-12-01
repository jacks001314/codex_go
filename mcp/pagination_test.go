package mcp

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCollectMCPPaginatedPreservesValidPages(t *testing.T) {
	var cursors []string
	items, err := collectMCPPaginated(context.Background(), "tools/list", time.Second, func(_ context.Context, cursor *string) ([]string, *string, error) {
		if cursor == nil {
			cursors = append(cursors, "<nil>")
			next := "second"
			return []string{"first"}, &next, nil
		}
		cursors = append(cursors, *cursor)
		return []string{"second"}, nil, nil
	})
	if err != nil || strings.Join(items, ",") != "first,second" || strings.Join(cursors, ",") != "<nil>,second" {
		t.Fatalf("items=%#v cursors=%#v error=%v", items, cursors, err)
	}
}

// TestCollectMCPPaginatedRecordsToolsListPageSpansLikeRust mirrors Rust #65060:
// one `mcp.tools.list_page` span per `tools/list` request, tagged with whether
// that request carried a cursor, while other paginated methods stay untraced.
func TestCollectMCPPaginatedRecordsToolsListPageSpansLikeRust(t *testing.T) {
	tracer := installRecordingCatalogTracer(t)
	_, err := collectMCPPaginated(context.Background(), "tools/list", time.Second, func(_ context.Context, cursor *string) ([]string, *string, error) {
		if cursor == nil {
			next := "second"
			return []string{"first"}, &next, nil
		}
		return []string{"second"}, nil, nil
	})
	if err != nil {
		t.Fatalf("collect tools/list: %v", err)
	}
	assertCatalogSpans(t, tracer, []string{"mcp.tools.list_page", "mcp.tools.list_page"})
	if got := tracer.attributes[0]["mcp.has_cursor"]; got != "false" {
		t.Fatalf("first page mcp.has_cursor = %q, want false", got)
	}
	if got := tracer.attributes[1]["mcp.has_cursor"]; got != "true" {
		t.Fatalf("second page mcp.has_cursor = %q, want true", got)
	}

	tracer.names = nil
	tracer.attributes = nil
	tracer.ends = 0
	if _, err := collectMCPPaginated(context.Background(), "resources/list", time.Second, func(_ context.Context, _ *string) ([]string, *string, error) {
		return []string{"resource"}, nil, nil
	}); err != nil {
		t.Fatalf("collect resources/list: %v", err)
	}
	if len(tracer.names) != 0 {
		t.Fatalf("resources/list spans = %v, want none", tracer.names)
	}
}

func TestCollectMCPPaginatedRejectsCatalogBounds(t *testing.T) {
	t.Run("pages", func(t *testing.T) {
		var requests atomic.Int32
		_, err := collectMCPPaginated(context.Background(), "tools/list", time.Second, func(_ context.Context, _ *string) ([]struct{}, *string, error) {
			page := requests.Add(1)
			next := fmt.Sprintf("page-%d", page)
			return nil, &next, nil
		})
		if err == nil || err.Error() != "tools/list exceeded the pagination limit of 100 pages" || requests.Load() != maxMCPCatalogPages {
			t.Fatalf("error=%v requests=%d", err, requests.Load())
		}
	})

	t.Run("items single page", func(t *testing.T) {
		_, err := collectMCPPaginated(context.Background(), "tools/list", time.Second, func(_ context.Context, _ *string) ([]struct{}, *string, error) {
			return make([]struct{}, maxMCPCatalogItems+1), nil, nil
		})
		if err == nil || err.Error() != "tools/list exceeded the catalog limit of 2048 items" {
			t.Fatalf("error=%v", err)
		}
	})

	t.Run("items across pages", func(t *testing.T) {
		_, err := collectMCPPaginated(context.Background(), "resources/list", time.Second, func(_ context.Context, cursor *string) ([]struct{}, *string, error) {
			if cursor == nil {
				next := "last"
				return make([]struct{}, maxMCPCatalogItems), &next, nil
			}
			return []struct{}{{}}, nil, nil
		})
		if err == nil || err.Error() != "resources/list exceeded the catalog limit of 2048 items" {
			t.Fatalf("error=%v", err)
		}
	})

	t.Run("cursor bytes", func(t *testing.T) {
		var requests atomic.Int32
		_, err := collectMCPPaginated(context.Background(), "resources/list", time.Second, func(_ context.Context, _ *string) ([]struct{}, *string, error) {
			requests.Add(1)
			next := strings.Repeat("x", maxMCPPaginationCursorBytes+1)
			return nil, &next, nil
		})
		if err == nil || err.Error() != "resources/list returned a pagination cursor exceeding 65536 bytes" || requests.Load() != 1 {
			t.Fatalf("error=%v requests=%d", err, requests.Load())
		}
	})

	t.Run("repeated cursor", func(t *testing.T) {
		var page int
		_, err := collectMCPPaginated(context.Background(), "resources/templates/list", time.Second, func(_ context.Context, _ *string) ([]struct{}, *string, error) {
			cursors := []string{"first", "second", "first"}
			next := cursors[page]
			page++
			return nil, &next, nil
		})
		if err == nil || err.Error() != "resources/templates/list returned a repeated pagination cursor" || page != 3 {
			t.Fatalf("error=%v pages=%d", err, page)
		}
	})
}

func TestCollectMCPPaginatedAppliesOneOverallTimeout(t *testing.T) {
	timeout := 20 * time.Millisecond
	_, err := collectMCPPaginated(context.Background(), "resources/list", timeout, func(ctx context.Context, _ *string) ([]struct{}, *string, error) {
		<-ctx.Done()
		return nil, nil, ctx.Err()
	})
	if err == nil || err.Error() != "resources/list pagination timed out after 20ms" {
		t.Fatalf("error=%v", err)
	}
}

func TestCollectMCPPaginatedWithLimitAllowsLargerCodexAppsCatalogs(t *testing.T) {
	// Host-owned codex_apps may return up to maxCodexAppsCatalogItems total.
	items, err := collectMCPPaginatedWithLimit(context.Background(), "tools/list", time.Second, maxCodexAppsCatalogItems, func(_ context.Context, cursor *string) ([]struct{}, *string, error) {
		if cursor == nil {
			next := "last"
			return make([]struct{}, maxCodexAppsCatalogItems-1), &next, nil
		}
		return []struct{}{{}}, nil, nil
	})
	if err != nil || len(items) != maxCodexAppsCatalogItems {
		t.Fatalf("items=%d error=%v", len(items), err)
	}
	// A single oversized page must still be rejected above the codex_apps limit.
	_, err = collectMCPPaginatedWithLimit(context.Background(), "tools/list", time.Second, maxCodexAppsCatalogItems, func(_ context.Context, _ *string) ([]struct{}, *string, error) {
		return make([]struct{}, maxCodexAppsCatalogItems+1), nil, nil
	})
	if err == nil || err.Error() != "tools/list exceeded the catalog limit of 8192 items" {
		t.Fatalf("error=%v", err)
	}
}

func TestMCPServerConfigCatalogItemLimit(t *testing.T) {
	if got := mcpCatalogItemLimit(nil); got != maxMCPCatalogItems {
		t.Fatalf("default limit = %d, want %d", got, maxMCPCatalogItems)
	}
	if got := mcpCatalogItemLimit(&ServerConfig{}); got != maxMCPCatalogItems {
		t.Fatalf("zero-value limit = %d, want %d", got, maxMCPCatalogItems)
	}
	config := ServerConfig{CatalogItemLimit: maxCodexAppsCatalogItems}
	if got := mcpCatalogItemLimit(&config); got != maxCodexAppsCatalogItems {
		t.Fatalf("codex_apps limit = %d, want %d", got, maxCodexAppsCatalogItems)
	}
}
