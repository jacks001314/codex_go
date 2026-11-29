package tea

import (
	"strings"
	"testing"

	codextui "codex_go/tui"
	"codex_go/utils"
)

func TestSlashPopupWrapsDescriptionColumnAtNarrowWidthLikeRust(t *testing.T) {
	m := NewModel(codextui.NewState(nil), Options{Width: 80, Height: 24})
	typeText(t, m, "/")

	rendered := utils.StripANSI(m.renderSlashPopup())
	assertWrappedDescriptionColumn(t, rendered, "/ide", "include current selection, open files, and other context from your IDE")
	if strings.Contains(rendered, "other cont…") {
		t.Fatalf("narrow slash popup truncated /ide instead of wrapping it:\n%s", rendered)
	}
	if got, want := m.slashPopupRows(), len(strings.Split(rendered, "\n")); got != want {
		t.Fatalf("slashPopupRows() = %d, want rendered height %d:\n%s", got, want, rendered)
	}
}

func TestSlashPopupClipsToPaintAreaFromSelectedTopAtTinyHeightLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.Model = "gpt-5.6-sol"
	state.ModelDisplayName = "GPT-5.6-Sol"
	state.ReasoningEffort = "medium"
	state.CWD = `D:\qax\reagent\dev\codex_go\.tmp-tui-align\runs\gpt56sol-alt-ui-48x16\slash-menu\go\workspace`
	m := NewModel(state, Options{Width: 48, Height: 16})
	m.ownedScreen = true
	typeText(t, m, "/")

	rendered := utils.StripANSI(m.renderSlashPopup())
	lines := strings.Split(rendered, "\n")
	if got, want := len(lines), m.slashPopupVisualRowBudget(); got != want {
		t.Fatalf("tiny slash popup rows = %d, want paint budget %d:\n%s", got, want, rendered)
	}
	if !strings.HasPrefix(strings.TrimSpace(lines[0]), "› /model") {
		t.Fatalf("tiny slash popup lost selected first row instead of clipping its tail:\n%s", rendered)
	}
	if !strings.Contains(rendered, "/ide") {
		t.Fatalf("tiny slash popup clipped before Rust's fourth visible item:\n%s", rendered)
	}
	if strings.Contains(rendered, "/vim") || strings.Contains(rendered, "/setup-default-sandbox") {
		t.Fatalf("tiny slash popup painted beyond its visual area:\n%s", rendered)
	}
	if got := m.slashPopupRows(); got != len(lines) {
		t.Fatalf("slashPopupRows() = %d, want clipped render height %d", got, len(lines))
	}
	if got := m.statusLineRowBudget(); got != 3 {
		t.Fatalf("tiny owned popup status budget = %d, want Rust cap 3", got)
	}
	if got := len(lines); got != 10 {
		t.Fatalf("tiny owned popup visual rows = %d, want Rust paint height 10", got)
	}
}

func TestModelPickerWrapsDescriptionColumnAtNarrowWidthLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.Model = "gpt-5.6-sol"
	m := NewModel(state, Options{
		Width:  80,
		Height: 24,
		ModelPickerOptions: []codextui.ModelPickerOption{
			{ID: "gpt-6.2-sol", Label: "GPT-6.2-Sol", Description: "Fast, go-to model for coding and everyday work."},
			{ID: "gpt-6.2-astra", Label: "GPT-6.2-Astra", Description: "Our most capable model for complex coding and professional work."},
			{ID: "gpt-6.1-terra", Label: "GPT-6.1 Terra", Description: "Efficient model that excels at visual understanding and computer use."},
			{ID: "gpt-5.6-sol", Label: "GPT-5.6-Sol", Description: "Legacy model for coding and everyday work."},
		},
	})
	m.openModelPicker()

	rendered := utils.StripANSI(m.renderModal())
	if !strings.Contains(rendered, "  Select Model and Effort\n\n\n  1. GPT-6.2-Sol") {
		t.Fatalf("model picker did not preserve the header gap and blank upper indicator:\n%s", rendered)
	}
	assertWrappedDescriptionColumn(t, rendered, "GPT-6.2-Astra", "Our most capable model for complex coding and professional work.")
	assertWrappedDescriptionColumn(t, rendered, "GPT-6.1 Terra", "Efficient model that excels at visual understanding and computer use.")
}

