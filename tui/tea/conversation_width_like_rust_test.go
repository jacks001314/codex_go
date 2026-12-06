package tea

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	codextui "codex_go/tui"
)

// Rust #65216: `tui.max_conversation_width` caps the transcript and the prompt
// box while the terminal keeps its size (App::conversation_area,
// LocalSettings::conversation_width).
func TestMaxConversationWidthCapsTranscriptAndComposerLikeRust(t *testing.T) {
	tests := []struct {
		name       string
		terminal   int
		cap        int
		wantWidth  int
		wantSeries int
	}{
		{name: "unset uses the available width", terminal: 160, cap: 0, wantWidth: 160, wantSeries: 157},
		{name: "wider terminal is capped", terminal: 160, cap: 80, wantWidth: 80, wantSeries: 77},
		{name: "narrower terminal keeps its width", terminal: 62, cap: 80, wantWidth: 62, wantSeries: 59},
		{name: "cap above the terminal changes nothing", terminal: 100, cap: 160, wantWidth: 100, wantSeries: 97},
		{name: "minimum cap", terminal: 120, cap: 20, wantWidth: 20, wantSeries: 17},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			state := codextui.NewState(nil)
			model := NewModel(state, Options{
				Width:                testCase.terminal,
				Height:               24,
				MaxConversationWidth: testCase.cap,
			})
			if model.width != testCase.terminal {
				t.Fatalf("terminal width = %d, want %d", model.width, testCase.terminal)
			}
			if model.transcript.Width != testCase.wantWidth {
				t.Fatalf("transcript width = %d, want %d", model.transcript.Width, testCase.wantWidth)
			}
			// Rust sizes the textarea to the composer width minus the right
			// margin, and the cap applies to the prompt box too.
			if got := model.composer.Width(); got != testCase.wantSeries {
				t.Fatalf("composer width = %d, want %d", got, testCase.wantSeries)
			}
		})
	}
}

// The painted frame keeps every terminal column (the backdrop is inset on the
// right, not the terminal) while no conversation row reaches past the cap.
func TestMaxConversationWidthKeepsFrameWidthLikeRust(t *testing.T) {
	const (
		terminal = 160
		cap      = 80
	)
	state := codextui.NewState(nil)
	state.AddMessage(codextui.RoleUser, strings.Repeat("wide terminal ", 12))
	model := NewModel(state, Options{Width: terminal, Height: 24, MaxConversationWidth: cap})
	model.refreshTranscript()

	frame := model.viewString()
	lines := strings.Split(frame, "\n")
	if len(lines) == 0 {
		t.Fatal("empty frame")
	}
	widestContent := 0
	for index, line := range lines {
		if got := codextui.DisplayWidth(line); got != terminal {
			t.Fatalf("row %d paints %d columns, want the terminal's %d", index, got, terminal)
		}
		trimmed := strings.TrimRight(ansi.Strip(line), " ")
		if width := codextui.DisplayWidth(trimmed); width > widestContent {
			widestContent = width
		}
	}
	if widestContent == 0 {
		t.Fatalf("frame painted no conversation content:\n%s", ansi.Strip(frame))
	}
	if widestContent > cap {
		t.Fatalf("widest conversation row = %d columns, want at most %d:\n%s", widestContent, cap, ansi.Strip(frame))
	}

	uncapped := NewModel(codextui.NewState(nil), Options{Width: terminal, Height: 24})
	uncappedState := codextui.NewState(nil)
	uncappedState.AddMessage(codextui.RoleUser, strings.Repeat("wide terminal ", 12))
	uncapped = NewModel(uncappedState, Options{Width: terminal, Height: 24})
	uncapped.refreshTranscript()
	uncappedContent, _, _ := uncapped.transcriptRenderCached(uncapped.State, uncapped.transcript.Width)
	cappedContent, _, _ := model.transcriptRenderCached(model.State, model.transcript.Width)
	if rows, cappedRows := strings.Count(uncappedContent, "\n"), strings.Count(cappedContent, "\n"); cappedRows <= rows {
		t.Fatalf("capped transcript rows = %d, uncapped = %d: the cap did not re-wrap", cappedRows, rows)
	}
}

