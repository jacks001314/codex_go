package turn

import (
	"strings"
	"testing"

	"codex_go/tool"
)

// Mirrors Rust #70006 `guidance_only_changes_the_deferred_description`: the
// prompt guidance flags only change the deferred ImageGen description, across
// both GIF and environment-aware schemas.
func TestImageGenerationPromptGuidanceLikeRust(t *testing.T) {
	for _, gif := range []bool{false, true} {
		for _, environments := range []bool{false, true} {
			spec := func(deferred bool, guidance ImageGenerationPromptGuidance) tool.Spec {
				return NewImageGenerationHandler(&ImageGenerationOptions{
					GIFEnabled:            gif,
					PerEnvironmentContext: environments,
					DeferExposure:         deferred,
					PromptGuidance:        guidance,
				}).Spec()
			}
			direct := spec(false, PromptGuidanceControl)
			if got := spec(true, PromptGuidanceControl); got.Description != direct.Description {
				t.Fatalf("gif=%v env=%v: deferred control changed the description:\n%s", gif, environments, got.Description)
			}
			gifSuffix := ""
			if gif {
				gifSuffix = "\n" + imageGenerationGIFDescription
			}
			for _, variant := range []struct {
				guidance ImageGenerationPromptGuidance
				text     string
			}{
				{PromptGuidanceContextual, contextualPromptGuidance},
				{PromptGuidanceMinimalRewrite, minimalRewritePromptGuidance},
			} {
				if got := spec(false, variant.guidance); got.Description != direct.Description {
					t.Fatalf("gif=%v env=%v: direct %v changed the description", gif, environments, variant.guidance)
				}
				deferred := spec(true, variant.guidance)
				line := "- " + variant.text + "\n\n" + realWorldDetailsGuidance + "\n"
				if !strings.Contains(deferred.Description, line) {
					t.Fatalf("gif=%v env=%v: deferred description missing the guidance line:\n%s", gif, environments, deferred.Description)
				}
				want := imageGenerationDescription + line + gifSuffix
				if deferred.Description != want {
					t.Fatalf("gif=%v env=%v: deferred description mismatch:\n--- got ---\n%s\n--- want ---\n%s", gif, environments, deferred.Description, want)
				}
				if deferred.Exposure != tool.ExposureDiscoverable {
					t.Fatalf("deferred exposure = %q", deferred.Exposure)
				}
			}
		}
	}

	// The Rust `From<&Config> for ImageGenerationSettings` truth table.
	for _, tc := range []struct {
		guidance bool
		minimal  bool
		want     ImageGenerationPromptGuidance
	}{
		{false, false, PromptGuidanceControl},
		{false, true, PromptGuidanceControl},
		{true, false, PromptGuidanceContextual},
		{true, true, PromptGuidanceMinimalRewrite},
	} {
		enabled := map[string]bool{
			"image_generation_prompt_guidance": tc.guidance,
			"image_generation_minimal_rewrite": tc.minimal,
		}
		if got := ImageGenerationPromptGuidanceForFeatures(enabled); got != tc.want {
			t.Fatalf("guidance=%v minimal=%v -> %v, want %v", tc.guidance, tc.minimal, got, tc.want)
		}
	}
}
