package turn

// Mirrors Rust #68274: an enabled but unlisted skill is readable by its exact
// name, while the prompt, skills.list, and skills.installations keep hiding it
// and a visible match wins when names collide.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"codex_go/skillprovider"
	"codex_go/tool"
)

const unlistedSkillsSnapshot = `{"skills":[` +
	`{"package":"skill://t/a/ghost","name":"ghost","description":"Visible ghost.",` +
	`"alias_root":"skill://t","main_resource":"skill://t/a/ghost/SKILL.md",` +
	`"resources":{"skill://t/a/ghost/SKILL.md":"visible ghost"}},` +
	`{"package":"skill://t/b/ghost","name":"ghost","description":"Hidden ghost.",` +
	`"alias_root":"skill://t","prompt_visible":false,` +
	`"main_resource":"skill://t/b/ghost/SKILL.md",` +
	`"resources":{"skill://t/b/ghost/SKILL.md":"hidden ghost"}},` +
	`{"package":"skill://t/c/long","name":"LONG_HIDDEN_NAME","description":"Long hidden skill.",` +
	`"alias_root":"skill://t","prompt_visible":false,` +
	`"main_resource":"skill://t/c/long/SKILL.md",` +
	`"resources":{"skill://t/c/long/SKILL.md":"long hidden"}},` +
	`{"package":"skill://t/d/secret","name":"secret","description":"Hidden secret.",` +
	`"alias_root":"skill://t","prompt_visible":false,` +
	`"main_resource":"skill://t/d/secret/SKILL.md",` +
	`"resources":{"skill://t/d/secret/SKILL.md":"secret contents"}}]}`

// unlistedLongHiddenName is long enough that skills.list would truncate it.
const unlistedLongHiddenName = "ghost-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"

func unlistedSkillsRouter(t *testing.T) *tool.Router {
	t.Helper()
	provider, err := skillprovider.FrozenCloudProviderFromJSON([]byte(strings.Replace(unlistedSkillsSnapshot, "LONG_HIDDEN_NAME", unlistedLongHiddenName, 1)))
	if err != nil {
		t.Fatalf("FrozenCloudProviderFromJSON() error = %v", err)
	}
	options := DefaultToolRegistryOptions(t.TempDir())
	options.EnableCore = false
	options.EnableShell = false
	options.EnableApplyPatch = false
	options.EnableMCP = false
	options.EnableAgents = false
	options.EnableToolSearch = false
	options.DiscoveryV2Skills = true
	options.CloudSkillProvider = provider
	registry, err := BuildToolRegistry(options)
	if err != nil {
		t.Fatalf("BuildToolRegistry() error = %v", err)
	}
	return tool.NewRouter(registry)
}

func dispatchSkillsTool(t *testing.T, router *tool.Router, name string, arguments string) string {
	t.Helper()
	output, err := router.Dispatch(context.Background(), &tool.Invocation{
		CallID:   name,
		ToolName: tool.NamespacedName("skills", name),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: arguments},
	})
	if err != nil {
		t.Fatalf("skills.%s(%s) error = %v", name, arguments, err)
	}
	return output.Body
}

