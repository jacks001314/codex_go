package turn

import (
	"context"
	"strings"
	"testing"

	"codex_go/codexapi"
	"codex_go/tool"
)

func TestWebSearchSchemaGatesLiteratureSearchLikeRust(t *testing.T) {
	properties := func(schema map[string]any) map[string]any {
		typed, _ := schema["properties"].(map[string]any)
		return typed
	}
	unsupported := properties(webSearchCommandsSchema(false))
	if _, ok := unsupported[LiteratureSearchQueryToolName]; ok {
		t.Fatal("literature_search_query present without model support")
	}
	supported := properties(webSearchCommandsSchema(true))
	for _, hidden := range []string{"finance", "weather", "sports", "time"} {
		if _, ok := supported[hidden]; ok {
			t.Fatalf("legacy command %q is still advertised", hidden)
		}
	}
	entry, ok := supported[LiteratureSearchQueryToolName].(map[string]any)
	if !ok {
		t.Fatal("literature_search_query missing with model support")
	}
	if entry["description"] != "Search for scientific papers. Open relevant papers and cite the primary sources you use." {
		t.Fatalf("description = %#v", entry["description"])
	}
}

func TestWebSearchDescriptionDefaultsToCompactLikeRust(t *testing.T) {
	legacy := webSearchRunDescription("global.openai.gpt-6.1-sol", false)
	if !strings.Contains(legacy, "## Examples") || !strings.Contains(legacy, "## Usage hints") {
		t.Fatalf("legacy description lost examples or hints")
	}

	compact := webSearchRunDescription("gpt-6.2-sol", false)
	if !strings.Contains(compact, "<situations_where_you_must_browse>") {
		t.Fatalf("compact description missing browse boundary")
	}
	if strings.Contains(compact, "## Examples") || strings.Contains(compact, "## Usage hints") {
		t.Fatalf("compact description retained legacy examples or hints")
	}
	if !strings.Contains(compact, "## Citations") {
		t.Fatalf("compact description lost citation guidance")
	}

	for _, slug := range []string{"", "gpt-next", "gpt-6.2-astra-priority", "global.openai.gpt-6.2-sol"} {
		if got := webSearchRunDescription(slug, false); got != compact {
			t.Fatalf("slug %q did not select compact instructions", slug)
		}
	}
	for _, slug := range []string{"gpt-5.6-sol", "openai/gpt-6.1-terra", "codex_alpha:gpt-6.1-sol:preview"} {
		if got := webSearchRunDescription(slug, false); got != legacy {
			t.Fatalf("slug %q did not select legacy instructions", slug)
		}
	}
}

func TestWebSearchDescriptionAddsLiteratureGuidanceOnlyToCompactLikeRust(t *testing.T) {
	legacy := webSearchRunDescription("gpt-5.6-sol", false)
	if got := webSearchRunDescription("gpt-5.6-sol", true); got != legacy {
		t.Fatal("literature guidance changed a legacy-model description")
	}
	compact := webSearchRunDescription("gpt-6.2-sol", false)
	if strings.Contains(compact, "literature_search_query also searches the full text") {
		t.Fatal("compact description included literature guidance without capability")
	}
	withLiterature := webSearchRunDescription("gpt-6.2-sol", true)
	if !strings.HasPrefix(withLiterature, compact) || !strings.Contains(withLiterature, "literature_search_query also searches the full text") {
		t.Fatalf("literature description = %q", withLiterature)
	}
}

func TestWebSearchRejectsLiteratureSearchWithoutCapabilityLikeRust(t *testing.T) {
	handler := NewWebSearchHandler(&WebSearchOptions{})
	invocation := &tool.Invocation{
		ToolName: tool.NamespacedName(WebSearchNamespace, WebSearchRunTool),
		Payload: tool.Payload{
			Kind:      tool.PayloadFunction,
			Arguments: `{"literature_search_query":[{"q":"papers"}]}`,
		},
	}
	_, err := handler.Execute(context.Background(), invocation)
	if err == nil || !strings.Contains(err.Error(), "literature_search_query is unavailable for this model") {
		t.Fatalf("error = %v", err)
	}
}

func TestWebSearchActionReportsLiteratureQueriesLikeRust(t *testing.T) {
	// Rust #57542 falls back to literature queries in the same position as image
	// queries: after search_query.
	preferred := webSearchCommandAction(&codexapi.SearchCommands{
		SearchQuery:           []codexapi.SearchQuery{{Q: "regular"}},
		LiteratureSearchQuery: []codexapi.SearchQuery{{Q: "papers"}},
	})
	if preferred["type"] != "search" || preferred["query"] != "regular" {
		t.Fatalf("search_query should win: %#v", preferred)
	}
	literature := webSearchCommandAction(&codexapi.SearchCommands{
		LiteratureSearchQuery: []codexapi.SearchQuery{{Q: "papers"}, {Q: "more papers"}},
	})
	if literature["type"] != "search" {
		t.Fatalf("action = %#v", literature)
	}
	queries, _ := literature["queries"].([]string)
	if len(queries) != 2 || queries[0] != "papers" {
		t.Fatalf("queries = %#v", literature["queries"])
	}
	single := webSearchCommandAction(&codexapi.SearchCommands{
		LiteratureSearchQuery: []codexapi.SearchQuery{{Q: "papers"}},
	})
	if single["type"] != "search" || single["query"] != "papers" {
		t.Fatalf("single literature action = %#v", single)
	}
}
