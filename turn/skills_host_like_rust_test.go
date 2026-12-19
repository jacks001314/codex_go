package turn

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"codex_go/skillprovider"
	"codex_go/tool"
)

func hostSkillToolRouterForTest(t *testing.T, entries []skillprovider.CatalogEntry, hostRead bool) *tool.Router {
	t.Helper()
	options := skillToolOptionsForTest(t)
	options.HostSkillsRead = hostRead
	options.SkillProviders = skillprovider.NewRegistry(skillprovider.Source{
		Kind: skillprovider.SourceHost,
		Provider: skillprovider.ProviderFuncs{
			ListFunc: func(context.Context, skillprovider.ListQuery) (skillprovider.Catalog, error) {
				return skillprovider.Catalog{Entries: append([]skillprovider.CatalogEntry(nil), entries...)}, nil
			},
		},
	})
	registry, err := BuildToolRegistry(options)
	if err != nil {
		t.Fatal(err)
	}
	return tool.NewRouter(registry)
}

func TestSkillsListHostRequiresHostReadsLikeRust(t *testing.T) {
	router := hostSkillToolRouterForTest(t, nil, false)
	_, err := router.Dispatch(context.Background(), &tool.Invocation{
		CallID: "call", ToolName: tool.NamespacedName("skills", "list"),
		Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"authority":{"kind":"host"}}`},
	})
	if err == nil || !strings.Contains(err.Error(), "skill authority is not available") {
		t.Fatalf("error = %#v, want unavailable host authority", err)
	}
}

func hostSkillRouterWithRead(t *testing.T, entries []skillprovider.CatalogEntry) *tool.Router {
	t.Helper()
	options := skillToolOptionsForTest(t)
	options.HostSkillsRead = true
	options.SkillProviders = skillprovider.NewRegistry(skillprovider.Source{
		Kind: skillprovider.SourceHost,
		Provider: skillprovider.ProviderFuncs{
			ListFunc: func(context.Context, skillprovider.ListQuery) (skillprovider.Catalog, error) {
				return skillprovider.Catalog{Entries: append([]skillprovider.CatalogEntry(nil), entries...)}, nil
			},
			ReadFunc: func(_ context.Context, request skillprovider.ReadRequest) (skillprovider.ReadResult, error) {
				return skillprovider.ReadResult{Resource: request.Resource, Contents: "contents"}, nil
			},
		},
	})
	registry, err := BuildToolRegistry(options)
	if err != nil {
		t.Fatal(err)
	}
	return tool.NewRouter(registry)
}

func dispatchSkillToolForTest(t *testing.T, router *tool.Router, name, arguments string) string {
	t.Helper()
	output, err := router.Dispatch(context.Background(), &tool.Invocation{
		CallID: name, ToolName: tool.NamespacedName("skills", name),
		Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: arguments},
	})
	if err != nil {
		t.Fatalf("skills.%s(%s) error = %v", name, arguments, err)
	}
	return output.Body
}

func TestSkillsListHostFiltersBeforePagingAndHandlesReadableLikeRust(t *testing.T) {
	entries := make([]skillprovider.CatalogEntry, 0, 22)
	for i := 0; i < 21; i++ {
		entries = append(entries, skillprovider.CatalogEntry{
			Name:      fmt.Sprintf("deploy:item-%02d", i),
			PackageID: fmt.Sprintf("C:/private/item-%02d/SKILL.md", i),
			Authority: skillprovider.Authority{Kind: skillprovider.SourceHost, ID: "host"},
			Enabled:   true, PromptVisible: true, PluginID: "deploy@test",
		})
	}
	entries = append(entries,
		skillprovider.CatalogEntry{Name: "other:deploy", PackageID: "C:/private/other/SKILL.md", Authority: skillprovider.Authority{Kind: skillprovider.SourceHost, ID: "host"}, Enabled: true, PromptVisible: true, PluginID: "other@test"},
	)
	router := hostSkillRouterWithRead(t, entries)
	firstBody := dispatchSkillToolForTest(t, router, "list", `{"authority":{"kind":"host"},"plugin":"deploy"}`)
	var first skillsListResponse
	if err := json.Unmarshal([]byte(firstBody), &first); err != nil {
		t.Fatal(err)
	}
	if len(first.Skills) != 20 || first.NextCursor == nil || strings.Contains(firstBody, "C:/private") {
		t.Fatalf("first page = %s", firstBody)
	}
	secondBody := dispatchSkillToolForTest(t, router, "list", fmt.Sprintf(`{"authority":{"kind":"host"},"plugin":"deploy","cursor":%q}`, *first.NextCursor))
	var second skillsListResponse
	if err := json.Unmarshal([]byte(secondBody), &second); err != nil {
		t.Fatal(err)
	}
	if len(second.Skills) != 1 || second.NextCursor != nil || second.Skills[0].Name != "deploy:item-20" || second.Skills[0].Package != "deploy:item-20" {
		t.Fatalf("second page = %s", secondBody)
	}
	readBody := dispatchSkillToolForTest(t, router, "read", fmt.Sprintf(`{"package":%q}`, second.Skills[0].Package))
	var read skillsReadResponse
	if err := json.Unmarshal([]byte(readBody), &read); err != nil {
		t.Fatal(err)
	}
	if read.Contents != "contents" || read.Resource != "SKILL.md" {
		t.Fatalf("read = %s", readBody)
	}
	stale, err := router.Dispatch(context.Background(), &tool.Invocation{
		CallID: "stale", ToolName: tool.NamespacedName("skills", "list"),
		Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: fmt.Sprintf(`{"authority":{"kind":"host"},"plugin":"other","cursor":%q}`, *first.NextCursor)},
	})
	if err == nil || !strings.Contains(err.Error(), "cursor is stale") || stale != nil {
		t.Fatalf("different plugin cursor error = %v", err)
	}
}

func TestSkillsReadHostRejectsReservedAliasesAndDuplicateNameLikeRust(t *testing.T) {
	entries := []skillprovider.CatalogEntry{
		{Name: "plan", PackageID: "C:/private/a/SKILL.md", Authority: skillprovider.Authority{Kind: skillprovider.SourceHost, ID: "host"}, Enabled: true, PromptVisible: true},
		{Name: "plan", PackageID: "C:/private/b/SKILL.md", Authority: skillprovider.Authority{Kind: skillprovider.SourceHost, ID: "host"}, Enabled: true, PromptVisible: true},
		{Name: "r0/notes", PackageID: "C:/private/notes/SKILL.md", Authority: skillprovider.Authority{Kind: skillprovider.SourceHost, ID: "host"}, Enabled: true, PromptVisible: true},
	}
	router := hostSkillRouterWithRead(t, entries)
	listedBody := dispatchSkillToolForTest(t, router, "list", `{"authority":{"kind":"host"}}`)
	var listed skillsListResponse
	if err := json.Unmarshal([]byte(listedBody), &listed); err != nil {
		t.Fatal(err)
	}
	packages := map[string]bool{}
	for _, skill := range listed.Skills {
		packages[skill.Package] = true
	}
	if len(listed.Skills) != 3 || !packages[HostSkillQualifiedReadHandle("r0/notes", "C:/private/notes/SKILL.md")] {
		t.Fatalf("listed = %s", listedBody)
	}
	_, err := router.Dispatch(context.Background(), &tool.Invocation{
		CallID: "ambiguous", ToolName: tool.NamespacedName("skills", "read"),
		Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"package":"plan"}`},
	})
	if err == nil || (!strings.Contains(err.Error(), "Ambiguous skill name") && !strings.Contains(err.Error(), "plan@")) || strings.Contains(err.Error(), "C:/private") {
		t.Fatalf("ambiguous error = %v", err)
	}
	for _, packageID := range []string{
		HostSkillQualifiedReadHandle("r0/notes", "C:/private/notes/SKILL.md"),
		HostSkillQualifiedReadHandle("plan", "C:/private/a/SKILL.md"),
		HostSkillQualifiedReadHandle("plan", "C:/private/b/SKILL.md"),
	} {
		body := dispatchSkillToolForTest(t, router, "read", fmt.Sprintf(`{"package":%q}`, packageID))
		if strings.Contains(body, "C:/private") {
			t.Fatalf("read leaked native path: %s", body)
		}
	}
}