func TestUnlistedSkillsAreReadableByExactNameLikeRust(t *testing.T) {
	router := unlistedSkillsRouter(t)

	listedBody := dispatchSkillsTool(t, router, "list", `{"authority":{"kind":"orchestrator"}}`)
	var listed skillsListResponse
	if err := json.Unmarshal([]byte(listedBody), &listed); err != nil {
		t.Fatalf("skills.list body = %q: %v", listedBody, err)
	}
	if len(listed.Skills) != 1 || listed.Skills[0].Package != "skill://t/a/ghost" {
		t.Fatalf("skills.list = %#v, want only the visible ghost", listed.Skills)
	}

	readBody := dispatchSkillsTool(t, router, "read", `{"package":"secret"}`)
	var read skillsReadResponse
	if err := json.Unmarshal([]byte(readBody), &read); err != nil {
		t.Fatalf("skills.read body = %q: %v", readBody, err)
	}
	if read.Contents != "secret contents" || read.Resource != "skill://t/d/secret/SKILL.md" {
		t.Fatalf("unlisted read = %#v", read)
	}

	collisionBody := dispatchSkillsTool(t, router, "read", `{"package":"ghost"}`)
	if err := json.Unmarshal([]byte(collisionBody), &read); err != nil {
		t.Fatalf("skills.read body = %q: %v", collisionBody, err)
	}
	if read.Contents != "visible ghost" {
		t.Fatalf("colliding name resolved to %q, want the visible skill", read.Contents)
	}

	truncated := truncateUTF8Bytes(unlistedLongHiddenName, maxOrchestratorQualifiedNameChars)
	if truncated == unlistedLongHiddenName {
		t.Fatal("the long hidden name must be truncated by skills.list")
	}
	_, truncatedErr := router.Dispatch(context.Background(), &tool.Invocation{
		CallID:   "read-truncated",
		ToolName: tool.NamespacedName("skills", "read"),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"package":"` + truncated + `"}`},
	})
	if truncatedErr == nil || !strings.Contains(truncatedErr.Error(), "not available") {
		t.Fatalf("truncated hidden name read error = %v, want unavailability", truncatedErr)
	}
	exactBody := dispatchSkillsTool(t, router, "read", `{"package":"`+unlistedLongHiddenName+`"}`)
	if !strings.Contains(exactBody, "long hidden") {
		t.Fatalf("exact hidden name read = %q", exactBody)
	}

	installationsBody := dispatchSkillsTool(t, router, "installations", `{"package":"secret"}`)
	var installations skillsInstallationsResponse
	if err := json.Unmarshal([]byte(installationsBody), &installations); err != nil {
		t.Fatalf("skills.installations body = %q: %v", installationsBody, err)
	}
	if len(installations.Installations) != 0 {
		t.Fatalf("skills.installations = %#v, want no unlisted match", installations.Installations)
	}
}

func TestUnlistedExecutorSkillIsReadableByExactNameLikeRust(t *testing.T) {
	provider := skillprovider.ProviderFuncs{
		ListFunc: func(context.Context, skillprovider.ListQuery) (skillprovider.Catalog, error) {
			return skillprovider.Catalog{Entries: []skillprovider.CatalogEntry{
				{
					PackageID: "skill://env-1/skills/visible",
					Authority: skillprovider.Authority{Kind: skillprovider.SourceExecutor, ID: "env-1"},
					Name:      "visible", MainResource: "skill://env-1/skills/visible/SKILL.md",
					Enabled: true, PromptVisible: true,
				},
				{
					PackageID: "skill://env-1/skills/hidden",
					Authority: skillprovider.Authority{Kind: skillprovider.SourceExecutor, ID: "env-1"},
					Name:      "hidden", MainResource: "skill://env-1/skills/hidden/SKILL.md",
					Enabled: true, PromptVisible: false,
				},
			}}, nil
		},
		ReadFunc: func(_ context.Context, request skillprovider.ReadRequest) (skillprovider.ReadResult, error) {
			return skillprovider.ReadResult{Resource: request.Resource, Contents: "executor " + request.PackageID}, nil
		},
	}
	options := DefaultToolRegistryOptions(t.TempDir())
	options.EnableCore = false
	options.EnableShell = false
	options.EnableApplyPatch = false
	options.EnableMCP = false
	options.EnableAgents = false
	options.EnableToolSearch = false
	options.SkillProviders = skillprovider.NewRegistry(skillprovider.Source{
		Kind: skillprovider.SourceExecutor, Label: "executor", Provider: provider,
	})
	registry, err := BuildToolRegistry(options)
	if err != nil {
		t.Fatalf("BuildToolRegistry() error = %v", err)
	}
	router := tool.NewRouter(registry)

	body := dispatchSkillsTool(t, router, "read", `{"authority":{"kind":"executor","id":"env-1"},"package":"hidden"}`)
	var read skillsReadResponse
	if err := json.Unmarshal([]byte(body), &read); err != nil {
		t.Fatalf("skills.read body = %q: %v", body, err)
	}
	if read.Contents != "executor skill://env-1/skills/hidden" {
		t.Fatalf("hidden executor read = %#v", read)
	}

	listedBody := dispatchSkillsTool(t, router, "list", `{"authority":{"kind":"executor"}}`)
	var listed skillsListResponse
	if err := json.Unmarshal([]byte(listedBody), &listed); err != nil {
		t.Fatalf("skills.list body = %q: %v", listedBody, err)
	}
	if len(listed.Skills) != 1 || listed.Skills[0].Package != "skill://env-1/skills/visible" {
		t.Fatalf("skills.list = %#v, want only the visible entry", listed.Skills)
	}
}
