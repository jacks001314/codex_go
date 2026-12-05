package appserver

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/config"
	promptctx "codex_go/prompt"
	"codex_go/turn"
)

func renderCompactDeltaCatalog(t *testing.T, scope string, skills ...promptctx.InstructionsSkillMetadata) *promptctx.AvailableSkills {
	t.Helper()
	rendered := promptctx.RenderAvailableSkillsWithOptions(skills, promptctx.AvailableSkillsRenderOptions{
		Budget:     promptctx.SkillMetadataBudget{Kind: promptctx.SkillMetadataBudgetCharacters, Limit: 8000},
		AliasScope: scope, OmitDescriptions: true, CompressSkillPaths: true,
	})
	if rendered == nil {
		t.Fatal("expected rendered catalog")
	}
	return rendered
}

func TestFirstCompactPathUpdateExplainsShorthandOnceLikeRust(t *testing.T) {
	legacy := deltaSkill("legacy", "Instructions", "/work/project/.agents/skills/other/SKILL.md", "/work/project/.agents/skills")
	notes := deltaSkill("notes", "Instructions", "/work/project/.agents/skills/notes/SKILL.md", "/work/project/.agents/skills")
	docs := deltaSkill("docs", "Instructions", "/work/project/.agents/skills/docs/SKILL.md", "/work/project/.agents/skills")
	initial := buildInitialSkillCatalogDelta("Host", renderCompactDeltaCatalog(t, "compact-delta", legacy), false)
	if initial.Snapshot.CompactPathsExplained || strings.Contains(initial.Body, skillCatalogCompactPaths) {
		t.Fatalf("legacy initial listing explained compact paths:\n%s", initial.Body)
	}

	second := renderCompactDeltaCatalog(t, "compact-delta", legacy, notes)
	want := "\n## Host skills update\n" + skillCatalogCompactPaths + "\n" + skillCatalogSkillsHeading + "- notes [r0]\n"
	remaining := promptctx.SkillMetadataCost(charBudget(0), want)
	update := buildSkillCatalogUpdate("Host", second, false, initial.Snapshot, &remaining, charBudget(8000))
	if update.Body != want || remaining != 0 {
		t.Fatalf("update = %q, remaining = %d, want %q and 0", update.Body, remaining, want)
	}
	if !update.Snapshot.CompactPathsExplained {
		t.Fatal("accepted compact row did not persist explanation state")
	}

	third := renderCompactDeltaCatalog(t, "compact-delta", legacy, notes, docs)
	remaining = 8000
	next := buildSkillCatalogUpdate("Host", third, false, update.Snapshot, &remaining, charBudget(8000))
	if strings.Contains(next.Body, skillCatalogCompactPaths) || !strings.Contains(next.Body, "- docs [r0]") {
		t.Fatalf("next update repeated or lost compact state:\n%s", next.Body)
	}
}

func TestRejectedCompactPathUpdateDoesNotMarkExplanationSentLikeRust(t *testing.T) {
	legacy := deltaSkill("legacy", "Instructions", "/skills/other/SKILL.md", "/skills")
	notes := deltaSkill("notes", "Instructions", "/skills/notes/SKILL.md", "/skills")
	initial := buildInitialSkillCatalogDelta("Host", renderCompactDeltaCatalog(t, "compact-retry", legacy), false)
	remaining := 1
	update := buildSkillCatalogUpdate("Host", renderCompactDeltaCatalog(t, "compact-retry", legacy, notes), false, initial.Snapshot, &remaining, charBudget(8000))
	if update.Body != "" || update.Snapshot.CompactPathsExplained {
		t.Fatalf("rejected update = %#v", update)
	}
}

func TestCompressSkillPathsFeatureWiresHostCatalogsLikeRust(t *testing.T) {
	codexHome := t.TempDir()
	skillsRoot := filepath.Join(codexHome, "skills")
	writeHostSkillFixtureForTest(t, skillsRoot, "notes")
	cfg := &config.Config{Values: map[string]any{"features": map[string]any{
		"compress_skill_paths": true, "omit_skill_descriptions": false,
	}}}
	standalone, err := BuildHostSkillsPromptContext(&HostSkillsPromptOptions{
		CodexHome: codexHome, CWD: t.TempDir(), Config: cfg, ContextWindow: 100_000,
	})
	if err != nil {
		t.Fatalf("BuildHostSkillsPromptContext() error = %v", err)
	}
	if !strings.Contains(standalone.Instructions, "- notes [r") ||
		!strings.Contains(standalone.Instructions, "]: Host skill fixture") ||
		!strings.Contains(standalone.Instructions, promptctx.SkillsIntroWithCompactPaths) {
		t.Fatalf("standalone compact catalog mismatch:\n%s", standalone.Instructions)
	}

	router := NewRuntimeRouter(RuntimeServices{Skills: NewSkillsService([]string{skillsRoot})})
	instructions, _, _, err := router.instructionsWithSkillsContextForTurn(
		context.Background(), "thread-compress-skills", "turn-compress-skills", cfg,
		&turn.TurnStartParams{CWD: t.TempDir()}, "base instructions",
	)
	if err != nil {
		t.Fatalf("turn instructions error = %v", err)
	}
	if !strings.Contains(instructions, "- notes [r") ||
		!strings.Contains(instructions, "]: Host skill fixture") ||
		!strings.Contains(instructions, promptctx.SkillsIntroWithCompactPaths) {
		t.Fatalf("turn compact catalog mismatch:\n%s", instructions)
	}
}
