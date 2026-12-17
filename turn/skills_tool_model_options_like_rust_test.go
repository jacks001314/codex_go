package turn

// Mirrors Rust #68032: defer_skill_tools defers the native skill tools only
// when the model supports tool search or runs Code Mode, while
// short_skill_tool_descriptions selects concise descriptions independently.

import (
	"testing"

	"codex_go/model"
	"codex_go/skillprovider"
	"codex_go/tool"
)

func skillToolOptionsForTest(t *testing.T) *ToolRegistryOptions {
	t.Helper()
	provider, err := skillprovider.FrozenCloudProviderFromJSON([]byte(frozenCloudSkillsSnapshot))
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
	options.ToolMode = model.ToolModeDirect
	options.CloudSkillProvider = provider
	return options
}

func skillToolSpec(t *testing.T, options *ToolRegistryOptions, name string) tool.Spec {
	t.Helper()
	registry, err := BuildToolRegistry(options)
	if err != nil {
		t.Fatalf("BuildToolRegistry() error = %v", err)
	}
	spec, ok := registry.Spec(tool.NamespacedName("skills", name))
	if !ok {
		t.Fatalf("skills.%s was not registered", name)
	}
	return spec
}

func TestSkillToolsDeferOnlyWithToolSearchOrCodeModeLikeRust(t *testing.T) {
	deferTools := true
	cases := []struct {
		name      string
		configure func(*ToolRegistryOptions)
		discover  bool
	}{
		{name: "default direct", configure: func(*ToolRegistryOptions) {}},
		{name: "defer without search stays direct", configure: func(options *ToolRegistryOptions) { options.DeferSkillTools = &deferTools }},
		{name: "defer with tool search", configure: func(options *ToolRegistryOptions) {
			options.DeferSkillTools = &deferTools
			options.SupportsSearchTool = true
		}, discover: true},
		{name: "defer in code mode", configure: func(options *ToolRegistryOptions) {
			options.DeferSkillTools = &deferTools
			options.ToolMode = model.ToolModeCodeMode
		}, discover: true},
		{name: "defer in code mode only", configure: func(options *ToolRegistryOptions) {
			options.DeferSkillTools = &deferTools
			options.ToolMode = model.ToolModeCodeModeOnly
		}, discover: true},
		{name: "explicit false keeps direct", configure: func(options *ToolRegistryOptions) {
			disabled := false
			options.DeferSkillTools = &disabled
			options.SupportsSearchTool = true
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			options := skillToolOptionsForTest(t)
			testCase.configure(options)
			spec := skillToolSpec(t, options, "list")
			if testCase.discover {
				if spec.Exposure != tool.ExposureDiscoverable {
					t.Fatalf("exposure = %q, want %q", spec.Exposure, tool.ExposureDiscoverable)
				}
				return
			}
			if spec.Exposure == tool.ExposureDiscoverable {
				t.Fatalf("skills.list unexpectedly deferred: %+v", spec)
			}
		})
	}
}

func TestSkillToolShortDescriptionsLikeRust(t *testing.T) {
	short := true
	options := skillToolOptionsForTest(t)
	options.ShortSkillToolDescriptions = &short
	options.DiscoveryV2Skills = true

	if got := skillToolSpec(t, options, "list").Description; got != skillsListShortDescription {
		t.Fatalf("skills.list description = %q", got)
	}
	if got := skillToolSpec(t, options, "read").Description; got != skillsReadShortDiscoveryDescription {
		t.Fatalf("skills.read description = %q", got)
	}
	if got := skillToolSpec(t, options, "installations").Description; got != skillsInstallationsShortDescription {
		t.Fatalf("skills.installations description = %q", got)
	}

	legacy := skillToolOptionsForTest(t)
	legacy.ShortSkillToolDescriptions = &short
	if got := skillToolSpec(t, legacy, "read").Description; got != skillsReadShortDescription {
		t.Fatalf("legacy skills.read description = %q", got)
	}

	long := skillToolOptionsForTest(t)
	if got := skillToolSpec(t, long, "list").Description; got == skillsListShortDescription {
		t.Fatalf("default skills.list used the short description")
	}
}