func TestSkillsReadHostOnlyRequiresExactReadableInvocation(t *testing.T) {
	entries := []skillprovider.CatalogEntry{
		{Name: "r0/notes", PackageID: "C:/secret/SKILL.md", Authority: skillprovider.Authority{Kind: skillprovider.SourceHost, ID: "host"}, Enabled: true, PromptVisible: true},
	}
	router := hostSkillRouterWithRead(t, entries)
	body := dispatchSkillToolForTest(t, router, "list", `{"authority":{"kind":"host"},"plugin":"r0"}`)
	if strings.Contains(body, "C:/secret") {
		t.Fatalf("list = %s", body)
	}
}

func TestSkillsListHostUsesOpaqueCollisionHandlesLikeRust(t *testing.T) {
	entries := []skillprovider.CatalogEntry{
		{Name: "plan", PackageID: "C:/private/a/SKILL.md", Authority: skillprovider.Authority{Kind: skillprovider.SourceHost, ID: "host"}, Enabled: true, PromptVisible: true},
		{Name: "plan", PackageID: "C:/private/b/SKILL.md", Authority: skillprovider.Authority{Kind: skillprovider.SourceHost, ID: "host"}, Enabled: true, PromptVisible: true},
	}
	router := hostSkillToolRouterForTest(t, entries, true)
	outv, err := router.Dispatch(context.Background(), &tool.Invocation{
		CallID: "call", ToolName: tool.NamespacedName("skills", "list"),
		Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"authority":{"kind":"host"}}`},
	})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(outv)
	text := string(data)
	if strings.Contains(text, "C:/private") || !strings.Contains(text, "plan@") {
		t.Fatalf("host list leaked path or omitted collision handle: %s", text)
	}
}
