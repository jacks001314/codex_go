package tea

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	codextui "codex_go/tui"
	agentsoverview "codex_go/tui/agents_overview"
	"codex_go/tui/keymsg"
)

func agentsOverviewHintTestModel(t *testing.T, config *codextui.KeymapConfig) *Model {
	t.Helper()
	model := NewModel(codextui.NewState(nil), Options{
		Width:        120,
		Height:       24,
		KeymapConfig: config,
		OnAgentsOverviewRefresh: func(string) ([]agentsoverview.Row, error) {
			return agentsOverviewTestRows(), nil
		},
	})
	model.applyAgentsCommand()
	model.agentsOverview.Rows = agentsOverviewTestRows()
	return model
}

func commandCenterColumn(view string) string {
	lines := strings.Split(ansi.Strip(view), "\n")
	for index, line := range lines {
		if center, _, ok := strings.Cut(line, "│"); ok {
			lines[index] = center
		}
	}
	return strings.Join(lines, "\n")
}

// Rust 1d05b9851c: a visible but unfocused dock advertises only the binding
// that returns keyboard focus to the Command Center.
func TestAgentsOverviewDockUnfocusedShowsOnlyFocusHintLikeRust(t *testing.T) {
	model := newAgentsOverviewDockModel(t, 120)
	model.agentsOverviewNotice = ""
	model.agentsOverview.Rows = agentsOverviewTestRows()
	if !model.focusAgentsOverviewDockConversation() {
		t.Fatal("conversation did not take dock focus")
	}
	model.syncAgentsOverviewRenderState()
	if model.agentsOverview.HintMode != agentsoverview.HintModeFocusable || model.agentsOverview.FocusHint == "" {
		t.Fatalf("render hint state = mode %v key %q", model.agentsOverview.HintMode, model.agentsOverview.FocusHint)
	}
	rendered := model.agentsOverview.RenderStyled(36, 30)
	unfocused := commandCenterColumn(strings.Join(rendered, "\n"))
	want := codextui.KeybindingDisplayLabel("ctrl-x a") + " focus Command Center"
	if !strings.Contains(unfocused, want) {
		t.Fatalf("unfocused Command Center missing %q:\n%s", want, unfocused)
	}
	for _, unavailable := range []string{"navigate", " open", " new", " filter"} {
		if strings.Contains(unfocused, unavailable) {
			t.Errorf("unfocused Command Center advertises %q:\n%s", unavailable, unfocused)
		}
	}

	if !model.focusAgentsOverviewDockCenter() {
		t.Fatal("Command Center did not regain dock focus")
	}
	focused := commandCenterColumn(model.viewString())
	if strings.Contains(focused, "focus Command Center") {
		t.Fatalf("focused Command Center kept the focus hint:\n%s", focused)
	}
	if !strings.Contains(focused, "navigate") || !strings.Contains(focused, " open") {
		t.Fatalf("focused Command Center did not restore action hints:\n%s", focused)
	}
}

func TestAgentsOverviewDockFocusHintUsesConfiguredOpenBindingLikeRust(t *testing.T) {
	config := codextui.NewKeymapConfig()
	if err := config.Set("global", "open_agents", []string{"alt-a"}); err != nil {
		t.Fatalf("configure open agents: %v", err)
	}
	state := codextui.NewState(nil)
	state.SetThreadID("parent-a")
	model := NewModel(state, Options{Width: 120, Height: 30, KeymapConfig: config})
	model.featureSettings = map[string]bool{sideWorkspaceFeatureKey: true}
	model.ownedScreen = true
	model.refreshTranscript()
	model.applyAgentsCommand()
	if got := model.agentsOverviewFocusHint(); got != codextui.KeybindingDisplayLabel("alt-a") {
		t.Fatalf("resolved focus hint = %q, want %q", got, codextui.KeybindingDisplayLabel("alt-a"))
	}
	if !model.focusAgentsOverviewDockConversation() {
		t.Fatal("conversation did not take dock focus")
	}
	model.syncAgentsOverviewRenderState()
	rendered := model.agentsOverview.RenderStyled(36, 30)
	unfocused := commandCenterColumn(strings.Join(rendered, "\n"))
	want := codextui.KeybindingDisplayLabel("alt-a") + " focus Command Center"
	if !strings.Contains(unfocused, want) {
		t.Fatalf("configured focus hint missing %q:\n%s", want, unfocused)
	}
	if strings.Contains(unfocused, "ctrl+x a focus Command Center") {
		t.Fatalf("configured focus hint kept the default leader chord:\n%s", unfocused)
	}
}

