package appserver

import (
	"context"
	"strings"
	"testing"

	"codex_go/config"
	"codex_go/plugin"
	promptctx "codex_go/prompt"
	"codex_go/skillprovider"
	"codex_go/turn"
)

const generatedHostedSkillPrefix = "dev-0123456789abcdef0123456789abcdef"

func TestHostedPluginSkillPromptNameUsesReadableDisplayNameLikeRust(t *testing.T) {
	skills := []promptctx.InstructionsSkillMetadata{{
		Name:           generatedHostedSkillPrefix + ":work",
		AuthorityKind:  "orchestrator",
		RemotePluginID: "plugin-team",
	}}
	canonical := promptctx.RenderExtensionAvailableSkills(skills, false)
	setHostedPluginPromptSkillNames(skills, map[string]string{"plugin-team": "Team Tools"})
	if skills[0].Name != generatedHostedSkillPrefix+":work" {
		t.Fatalf("canonical name changed to %q", skills[0].Name)
	}
	if skills[0].PromptName != "team-tools:work" {
		t.Fatalf("prompt name = %q, want team-tools:work", skills[0].PromptName)
	}
	rendered := promptctx.RenderExtensionAvailableSkills(skills, false)
	if rendered == nil || !strings.Contains(rendered.Body, "- team-tools:work:") || strings.Contains(rendered.Body, generatedHostedSkillPrefix) {
		t.Fatalf("rendered catalog = %#v", rendered)
	}
	if canonical == nil || len(canonical.Entries) != 1 || len(rendered.Entries) != 1 ||
		canonical.Entries[0].ID != rendered.Entries[0].ID || canonical.Entries[0].Fingerprint == rendered.Entries[0].Fingerprint {
		t.Fatalf("catalog delta identity/fingerprint canonical=%#v readable=%#v", canonical, rendered)
	}
}

func TestHostedPluginSkillPromptNameIsWiredIntoTurnCatalogLikeRust(t *testing.T) {
	provider := skillprovider.ProviderFuncs{ListFunc: func(context.Context, skillprovider.ListQuery) (skillprovider.Catalog, error) {
		return skillprovider.Catalog{Entries: []skillprovider.CatalogEntry{{
			PackageID:     "skill://plugin-team/work",
			Authority:     skillprovider.Authority{Kind: skillprovider.SourceCloud, ID: skillprovider.FrozenCloudServerName},
			Name:          generatedHostedSkillPrefix + ":work",
			Description:   "Do the work.",
			MainResource:  "skill://plugin-team/work/SKILL.md",
			Enabled:       true,
			PromptVisible: true,
			PluginID:      "plugin-team",
		}}}, nil
	}}
	plugins := plugin.NewPluginService()
	plugins.AddPlugin(plugin.PluginDetail{Summary: plugin.PluginSummary{
		Name: "team", MarketplaceName: "hosted", DisplayName: "Team Tools", RemotePluginID: "plugin-team", HasSkills: true, Installed: true, Enabled: true,
	}})
	router := NewRuntimeRouter(RuntimeServices{
		Skills:      NewSkillsService(nil),
		CloudSkills: provider,
		Plugins:     plugins,
	})
	instructions, _, _, err := router.instructionsWithSkillsContextForTurn(
		context.Background(), "thread-hosted-name", "turn-hosted-name",
		&config.Config{Values: map[string]any{}}, &turn.TurnStartParams{CWD: t.TempDir()}, "",
	)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(instructions, "- team-tools:work:") || strings.Contains(instructions, generatedHostedSkillPrefix) {
		t.Fatalf("turn skill catalog = %q", instructions)
	}
}

func TestHostedPluginSkillPromptNameFallsBackOnMissingOrInvalidMetadataLikeRust(t *testing.T) {
	tests := []struct {
		name         string
		skill        promptctx.InstructionsSkillMetadata
		displayNames map[string]string
	}{
		{name: "missing display", skill: hostedPromptSkill("plugin-team", "work"), displayNames: nil},
		{name: "no ASCII title", skill: hostedPromptSkill("plugin-team", "work"), displayNames: map[string]string{"plugin-team": "工具"}},
		{name: "not generated", skill: promptctx.InstructionsSkillMetadata{Name: "friendly:work", AuthorityKind: "orchestrator", RemotePluginID: "plugin-team"}, displayNames: map[string]string{"plugin-team": "Team Tools"}},
		{name: "not cloud", skill: promptctx.InstructionsSkillMetadata{Name: generatedHostedSkillPrefix + ":work", AuthorityKind: "executor", RemotePluginID: "plugin-team"}, displayNames: map[string]string{"plugin-team": "Team Tools"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			skills := []promptctx.InstructionsSkillMetadata{test.skill}
			setHostedPluginPromptSkillNames(skills, test.displayNames)
			if skills[0].PromptName != "" {
				t.Fatalf("prompt name = %q, want canonical fallback", skills[0].PromptName)
			}
		})
	}
}

func TestHostedPluginSkillPromptNameRejectsCatalogAndCandidateCollisionsLikeRust(t *testing.T) {
	t.Run("canonical name", func(t *testing.T) {
		skills := []promptctx.InstructionsSkillMetadata{
			hostedPromptSkill("plugin-team", "work"),
			{Name: "team-tools:work", AuthorityKind: "executor"},
		}
		setHostedPluginPromptSkillNames(skills, map[string]string{"plugin-team": "Team Tools"})
		if skills[0].PromptName != "" {
			t.Fatalf("colliding prompt name = %q", skills[0].PromptName)
		}
	})
	t.Run("listed shortened name", func(t *testing.T) {
		prefix := strings.Repeat("a", 123)
		candidate := prefix + ":work"
		skills := []promptctx.InstructionsSkillMetadata{
			hostedPromptSkill("plugin-team", "work"),
			{Name: candidate + "-suffix", AuthorityKind: "executor"},
		}
		setHostedPluginPromptSkillNames(skills, map[string]string{"plugin-team": prefix})
		if skills[0].PromptName != "" {
			t.Fatalf("listed-name collision prompt = %q", skills[0].PromptName)
		}
	})
	t.Run("two hosted plugins", func(t *testing.T) {
		skills := []promptctx.InstructionsSkillMetadata{
			hostedPromptSkill("plugin-one", "work"),
			hostedPromptSkill("plugin-two", "work"),
		}
		setHostedPluginPromptSkillNames(skills, map[string]string{"plugin-one": "Team Tools", "plugin-two": "Team Tools"})
		if skills[0].PromptName != "" || skills[1].PromptName != "" {
			t.Fatalf("duplicate candidates = %#v", skills)
		}
	})
}

func hostedPromptSkill(pluginID string, name string) promptctx.InstructionsSkillMetadata {
	return promptctx.InstructionsSkillMetadata{
		Name:           generatedHostedSkillPrefix + ":" + name,
		AuthorityKind:  "orchestrator",
		RemotePluginID: pluginID,
		Path:           "skill://" + pluginID + "/" + name,
		LocatorKind:    "orchestrator package",
	}
}
