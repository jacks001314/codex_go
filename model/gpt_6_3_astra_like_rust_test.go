package model

import "testing"

// mcpAstraSlugsInBedrockCatalogs lists every spelling of GPT-6.3 Astra Rust
// keeps in its audio-stripping match (#67276).
var gpt63AstraBedrockSlugs = []string{
	"gpt-6.3-astra",
	AmazonBedrockGPT63AstraModelID,
	bedrockRuntimeGlobalSlugPrefix + AmazonBedrockGPT63AstraModelID,
	bedrockRuntimeUSSlugPrefix + AmazonBedrockGPT63AstraModelID,
}

// TestBundledGPT63AstraAdvertisesAudioAndPersistentLikeRust pins the bundled
// catalog side of Rust #67276: GPT-6.3 Astra is the only entry that advertises
// audio input and the Persistent reasoning effort, and the provider catalogs
// are responsible for narrowing both.
func TestBundledGPT63AstraAdvertisesAudioAndPersistentLikeRust(t *testing.T) {
	bundled := BundledModelsResponse()
	for _, model := range bundled.Models {
		hasAudio := false
		for _, modality := range model.InputModalities {
			if modality == "audio" {
				hasAudio = true
			}
		}
		hasPersistent := false
		for _, level := range model.SupportedReasoningLevels {
			if level == persistentReasoningEffort {
				hasPersistent = true
			}
		}
		want := model.Slug == "gpt-6.3-astra"
		if hasAudio != want || hasPersistent != want {
			t.Fatalf("%s audio = %v persistent = %v, want both %v", model.Slug, hasAudio, hasPersistent, want)
		}
	}
}

// TestBedrockGPT63AstraDropsAudioAndPersistentLikeRust pins the Bedrock side of
// Rust #67276: neither Bedrock endpoint supports audio input or the `disabled`
// effort Persistent needs, so every GPT-6.3 Astra spelling loses both.
func TestBedrockGPT63AstraDropsAudioAndPersistentLikeRust(t *testing.T) {
	catalogs := map[string][]ModelInfo{
		"mantle":  AmazonBedrockModelCatalog().Models,
		"runtime": AmazonBedrockRuntimeModelCatalog().Models,
	}
	for name, models := range catalogs {
		for _, model := range models {
			isAstra := false
			for _, slug := range gpt63AstraBedrockSlugs {
				if model.Slug == slug {
					isAstra = true
				}
			}
			for _, level := range model.SupportedReasoningLevels {
				if level == persistentReasoningEffort {
					t.Fatalf("%s: %s kept the persistent reasoning level", name, model.Slug)
				}
			}
			if !isAstra {
				continue
			}
			for _, modality := range model.InputModalities {
				if modality == "audio" {
					t.Fatalf("%s: %s kept audio input, want text and image only", name, model.Slug)
				}
			}
			if len(model.InputModalities) != 2 || model.InputModalities[0] != "text" || model.InputModalities[1] != "image" {
				t.Fatalf("%s: %s input modalities = %#v, want text and image", name, model.Slug, model.InputModalities)
			}
		}
	}
}

// TestNormalizeBedrockCatalogClearsPersistentDefaultLikeRust pins the second
// half of Rust's `remove_persistent_effort`: a catalog that defaults to
// Persistent must lose that default along with the level itself.
func TestNormalizeBedrockCatalogClearsPersistentDefaultLikeRust(t *testing.T) {
	catalog := normalizeBedrockCatalog(ModelsResponse{Models: []ModelInfo{{
		Slug:                     AmazonBedrockGPT63AstraModelID,
		DefaultReasoningLevel:    persistentReasoningEffort,
		SupportedReasoningLevels: []string{"low", persistentReasoningEffort},
		InputModalities:          []string{"text", "image", "audio"},
	}}})
	model := catalog.Models[0]
	if model.DefaultReasoningLevel != "" {
		t.Fatalf("default reasoning level = %q, want cleared", model.DefaultReasoningLevel)
	}
	if len(model.SupportedReasoningLevels) != 1 || model.SupportedReasoningLevels[0] != "low" {
		t.Fatalf("supported reasoning levels = %#v, want only low", model.SupportedReasoningLevels)
	}
	if len(model.InputModalities) != 2 {
		t.Fatalf("input modalities = %#v, want audio dropped", model.InputModalities)
	}
}
