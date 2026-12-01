package chatwidget

import (
	"testing"

	pluginapi "codex_go/plugin"
)

// Mirrors Rust #64891 (chatwidget/tests/popups_and_settings.rs): the plugin
// detail popup renders each description line separately, so the author's line
// breaks survive, while blank and whitespace-only lines never inflate the
// header.
func TestPluginDetailViewPreservesDescriptionLineBreaksLikeRust(t *testing.T) {
	description := "First line.\n\n   \nSecond line with **literal Markdown**.\nThird line \u00e9\n"
	detail := pluginapi.PluginDetail{
		MarketplaceName: "local",
		Summary: pluginapi.PluginSummary{
			ID:            "docs@local",
			Name:          "docs",
			Availability:  pluginapi.PluginAvailable,
			InstallPolicy: pluginapi.InstallAllowed,
			Interface:     &pluginapi.PluginInterface{LongDescription: &description},
		},
	}

	description, ok := PluginDetailDescription(detail)
	if !ok {
		t.Fatal("PluginDetailDescription() did not report a description")
	}
	lines := pluginDetailDescriptionLines(description)
	want := []string{"First line.", "Second line with **literal Markdown**.", "Third line \u00e9"}
	if len(lines) != len(want) {
		t.Fatalf("description lines = %#v, want %#v", lines, want)
	}
	for index := range want {
		if lines[index] != want[index] {
			t.Fatalf("description line %d = %q, want %q", index, lines[index], want[index])
		}
	}

	view := NewPluginDetailView(detail)
	found := 0
	for _, header := range view.HeaderLines {
		for _, want := range want {
			if header == want {
				found++
			}
		}
	}
	if found != len(want) {
		t.Fatalf("header lines = %#v, want each description line on its own row", view.HeaderLines)
	}
}

// CRLF descriptions split into the same rows as LF ones, matching `str::lines`.
func TestPluginDetailViewSplitsCRLFDescriptionsLikeRust(t *testing.T) {
	description := "Alpha\r\nBeta\r\n\r\nGamma"
	lines := pluginDetailDescriptionLines(description)
	want := []string{"Alpha", "Beta", "Gamma"}
	if len(lines) != len(want) {
		t.Fatalf("description lines = %#v, want %#v", lines, want)
	}
	for index := range want {
		if lines[index] != want[index] {
			t.Fatalf("description line %d = %q, want %q", index, lines[index], want[index])
		}
	}
}

// Rust selects the first *present* description source and then trims it, so a
// present but blank source yields no description instead of borrowing the next
// field.
func TestPluginDetailDescriptionDoesNotFallThroughBlankSourcesLikeRust(t *testing.T) {
	blank := "   \n\t\n"
	short := "Short summary."
	detail := pluginapi.PluginDetail{
		Summary: pluginapi.PluginSummary{
			ID:   "docs@local",
			Name: "docs",
			Interface: &pluginapi.PluginInterface{
				LongDescription:  &blank,
				ShortDescription: &short,
			},
		},
	}
	if description, ok := PluginDetailDescription(detail); ok {
		t.Fatalf("PluginDetailDescription() = %q, want no description for a blank long description", description)
	}

	// The same rule applies to the detail description: a blank one hides the
	// interface text instead of falling back to it.
	empty := "  \n"
	withDetail := detail
	withDetail.Description = &empty
	if description, ok := PluginDetailDescription(withDetail); ok {
		t.Fatalf("PluginDetailDescription() = %q, want no description for a blank detail description", description)
	}

	// Without any present source the popup renders no description row either.
	if description, ok := PluginDetailDescription(pluginapi.PluginDetail{}); ok {
		t.Fatalf("PluginDetailDescription() = %q, want no description", description)
	}

	// A present short description is used when the detail and long descriptions
	// are absent.
	present := detail
	present.Summary.Interface = &pluginapi.PluginInterface{ShortDescription: &short}
	if description, ok := PluginDetailDescription(present); !ok || description != short {
		t.Fatalf("PluginDetailDescription() = %q ok=%v, want the short description", description, ok)
	}
}