// Rust 1d05b9851c: search consumes printable input, but a non-printable agent
// binding remains both advertised and executable.
func TestAgentsOverviewSearchHintsMatchInputOwnershipLikeRust(t *testing.T) {
	config := codextui.NewKeymapConfig()
	if err := config.Set("list", "accept", []string{"x"}); err != nil {
		t.Fatalf("configure accept: %v", err)
	}
	if err := config.Set("agents", "toggle_grouping", []string{"ctrl-a"}); err != nil {
		t.Fatalf("configure grouping: %v", err)
	}
	model := agentsOverviewHintTestModel(t, config)
	active := ansi.Strip(model.renderAgentsOverview())
	if !strings.Contains(active, "x open") {
		t.Fatalf("browsing footer did not use the configured accept key:\n%s", active)
	}
	opened := agentsOverviewHintTestModel(t, config)
	opened.Update(agentsKeyEvent('x'))
	if opened.agentsOverview == nil || opened.agentsOverview.Completion != agentsoverview.CompletionAccepted {
		t.Fatal("configured printable accept did not activate the selected task while browsing")
	}

	model.Update(agentsF3Event())
	search := ansi.Strip(model.renderAgentsOverview())
	groupKey := codextui.KeybindingDisplayLabel("ctrl-a")
	if !strings.Contains(search, "Group: Project  "+groupKey) {
		t.Fatalf("search hid the available grouping binding:\n%s", search)
	}
	if strings.Contains(search, "x open") {
		t.Fatalf("search advertised its printable accept binding:\n%s", search)
	}
	model.Update(agentsKeyEvent('x'))
	if got := model.agentsOverview.State.Search; got != "x" {
		t.Fatalf("search text after printable accept = %q, want x", got)
	}
	before := model.agentsOverview.State.Grouping
	model.Update(key(keymsg.KeyCtrlA))
	if got := model.agentsOverview.State.Grouping; got == before {
		t.Fatalf("ctrl-a did not toggle grouping during search: %v", got)
	}

	plain := agentsOverviewHintTestModel(t, codextui.NewKeymapConfig())
	plain.Update(agentsF3Event())
	plain.Update(agentsKeyEvent('g'))
	if got := plain.agentsOverview.State.Search; got != "g" {
		t.Fatalf("search text = %q, want g", got)
	}
	if rendered := ansi.Strip(plain.renderAgentsOverview()); strings.Contains(rendered, "Group: Project  g") {
		t.Fatalf("search advertised grouping key owned by the editor:\n%s", rendered)
	}
}

// Rust 1d05b9851c: rename hides editor-owned action hints, and ctrl-a moves
// the rename cursor rather than toggling grouping.
func TestAgentsOverviewRenameHintsMatchInputOwnershipLikeRust(t *testing.T) {
	config := codextui.NewKeymapConfig()
	if err := config.Set("list", "accept", []string{"x"}); err != nil {
		t.Fatalf("configure accept: %v", err)
	}
	if err := config.Set("agents", "toggle_grouping", []string{"ctrl-a"}); err != nil {
		t.Fatalf("configure grouping: %v", err)
	}
	model := agentsOverviewHintTestModel(t, config)
	model.agentsOverview.BeginRename()
	model.agentsOverview.SetInputCursor(len([]rune(model.agentsOverview.State.Input)))
	beforeGrouping := model.agentsOverview.State.Grouping
	rename := ansi.Strip(model.renderAgentsOverview())
	groupKey := codextui.KeybindingDisplayLabel("ctrl-a")
	if strings.Contains(rename, "Group: Project  "+groupKey) {
		t.Fatalf("rename advertised editor-owned grouping key:\n%s", rename)
	}
	if strings.Contains(rename, "x rename") {
		t.Fatalf("rename advertised its printable accept binding:\n%s", rename)
	}

	model.Update(key(keymsg.KeyCtrlA))
	if got := model.agentsOverview.State.Grouping; got != beforeGrouping {
		t.Fatalf("ctrl-a changed grouping during rename: %v", got)
	}
	if got := model.agentsOverview.State.InputCursor; got != 0 {
		t.Fatalf("ctrl-a rename cursor = %d, want 0", got)
	}
	if !model.agentsOverview.State.Renaming {
		t.Fatal("ctrl-a ended rename")
	}
}

func TestAgentsOverviewRenameLeavesNonEditorActionAvailableLikeRust(t *testing.T) {
	config := codextui.NewKeymapConfig()
	if err := config.Set("agents", "toggle_grouping", []string{"ctrl-g"}); err != nil {
		t.Fatalf("configure grouping: %v", err)
	}
	model := agentsOverviewHintTestModel(t, config)
	model.agentsOverview.BeginRename()
	rename := ansi.Strip(model.renderAgentsOverview())
	if !strings.Contains(rename, "Group: Project  "+codextui.KeybindingDisplayLabel("ctrl-g")) {
		t.Fatalf("rename hid non-editor grouping binding:\n%s", rename)
	}
	model.Update(key(keymsg.KeyCtrlG))
	if got := model.agentsOverview.State.Grouping; got != agentsoverview.GroupingDirectory {
		t.Fatalf("ctrl-g grouping = %v, want directory", got)
	}
	if !model.agentsOverview.State.Renaming {
		t.Fatal("non-editor action ended rename")
	}
}
