package prompt

import (
	"strings"
	"testing"
)

func TestCompressedHostSkillPathsMatchRust(t *testing.T) {
	const (
		userRoot = "/Users/test/.codex/skills"
		repoRoot = "/work/project/.agents/skills"
	)
	sk := func(root, name, folder string) InstructionsSkillMetadata {
		return InstructionsSkillMetadata{
			Name: name, Description: "Instructions", Path: root + "/" + folder + "/SKILL.md",
			Root: root, Scope: "user", LocatorKind: "file", AuthorityKind: "host",
		}
	}
	skills := []InstructionsSkillMetadata{
		sk(userRoot, "review", "review"),
		sk(repoRoot, "review", "review"),
		sk(userRoot, "drive:sheets", "sheets"),
		sk(userRoot, "docs:db:migrate", "migrate"),
		sk(userRoot, ":orphan", "orphan"),
		sk(userRoot, "check", "nested/check"),
		sk(userRoot, "docs:guide", "Guide"),
		sk(userRoot, "summary", "summarize"),
	}
	got := RenderAvailableSkillsWithOptions(skills, AvailableSkillsRenderOptions{
		Budget:             SkillMetadataBudget{Kind: SkillMetadataBudgetCharacters, Limit: 8000},
		CompressSkillPaths: true,
	})
	if got == nil || !got.CompactPaths {
		t.Fatalf("compressed catalog = %#v", got)
	}
	wantLines := []string{
		"- :orphan: Instructions (file: r0/orphan/SKILL.md)",
		"- check: Instructions (file: r0/nested/check/SKILL.md)",
		"- docs:db:migrate: Instructions (file: r0/migrate/SKILL.md)",
		"- docs:guide: Instructions (file: r0/Guide/SKILL.md)",
		"- drive:sheets [r0]: Instructions",
		"- review [r0]: Instructions",
		"- review [r1]: Instructions",
		"- summary: Instructions (file: r0/summarize/SKILL.md)",
	}
	if strings.Join(got.SkillLines, "\n") != strings.Join(wantLines, "\n") {
		t.Fatalf("SkillLines = %#v, want %#v", got.SkillLines, wantLines)
	}
	if !strings.Contains(got.Body, SkillsIntroWithCompactPaths) || strings.Contains(got.Body, SkillsIntroWithAliases) {
		t.Fatalf("compact prompt explanation mismatch:\n%s", got.Body)
	}

	plain := RenderAvailableSkillsWithOptions(skills[:1], AvailableSkillsRenderOptions{
		Budget: SkillMetadataBudget{Kind: SkillMetadataBudgetCharacters, Limit: 8000},
	})
	if plain == nil || plain.CompactPaths || !strings.Contains(plain.SkillLines[0], "(file: r0/review/SKILL.md)") {
		t.Fatalf("flag-off catalog = %#v", plain)
	}
}

func TestCompressedHostSkillPathUsesCanonicalNotPromptNameLikeRust(t *testing.T) {
	got := RenderAvailableSkillsWithOptions([]InstructionsSkillMetadata{{
		Name: "dev-0123456789abcdef0123456789abcdef:work", PromptName: "team-tools:work",
		Description: "Instructions", Path: "/skills/work/SKILL.md", Root: "/skills",
		Scope: "user", LocatorKind: "file", AuthorityKind: "host",
	}}, AvailableSkillsRenderOptions{
		Budget:             SkillMetadataBudget{Kind: SkillMetadataBudgetCharacters, Limit: 8000},
		CompressSkillPaths: true,
	})
	if got == nil || len(got.SkillLines) != 1 || got.SkillLines[0] != "- team-tools:work [r0]: Instructions" {
		t.Fatalf("catalog = %#v", got)
	}
}

func TestCompressedHostSkillPathsRequireAnAppliedAliasLikeRust(t *testing.T) {
	got := RenderAvailableSkillsWithOptions([]InstructionsSkillMetadata{
		{Name: "aliased", Description: "A", Path: "C:/roots/aliased/SKILL.md", Root: "C:/roots"},
		{Name: "unmapped", Description: "B", Path: "C:/unmapped/SKILL.md"},
	}, AvailableSkillsRenderOptions{
		Budget:             SkillMetadataBudget{Kind: SkillMetadataBudgetCharacters, Limit: 8000},
		CompressSkillPaths: true,
	})
	if got == nil {
		t.Fatal("catalog did not render")
	}
	joined := strings.Join(got.SkillLines, "\n")
	if !strings.Contains(joined, "- aliased [r0]: A") ||
		!strings.Contains(joined, "- unmapped: B (file: C:/unmapped/SKILL.md)") ||
		strings.Contains(joined, "unmapped [C:]") {
		t.Fatalf("catalog = %q", joined)
	}
}

func TestCompactDescriptionBudgetCountsSeparatorLikeRust(t *testing.T) {
	line := skillRenderLine{name: "test", canonicalName: "test", description: "éab", path: "r0", compactPath: true}
	for _, kind := range []SkillMetadataBudgetKind{SkillMetadataBudgetCharacters, SkillMetadataBudgetTokens} {
		budget := SkillMetadataBudget{Kind: kind}
		budget.Limit = budget.cost("- test [r0]: é\n")
		got, _ := renderSkillLines([]skillRenderLine{line}, budget)
		if len(got) != 1 || got[0] != "- test [r0]: é" {
			t.Fatalf("kind %v rendered %#v", kind, got)
		}
	}
}
