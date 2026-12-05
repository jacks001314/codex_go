package features

import "testing"

func TestCompressSkillPathsIsOptInUnderDevelopmentLikeRust(t *testing.T) {
	if !Known("compress_skill_paths") {
		t.Fatal("compress_skill_paths missing from registry")
	}
	if got := StageFor("compress_skill_paths"); got != StageUnderDevelopment {
		t.Fatalf("compress_skill_paths stage = %q", got)
	}
	if Enabled(nil, "compress_skill_paths") || !Enabled(map[string]bool{"compress_skill_paths": true}, "compress_skill_paths") {
		t.Fatal("compress_skill_paths did not preserve opt-in semantics")
	}
}
