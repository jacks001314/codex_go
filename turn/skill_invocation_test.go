package turn

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"codex_go/skillprovider"
	"codex_go/tool"
)

type recordingSkillInvocations struct {
	records []SkillInvocation
}

func (r *recordingSkillInvocations) RecordSkillInvocation(_ context.Context, invocation SkillInvocation) {
	r.records = append(r.records, invocation)
}

func skillInvocationTestProvider(entries []skillprovider.CatalogEntry, contents string) skillprovider.Provider {
	return skillprovider.ProviderFuncs{
		ListFunc: func(context.Context, skillprovider.ListQuery) (skillprovider.Catalog, error) {
			return skillprovider.Catalog{Entries: entries}, nil
		},
		ReadFunc: func(_ context.Context, request skillprovider.ReadRequest) (skillprovider.ReadResult, error) {
			return skillprovider.ReadResult{Resource: request.Resource, Contents: contents}, nil
		},
	}
}

func newSkillInvocationTestExecutor(sink SkillInvocationSink, provider skillprovider.Provider, hostRead bool) *skillsToolExecutor {
	options := DefaultToolRegistryOptions("")
	options.EnableCore = false
	options.EnableShell = false
	options.EnableApplyPatch = false
	options.EnableMCP = false
	options.EnableAgents = false
	options.EnableToolSearch = false
	options.SkillInvocationSink = sink
	options.SkillProviders = skillprovider.NewRegistry(
		skillprovider.Source{Kind: skillprovider.SourceExecutor, Provider: provider},
		skillprovider.Source{Kind: skillprovider.SourceHost, Provider: provider},
	)
	options.CloudSkillProvider = provider
	options.HostSkillsRead = hostRead
	return newSkillsToolExecutor(options, skillsToolReadName, "", &orchestratorSkillCatalogCache{}, &executorSkillCatalogCache{})
}