// Rust reloads the preference without a terminal resize and reflows the
// retained history (app/config_persistence.rs).
func TestMaxConversationWidthReloadReflowsHistoryLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.AddMessage(codextui.RoleUser, strings.Repeat("reflow me ", 14))
	model := NewModel(state, Options{Width: 160, Height: 24})
	model.refreshTranscript()
	before, _, _ := model.transcriptRenderCached(model.State, model.transcript.Width)
	beforeRows := strings.Count(before, "\n")

	model.adoptMaxConversationWidth(40)
	if model.transcript.Width != 40 {
		t.Fatalf("transcript width after reload = %d, want 40", model.transcript.Width)
	}
	after, _, _ := model.transcriptRenderCached(model.State, model.transcript.Width)
	if rows := strings.Count(after, "\n"); rows <= beforeRows {
		t.Fatalf("reloaded transcript rows = %d, before = %d: the cap did not re-wrap", rows, beforeRows)
	}

	// Clearing the preference restores the terminal width.
	model.adoptMaxConversationWidth(0)
	if model.transcript.Width != 160 {
		t.Fatalf("transcript width after clearing = %d, want 160", model.transcript.Width)
	}
	cleared, _, _ := model.transcriptRenderCached(model.State, model.transcript.Width)
	if rows := strings.Count(cleared, "\n"); rows != beforeRows {
		t.Fatalf("transcript rows after clearing = %d, want %d", rows, beforeRows)
	}
}

// A split pane caps only the conversation it paints; the divider and the
// column budget come from the terminal (Rust paint_companion).
func TestMaxConversationWidthCapsFocusedPaneContentLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.AddMessage(codextui.RoleUser, strings.Repeat("pane text ", 14))
	model := NewModel(state, Options{Width: 160, Height: 30, MaxConversationWidth: 80})
	model.refreshTranscript()

	lines := model.renderFocusedPane(120, 20)
	if model.width != 160 {
		t.Fatalf("pane render left the terminal width at %d, want 160", model.width)
	}
	if len(lines) != 20 {
		t.Fatalf("pane rows = %d, want 20", len(lines))
	}
	for index, line := range lines {
		if got := codextui.DisplayWidth(line); got != 120 {
			t.Fatalf("pane row %d paints %d columns, want the pane's 120", index, got)
		}
		if width := codextui.DisplayWidth(strings.TrimRight(ansi.Strip(line), " ")); width > 80 {
			t.Fatalf("pane row %d content = %d columns, want at most 80: %q", index, width, ansi.Strip(line))
		}
	}
}

// The agents overview owns the frame, so the cap must not shrink it.
func TestMaxConversationWidthSkipsAgentsOverviewLikeRust(t *testing.T) {
	model := newAgentsOverviewDockModel(t, 120)
	model.maxConversationWidth = 80
	if model.agentsOverview == nil {
		t.Fatal("fixture did not open the Command Center")
	}
	if got := model.cappedConversationWidth(); got != 120 {
		t.Fatalf("capped width with the Command Center open = %d, want the terminal's 120", got)
	}
}

// A centered confirmation keeps the terminal's geometry: Rust centers the
// dialog over the frame while only the backdrop is capped (snapshot
// max_conversation_width_keeps_full_access_dialog_centered_over_capped_backdrop).
func TestMaxConversationWidthKeepsCenteredDialogLikeRust(t *testing.T) {
	openDialog := func(cap int) *Model {
		model := NewModel(codextui.NewState(nil), Options{Width: 120, Height: 20, MaxConversationWidth: cap})
		model.openFullAccessConfirmation()
		if model.modal == nil {
			t.Fatal("fixture did not open the confirmation dialog")
		}
		return model
	}
	column := func(model *Model) (int, int) {
		frame := ansi.Strip(model.viewString())
		for _, line := range strings.Split(frame, "\n") {
			if index := strings.Index(line, "Enable full access?"); index >= 0 {
				return index, codextui.DisplayWidth(line)
			}
		}
		t.Fatalf("frame lost the confirmation dialog:\n%s", frame)
		return 0, 0
	}

	uncappedColumn, _ := column(openDialog(0))
	cappedColumn, rowWidth := column(openDialog(20))
	if cappedColumn != uncappedColumn {
		t.Fatalf("capped dialog column = %d, want the terminal-centered %d", cappedColumn, uncappedColumn)
	}
	if rowWidth != 120 {
		t.Fatalf("dialog row paints %d columns, want the terminal's 120", rowWidth)
	}
}