func TestModelPickerFitsWrappedRowsAtShortNarrowTerminalLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.Model = "gpt-5.6-sol"
	options := []codextui.ModelPickerOption{
		{ID: "gpt-6.2-sol", Label: "GPT-6.2-Sol", Description: "Fast, go-to model for coding and everyday work."},
		{ID: "gpt-6.2-astra", Label: "GPT-6.2-Astra", Description: "Our most capable model for complex coding and professional work."},
		{ID: "gpt-6.1-terra", Label: "GPT-6.1 Terra", Description: "Efficient model that excels at visual understanding and computer use."},
		{ID: "gpt-6.1-sol", Label: "GPT-6.1-Sol", Description: "Previous generation model for coding and everyday work."},
		{ID: "gpt-6-astra", Label: "GPT-6-Astra", Description: "Previous generation model for complex coding and professional work."},
		{ID: "gpt-6-sol", Label: "GPT-6-Sol", Description: "Legacy model for coding and everyday work."},
		{ID: "gpt-6-luna", Label: "GPT-6-Luna", Description: "Fast and affordable model for easier tasks."},
		{ID: "gpt-5.6-sol", Label: "GPT-5.6-Sol", Description: "Legacy model for coding and everyday work."},
		{ID: "gpt-5.6-terra", Label: "GPT-5.6-Terra", Description: "Legacy balanced model for agentic coding."},
	}
	m := NewModel(state, Options{Width: 60, Height: 20, ModelPickerOptions: options})
	m.ownedScreen = false
	m.openModelPicker()

	rendered := utils.StripANSI(m.renderModal())
	lines := strings.Split(rendered, "\n")
	if len(lines) > 20 {
		t.Fatalf("short narrow model picker rendered %d rows, want at most 20:\n%s", len(lines), rendered)
	}
	for _, want := range []string{"Select Model and Effort", "↑", "4. GPT-6.1-Sol", "GPT-5.6-Sol (current)", "9. GPT-5.6-Terra", "esc back"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("short narrow model picker missing %q:\n%s", want, rendered)
		}
	}
	if m.modal.optionVisibleRows >= modalMaxOptionRows {
		t.Fatalf("short narrow picker kept %d items despite wrapped visual overflow:\n%s", m.modal.optionVisibleRows, rendered)
	}
}

func TestModelPickerUsesOwnedViewportAtShortNarrowTerminalLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.Model = "gpt-5.6-sol"
	options := []codextui.ModelPickerOption{
		{ID: "gpt-6.2-sol", Label: "GPT-6.2-Sol", Description: "Fast, go-to model for coding and everyday work."},
		{ID: "gpt-6.2-astra", Label: "GPT-6.2-Astra", Description: "Our most capable model for complex coding and professional work."},
		{ID: "gpt-6.1-terra", Label: "GPT-6.1 Terra", Description: "Efficient model that excels at visual understanding and computer use."},
		{ID: "gpt-6.1-sol", Label: "GPT-6.1-Sol", Description: "Previous generation model for coding and everyday work."},
		{ID: "gpt-6-astra", Label: "GPT-6-Astra", Description: "Previous generation model for complex coding and professional work."},
		{ID: "gpt-6-sol", Label: "GPT-6-Sol", Description: "Legacy model for coding and everyday work."},
		{ID: "gpt-6-luna", Label: "GPT-6-Luna", Description: "Fast and affordable model for easier tasks."},
		{ID: "gpt-5.6-sol", Label: "GPT-5.6-Sol", Description: "Legacy model for coding and everyday work."},
		{ID: "gpt-5.6-terra", Label: "GPT-5.6-Terra", Description: "Legacy balanced model for agentic coding."},
	}
	m := NewModel(state, Options{Width: 60, Height: 20, ModelPickerOptions: options})
	m.ownedScreen = true
	m.openModelPicker()

	rendered := utils.StripANSI(m.renderModal())
	if strings.HasPrefix(rendered, "\n") {
		t.Fatalf("owned picker duplicated the shared top inset:\n%s", rendered)
	}
	for _, want := range []string{"3. GPT-6.1 Terra", "GPT-5.6-Sol (current)"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("owned short narrow picker missing %q:\n%s", want, rendered)
		}
	}
	for _, notWant := range []string{"2. GPT-6.2-Astra", "9. GPT-5.6-Terra"} {
		if strings.Contains(rendered, notWant) {
			t.Fatalf("owned short narrow picker unexpectedly contains %q:\n%s", notWant, rendered)
		}
	}
}