func TestSkillsReadReportsImplicitInvocationOnlyForFirstMainPageLikeRust(t *testing.T) {
	entries := []skillprovider.CatalogEntry{{
		Authority:      skillprovider.Authority{Kind: skillprovider.SourceExecutor, ID: "env-a"},
		PackageID:      "skill://env-a/skills/review",
		Name:           "review",
		Description:    "Review changes.",
		MainResource:   "skill://env-a/skills/review/SKILL.md",
		Enabled:        true,
		PromptVisible:  true,
		PluginID:       "docs@market",
		RemotePluginID: "plugin-docs",
	}}
	contents := "# Review\n" + strings.Repeat("x", 600*1024)
	sink := &recordingSkillInvocations{}
	executor := newSkillInvocationTestExecutor(sink, skillInvocationTestProvider(entries, contents), false)

	read := func(arguments string) *tool.Output {
		output, err := executor.Execute(context.Background(), &tool.Invocation{
			CallID:   "read",
			ToolName: tool.NamespacedName("skills", "read"),
			Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: arguments},
			StepAttribution: &tool.StepAttribution{
				Model: "gpt-5.4",
			},
		})
		if err != nil {
			t.Fatalf("skills.read %s error = %v", arguments, err)
		}
		return output
	}

	// The executor caches the raw body from page one so the valid cursor can
	// continue from it.
	first := read(`{"authority":{"kind":"executor","id":"env-a"},"package":"skill://env-a/skills/review"}`)
	var page skillsReadResponse
	if err := json.Unmarshal([]byte(first.Body), &page); err != nil {
		t.Fatalf("skills.read main body = %q: %v", first.Body, err)
	}
	if page.NextCursor == nil {
		t.Fatalf("skills.read main page = %#v, want next_cursor for the large body", page)
	}
	if len(sink.records) != 1 {
		t.Fatalf("records after first read = %#v, want exactly one implicit invocation", sink.records)
	}
	got := sink.records[0]
	if got.AuthorityKind != "executor" || got.AuthorityID != "env-a" || got.Name != "review" ||
		got.PackageID != "skill://env-a/skills/review" || got.MainResource != "skill://env-a/skills/review/SKILL.md" ||
		got.PluginID != "docs@market" || got.RemotePluginID != "plugin-docs" || got.ModelID != "gpt-5.4" ||
		got.InvokeType != "implicit" {
		t.Fatalf("implicit invocation = %#v", got)
	}

	// A cursor continuation reuses the retained snapshot and is not a new
	// invocation.
	continued := read(`{"authority":{"kind":"executor","id":"env-a"},"package":"skill://env-a/skills/review","cursor":"` + *page.NextCursor + `"}`)
	if continued == nil {
		t.Fatal("cursor continuation returned no model output")
	}
	if len(sink.records) != 1 {
		t.Fatalf("records after cursor continuation = %#v, want one", sink.records)
	}

	// Reading another file inside the skill is not a main-resource invocation.
	other := []skillprovider.CatalogEntry{{
		Authority:     skillprovider.Authority{Kind: skillprovider.SourceExecutor, ID: "env-a"},
		PackageID:     "skill://env-a/skills/review",
		Name:          "review",
		Description:   "Review changes.",
		MainResource:  "skill://env-a/skills/review/SKILL.md",
		Enabled:       true,
		PromptVisible: true,
	}}
	otherExecutor := newSkillInvocationTestExecutor(sink, skillInvocationTestProvider(other, contents), false)
	if _, err := otherExecutor.Execute(context.Background(), &tool.Invocation{
		CallID:   "read-script",
		ToolName: tool.NamespacedName("skills", "read"),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"authority":{"kind":"executor","id":"env-a"},"package":"skill://env-a/skills/review","resource":"skill://env-a/skills/review/scripts/run.sh"}`},
	}); err != nil {
		t.Fatalf("non-main skills.read error = %v", err)
	}
	if len(sink.records) != 1 {
		t.Fatalf("records after non-main read = %#v, want one", sink.records)
	}
}

func TestHostSkillsReadReportsNativePathAndScopeLikeRust(t *testing.T) {
	nativePath := `C:\skills\demo\SKILL.md`
	entries := []skillprovider.CatalogEntry{{
		Authority:     skillprovider.Authority{Kind: skillprovider.SourceHost, ID: "host"},
		PackageID:     nativePath,
		Name:          "demo",
		Description:   "Demo skill.",
		MainResource:  "SKILL.md",
		Enabled:       true,
		PromptVisible: true,
		PluginID:      "demo@local",
		HostScope:     "repo",
	}}
	sink := &recordingSkillInvocations{}
	executor := newSkillInvocationTestExecutor(sink, skillInvocationTestProvider(entries, "# Demo\n"), true)

	// Omitting resource resolves to the host main prompt (SKILL.md) and still
	// reports the invocation, matching Rust's resolve_resource.
	if _, err := executor.Execute(context.Background(), &tool.Invocation{
		CallID:   "read-host",
		ToolName: tool.NamespacedName("skills", "read"),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"authority":{"kind":"host"},"package":"demo"}`},
	}); err != nil {
		t.Fatalf("host skills.read error = %v", err)
	}
	if len(sink.records) != 1 {
		t.Fatalf("records = %#v, want one host invocation", sink.records)
	}
	got := sink.records[0]
	if got.AuthorityKind != "host" || got.Name != "demo" || got.HostNativePath != nativePath || got.HostScope != "repo" || got.PluginID != "demo@local" {
		t.Fatalf("host invocation = %#v", got)
	}
	if got.Scope() != "repo" || got.LocatorKind() != "file" {
		t.Fatalf("host scope/locator = %q/%q", got.Scope(), got.LocatorKind())
	}
}

func TestSkillsReadNilInvocationSinkStaysCompatible(t *testing.T) {
	entries := []skillprovider.CatalogEntry{{
		Authority:     skillprovider.Authority{Kind: skillprovider.SourceExecutor, ID: "env-a"},
		PackageID:     "skill://env-a/skills/review",
		Name:          "review",
		MainResource:  "skill://env-a/skills/review/SKILL.md",
		Enabled:       true,
		PromptVisible: true,
	}}
	executor := newSkillInvocationTestExecutor(nil, skillInvocationTestProvider(entries, "# Review\n"), false)
	if _, err := executor.Execute(context.Background(), &tool.Invocation{
		CallID:   "read",
		ToolName: tool.NamespacedName("skills", "read"),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"authority":{"kind":"executor","id":"env-a"},"package":"skill://env-a/skills/review"}`},
	}); err != nil {
		t.Fatalf("skills.read without a sink error = %v", err)
	}
}