func TestModelPickerHidesDescriptionsAtVeryNarrowWidthLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.Model = "gpt-5.6-sol"
	options := []codextui.ModelPickerOption{
		{ID: "gpt-6.2-sol", Label: "GPT-6.2-Sol", Description: "Fast model."},
		{ID: "gpt-6.2-astra", Label: "GPT-6.2-Astra", Description: "Most capable model."},
		{ID: "gpt-6.1-terra", Label: "GPT-6.1 Terra", Description: "Visual model."},
		{ID: "gpt-6.1-sol", Label: "GPT-6.1-Sol", Description: "Previous model."},
		{ID: "gpt-6-astra", Label: "GPT-6-Astra", Description: "Previous capable model."},
		{ID: "gpt-6-sol", Label: "GPT-6-Sol", Description: "Legacy model."},
		{ID: "gpt-6-luna", Label: "GPT-6-Luna", Description: "Affordable model."},
		{ID: "gpt-5.6-sol", Label: "GPT-5.6-Sol", Description: "Current legacy model."},
		{ID: "gpt-5.6-terra", Label: "GPT-5.6-Terra", Description: "Balanced model."},
	}
	m := NewModel(state, Options{Width: 48, Height: 16, ModelPickerOptions: options})
	m.openModelPicker()

	rendered := utils.StripANSI(m.renderModal())
	for _, description := range []string{"Fast model.", "Most capable model.", "Current legacy model."} {
		if strings.Contains(rendered, description) {
			t.Fatalf("very narrow picker kept description %q:\n%s", description, rendered)
		}
	}
	for _, want := range []string{"1. GPT-6.2-Sol", "7. GPT-6-Luna", "8. GPT-5.6-Sol (current)", "↓", "esc back"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("very narrow picker missing %q:\n%s", want, rendered)
		}
	}
}

func assertWrappedDescriptionColumn(t *testing.T, rendered string, label string, description string) {
	t.Helper()
	lines := strings.Split(rendered, "\n")
	for index, line := range lines {
		labelAt := strings.Index(line, label)
		if labelAt < 0 {
			continue
		}
		firstWord := strings.Fields(description)[0]
		descriptionAt := strings.Index(line, firstWord)
		if descriptionAt < 0 || index+1 >= len(lines) {
			t.Fatalf("row %q did not start description %q:\n%s", label, description, rendered)
		}
		parts := []string{strings.TrimSpace(line[descriptionAt:])}
		for next := index + 1; next < len(lines); next++ {
			continuation := lines[next]
			if strings.TrimSpace(continuation) == "" || len(continuation) <= descriptionAt || strings.TrimSpace(continuation[:descriptionAt]) != "" {
				break
			}
			parts = append(parts, strings.TrimSpace(continuation[descriptionAt:]))
		}
		if got := strings.Join(parts, " "); got != description {
			t.Fatalf("wrapped description for %q = %q, want %q with continuation at column %d:\n%s", label, got, description, descriptionAt, rendered)
		}
		if len(parts) < 2 {
			t.Fatalf("description for %q stayed on one line at narrow width:\n%s", label, rendered)
		}
		return
	}
	t.Fatalf("rendered selection list missing %q:\n%s", label, rendered)
}
