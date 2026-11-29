package app

import (
	"context"
	"strings"
	"testing"

	bubbletea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"codex_go/appserver"
	"codex_go/session"
	codextui "codex_go/tui"
	agentsoverview "codex_go/tui/agents_overview"
	"codex_go/tui/keymsg"
)

func dashboardThreadRows() []*appserver.Thread {
	idle := appserver.IdleStatus()
	active := appserver.ThreadStatus{Type: "active", ActiveFlags: []appserver.ThreadActiveFlag{}}
	waiting := appserver.ThreadStatus{Type: "active", ActiveFlags: []appserver.ThreadActiveFlag{appserver.ThreadActiveFlagWaitingOnApproval}}
	notLoaded := appserver.NotLoadedStatus()
	branch := "main"
	parent := "root-1"
	name := "alpha"
	model := "gpt-5.4"
	effort := appserver.ReasoningEffort("high")
	return []*appserver.Thread{
		{ID: "root-1", Name: &name, Preview: "fix parser", CWD: "/work/a", Status: active, Model: &model, ReasoningEffort: &effort, GitInfo: &appserver.GitInfo{Branch: &branch}},
		{ID: "root-2", Preview: "idle task", CWD: "/work/b", Status: idle},
		{ID: "root-3", Preview: "needs approval", CWD: "/work/c", Status: waiting},
		{ID: "sub-1", ParentThreadID: &parent, Preview: "subagent", CWD: "/work/a", Status: active},
		{ID: "root-4", Preview: "finished", CWD: "/work/d", Status: notLoaded},
	}
}

func TestAgentsOverviewHidesAttachedAndEphemeralThreadsLikeRust(t *testing.T) {
	threads := dashboardThreadRows()
	parent := "root-1"
	threads = append(threads,
		&appserver.Thread{ID: "attached-side", AttachedToThreadID: &parent, Preview: "saved side chat", Status: appserver.IdleStatus()},
		&appserver.Thread{ID: "ephemeral-side", Ephemeral: true, Preview: "temporary side chat", Status: appserver.IdleStatus()},
	)
	rows := agentsOverviewRowsFromThreads(threads, "root-1")
	byID := map[string]agentsoverview.Row{}
	for _, row := range rows {
		byID[row.ThreadID] = row
	}
	if _, ok := byID["attached-side"]; ok {
		t.Fatalf("attached side chat leaked into overview rows: %#v", rows)
	}
	if _, ok := byID["ephemeral-side"]; ok {
		t.Fatalf("ephemeral thread leaked into overview rows: %#v", rows)
	}
	if _, ok := byID["root-1"]; !ok {
		t.Fatalf("attached side chat removed its parent root: %#v", rows)
	}
	if got := byID["root-1"].ChildThreadIDs; len(got) != 1 || got[0] != "sub-1" {
		t.Fatalf("root-1 child threads = %#v, want sub-1", got)
	}
}

func TestAgentsOverviewRowsFromThreadsLikeRust(t *testing.T) {
	rows := agentsOverviewRowsFromThreads(dashboardThreadRows(), "root-1")
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want 4 (subagent folded)", len(rows))
	}
	byID := map[string]agentsoverview.Row{}
	for _, row := range rows {
		byID[row.ThreadID] = row
	}
	root1, ok := byID["root-1"]
	if !ok {
		t.Fatal("missing root-1")
	}
	if !root1.IsCurrent || !root1.StatusActive || root1.Group != agentsoverview.GroupWorking {
		t.Fatalf("root-1 row = %#v", root1)
	}
	if root1.Name != "alpha" || root1.GitBranch != "main" || root1.CWD != "/work/a" {
		t.Fatalf("root-1 fields = %#v", root1)
	}
	// Rust #50727: the row carries the thread's model and reasoning effort.
	if root1.Model != "gpt-5.4" || root1.ReasoningEffort != "high" {
		t.Fatalf("root-1 model/reasoning = %#v", root1)
	}
	if len(root1.ChildThreadIDs) != 1 || root1.ChildThreadIDs[0] != "sub-1" {
		t.Fatalf("root-1 child threads = %#v, want sub-1", root1.ChildThreadIDs)
	}
	if len(byID["root-2"].ChildThreadIDs) != 0 {
		t.Fatalf("root-2 child threads = %#v, want none", byID["root-2"].ChildThreadIDs)
	}
	if byID["root-2"].Group != agentsoverview.GroupReady || byID["root-2"].StatusActive {
		t.Fatalf("root-2 row = %#v", byID["root-2"])
	}
	if byID["root-3"].Group != agentsoverview.GroupNeedsYou {
		t.Fatalf("root-3 group = %v, want NeedsYou", byID["root-3"].Group)
	}
	if byID["root-4"].Group != agentsoverview.GroupFinished {
		t.Fatalf("root-4 group = %v, want Finished", byID["root-4"].Group)
	}
}

func dashboardRecords() []session.Record {
	branch := "feature"
	inProgress := "inprogress"
	failed := "error"
	return []session.Record{
		{ID: "r-1", Title: "beta", Metadata: session.Metadata{CWD: "/work/b", Git: map[string]string{"branch": branch}, RolloutTurns: []session.TurnSnapshot{{ID: "t-1", Status: inProgress}}}},
		{ID: "r-2", Title: "gamma", Metadata: session.Metadata{CWD: "/work/c", RolloutTurns: []session.TurnSnapshot{{ID: "t-2", Status: failed}}}},
		{ID: "r-3", Title: "delta", Metadata: session.Metadata{CWD: "/work/d"}},
		{ID: "r-4", Title: "archived", Archived: true, Metadata: session.Metadata{CWD: "/work/e"}},
		{ID: "r-5", Title: "sub", ParentThreadID: "r-1", Metadata: session.Metadata{CWD: "/work/b"}},
	}
}

func TestAgentsOverviewRowsFromRecordsLikeRust(t *testing.T) {
	rows := agentsOverviewRowsFromRecords(dashboardRecords(), "")
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want 4 (subagent excluded)", len(rows))
	}
	byID := map[string]agentsoverview.Row{}
	for _, row := range rows {
		byID[row.ThreadID] = row
	}
	if byID["r-1"].Group != agentsoverview.GroupWorking || !byID["r-1"].StatusActive {
		t.Fatalf("r-1 row = %#v", byID["r-1"])
	}
	if byID["r-1"].GitBranch != "feature" {
		t.Fatalf("r-1 branch = %q", byID["r-1"].GitBranch)
	}
	if byID["r-2"].Group != agentsoverview.GroupNeedsYou {
		t.Fatalf("r-2 group = %v, want NeedsYou", byID["r-2"].Group)
	}
	if byID["r-3"].Group != agentsoverview.GroupReady {
		t.Fatalf("r-3 group = %v, want Ready", byID["r-3"].Group)
	}
	if byID["r-4"].Group != agentsoverview.GroupFinished {
		t.Fatalf("r-4 group = %v, want Finished", byID["r-4"].Group)
	}
	if _, exists := byID["r-5"]; exists {
		t.Fatal("subagent record r-5 should be excluded")
	}
}

func TestLocalAgentGroupForRecord(t *testing.T) {
	archived := &session.Record{Archived: true}
	if group, active := localAgentGroupForRecord(archived); group != agentsoverview.GroupFinished || active {
		t.Fatalf("archived = %v/%v", group, active)
	}
	empty := &session.Record{}
	if group, _ := localAgentGroupForRecord(empty); group != agentsoverview.GroupReady {
		t.Fatalf("empty = %v, want Ready", group)
	}
}

type fakeAgentsDashboardSource struct {
	rows        []agentsoverview.Row
	listErr     error
	newSessions []string
	stopped     []string
	renamed     map[string]string
	archived    []string
	deleted     []string
	newErr      error
}

func (s *fakeAgentsDashboardSource) List(ctx context.Context) ([]agentsoverview.Row, error) {
	return s.rows, s.listErr
}

func (s *fakeAgentsDashboardSource) NewSession(ctx context.Context, cwd string) (string, error) {
	s.newSessions = append(s.newSessions, cwd)
	return "new-1", s.newErr
}

func (s *fakeAgentsDashboardSource) Stop(ctx context.Context, threadID string) error {
	s.stopped = append(s.stopped, threadID)
	return nil
}

func (s *fakeAgentsDashboardSource) Rename(ctx context.Context, threadID, name string) error {
	if s.renamed == nil {
		s.renamed = map[string]string{}
	}
	s.renamed[threadID] = name
	return nil
}

func (s *fakeAgentsDashboardSource) Archive(ctx context.Context, threadID string) error {
	s.archived = append(s.archived, threadID)
	return nil
}

func (s *fakeAgentsDashboardSource) Delete(ctx context.Context, threadID string) error {
	s.deleted = append(s.deleted, threadID)
	return nil
}

func (s *fakeAgentsDashboardSource) Close() {}

func newFakeDashboardSource() *fakeAgentsDashboardSource {
	return &fakeAgentsDashboardSource{rows: []agentsoverview.Row{
		{ThreadID: "root-1", Name: "alpha", Preview: "fix parser", CWD: "/work/a", Group: agentsoverview.GroupWorking, StatusActive: true},
		{ThreadID: "root-2", Name: "beta", Preview: "idle", CWD: "/work/a", Group: agentsoverview.GroupReady},
	}}
}

func keyRunes(runes ...rune) keymsg.KeyMsg {
	return keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: runes}
}

func keyPress(keyType keymsg.KeyType) keymsg.KeyMsg {
	return keymsg.KeyMsg{Type: keyType}
}

func TestAgentsDashboardLoadsAndRenders(t *testing.T) {
	source := newFakeDashboardSource()
	model := newAgentsDashboardModel(context.Background(), source, nil)
	command := model.Init()
	if command == nil {
		t.Fatal("Init returned no refresh command")
	}
	if _, command := model.Update(bubbletea.WindowSizeMsg{Width: 120, Height: 24}); command != nil {
		t.Fatal("WindowSizeMsg returned a command")
	}
	message := command()
	updated, _ := model.Update(message)
	finished, ok := updated.(*agentsDashboardModel)
	if !ok {
		t.Fatalf("Update returned %T", updated)
	}
	output := finished.ViewContent()
	for _, want := range []string{"Agent command center", "Working 1", "Ready 1", "alpha", "beta"} {
		if !strings.Contains(output, want) {
			t.Errorf("view missing %q:\n%s", want, output)
		}
	}
}

// Rust #45255: `n` starts a session in the selected checkout without sending a
// turn, and the host receives it as the dashboard's opened session.
func TestAgentsDashboardNewSession(t *testing.T) {
	source := newFakeDashboardSource()
	model := newAgentsDashboardModel(context.Background(), source, nil)
	model.view.ApplyRefresh(source.rows, "")

	updated, command := model.Update(keyRunes('n'))
	if command == nil {
		t.Fatal("n returned no new-session command")
	}
	message := command()
	updated, _ = updated.Update(message)
	finished := updated.(*agentsDashboardModel)
	if len(source.newSessions) != 1 || source.newSessions[0] != "/work/a" {
		t.Fatalf("new session cwds = %v, want [/work/a]", source.newSessions)
	}
	if !finished.done || finished.result == nil {
		t.Fatalf("dashboard result = %#v done=%v", finished.result, finished.done)
	}
	if finished.result.OpenedThreadID != "new-1" || !finished.result.NewSession || finished.result.CWD != "/work/a" {
		t.Fatalf("result = %#v", finished.result)
	}

	// Typing outside the editor no longer composes a task.
	typed := newAgentsDashboardModel(context.Background(), source, nil)
	typed.view.ApplyRefresh(source.rows, "")
	for _, r := range "add tests" {
		typed.Update(keyRunes(r))
	}
	if typed.view.State.Input != "" {
		t.Fatalf("browsing accepted text input: %q", typed.view.State.Input)
	}
}

func TestAgentsDashboardOpenSelectedThread(t *testing.T) {
	source := newFakeDashboardSource()
	model := newAgentsDashboardModel(context.Background(), source, nil)
	model.view.ApplyRefresh(source.rows, "")
	model.view.Selected = 1
	updated, command := model.Update(keyPress(keymsg.KeyEnter))
	if command == nil {
		t.Fatal("enter returned no quit command")
	}
	if _, ok := command().(bubbletea.QuitMsg); !ok {
		t.Fatalf("enter command did not produce QuitMsg")
	}
	finished := updated.(*agentsDashboardModel)
	if !finished.done || finished.result == nil || finished.result.OpenedThreadID != "root-2" {
		t.Fatalf("open result = %#v done=%v", finished.result, finished.done)
	}
}

func TestAgentsDashboardExitOnEsc(t *testing.T) {
	source := newFakeDashboardSource()
	model := newAgentsDashboardModel(context.Background(), source, nil)
	model.view.ApplyRefresh(source.rows, "")
	updated, command := model.Update(keyPress(keymsg.KeyEsc))
	if command == nil {
		t.Fatal("esc returned no quit command")
	}
	if _, ok := command().(bubbletea.QuitMsg); !ok {
		t.Fatalf("esc command did not produce QuitMsg")
	}
	if !updated.(*agentsDashboardModel).done {
		t.Fatal("esc did not finish the dashboard")
	}
}

func TestAgentsDashboardStopSelected(t *testing.T) {
	source := newFakeDashboardSource()
	model := newAgentsDashboardModel(context.Background(), source, nil)
	model.view.ApplyRefresh(source.rows, "")
	model.view.Selected = 0 // root-1 active
	updated, command := model.Update(keyRunes('x'))
	if command == nil {
		t.Fatal("x returned no stop command")
	}
	message := command()
	updated, _ = updated.Update(message)
	finished := updated.(*agentsDashboardModel)
	_ = finished
	if len(source.stopped) != 1 || source.stopped[0] != "root-1" {
		t.Fatalf("stopped = %v, want [root-1]", source.stopped)
	}
}

func TestAgentsDashboardRenameSelected(t *testing.T) {
	source := newFakeDashboardSource()
	model := newAgentsDashboardModel(context.Background(), source, nil)
	model.view.ApplyRefresh(source.rows, "")
	model.view.Selected = 1
	model.Update(keyRunes('r'))
	if !model.view.State.Renaming {
		t.Fatal("r did not start renaming")
	}
	model.Update(keyRunes(' ', 'v', '2'))
	updated, command := model.Update(keyPress(keymsg.KeyEnter))
	if command == nil {
		t.Fatal("enter returned no rename command")
	}
	message := command()
	updated, _ = updated.Update(message)
	_ = updated
	if got := source.renamed["root-2"]; got != "beta v2" {
		t.Fatalf("renamed = %q, want %q", got, "beta v2")
	}
}

func TestAgentsDashboardSearchAndGrouping(t *testing.T) {
	source := newFakeDashboardSource()
	model := newAgentsDashboardModel(context.Background(), source, nil)
	model.view.ApplyRefresh(source.rows, "")
	model.Update(keyRunes('/'))
	if !model.view.State.Searching {
		t.Fatal("/ did not enter search")
	}
	for _, r := range "idle" {
		model.Update(keyRunes(r))
	}
	if visible := model.view.VisibleIndices(); len(visible) != 1 || model.view.Rows[visible[0]].ThreadID != "root-2" {
		t.Fatalf("search visible = %v", visible)
	}
	model.Update(keyPress(keymsg.KeyEsc))
	if model.view.State.Searching {
		t.Fatal("esc did not exit search")
	}
	model.Update(keyRunes('g'))
	if model.view.State.Grouping != agentsoverview.GroupingDirectory {
		t.Fatalf("g grouping = %v, want directory", model.view.State.Grouping)
	}
	// Rust #45255: browsing ignores text input now that the task composer is
	// gone, so the grouping mode and editor state stay untouched.
	model.Update(keyRunes('z'))
	if model.view.State.Grouping != agentsoverview.GroupingDirectory || model.view.State.Searching || model.view.State.Input != "" {
		t.Fatalf("browsing mutated the view state: %#v", model.view.State)
	}
}

// Rust 1d05b9851c applies the same editor ownership rules to the standalone
// Command Center as the in-session workspace.
func TestAgentsDashboardEditingHintsAndKeysMatchOwnershipLikeRust(t *testing.T) {
	config := codextui.NewKeymapConfig()
	if err := config.Set("list", "accept", []string{"x"}); err != nil {
		t.Fatalf("configure accept: %v", err)
	}
	if err := config.Set("agents", "toggle_grouping", []string{"ctrl-a"}); err != nil {
		t.Fatalf("configure grouping: %v", err)
	}
	model := newAgentsDashboardModel(context.Background(), newFakeDashboardSource(), config)
	model.view.ApplyRefresh(newFakeDashboardSource().rows, "")
	if view := ansi.Strip(model.ViewContent()); !strings.Contains(view, "x open") {
		t.Fatalf("browsing footer did not use configured accept:\n%s", view)
	}
	opened := newAgentsDashboardModel(context.Background(), newFakeDashboardSource(), config)
	opened.view.ApplyRefresh(newFakeDashboardSource().rows, "")
	_, openCmd := opened.Update(keyRunes('x'))
	if !opened.done || openCmd == nil {
		t.Fatal("configured printable accept did not open the selected standalone task")
	}

	model.Update(keyRunes('/'))
	search := ansi.Strip(model.ViewContent())
	groupKey := codextui.KeybindingDisplayLabel("ctrl-a")
	if !strings.Contains(search, "Group: Project  "+groupKey) {
		t.Fatalf("search hid the available grouping binding:\n%s", search)
	}
	if strings.Contains(search, "x open") {
		t.Fatalf("search advertised printable accept:\n%s", search)
	}
	model.Update(keyRunes('x'))
	if got := model.view.State.Search; got != "x" {
		t.Fatalf("search text after printable accept = %q, want x", got)
	}
	model.Update(keyPress(keymsg.KeyCtrlA))
	if got := model.view.State.Grouping; got != agentsoverview.GroupingDirectory {
		t.Fatalf("ctrl-a grouping = %v, want directory", got)
	}

	model.Update(keyPress(keymsg.KeyEsc))
	model.Update(keyRunes('r'))
	model.view.SetInputCursor(len([]rune(model.view.State.Input)))
	rename := ansi.Strip(model.ViewContent())
	if strings.Contains(rename, "Group: Directory  "+groupKey) || strings.Contains(rename, "x rename") {
		t.Fatalf("rename advertised editor-owned bindings:\n%s", rename)
	}
	model.Update(keyPress(keymsg.KeyCtrlA))
	if model.view.State.Grouping != agentsoverview.GroupingDirectory || model.view.State.InputCursor != 0 {
		t.Fatalf("rename ctrl-a changed grouping/cursor: grouping=%v cursor=%d", model.view.State.Grouping, model.view.State.InputCursor)
	}
}

func TestAgentsDashboardStatusFilterTabsLikeRust(t *testing.T) {
	source := newFakeDashboardSource()
	model := newAgentsDashboardModel(context.Background(), source, nil)
	model.view.ApplyRefresh(source.rows, "")
	model.Update(keyPress(keymsg.KeyTab))
	if model.view.State.StatusFilter != agentsoverview.StatusFilterNeedsYou {
		t.Fatalf("status filter = %d", model.view.State.StatusFilter)
	}
	model.Update(keyPress(keymsg.KeyShiftTab))
	if model.view.State.StatusFilter != agentsoverview.StatusFilterAll {
		t.Fatalf("status filter = %d", model.view.State.StatusFilter)
	}
	if !strings.Contains(model.ViewContent(), "tab/shift+tab filter") {
		t.Fatalf("view does not advertise the filter:\n%s", model.ViewContent())
	}
}

func TestAgentsDashboardListErrorShowsNotice(t *testing.T) {
	source := newFakeDashboardSource()
	source.listErr = context.DeadlineExceeded
	model := newAgentsDashboardModel(context.Background(), source, nil)
	command := model.Init()
	updated, _ := model.Update(command())
	finished := updated.(*agentsDashboardModel)
	if !strings.Contains(finished.ViewContent(), "Failed to load shared agents") {
		t.Fatalf("notice missing error:\n%s", finished.ViewContent())
	}
}

// TestAgentsDashboardArchiveKeepsSelectionAdjacentLikeRust covers Rust #50505
// (47379efd52): archiving the selected task keeps the standalone command
// center on the next displayed task instead of jumping to the first row.
// Rust test: agents_overview_actions_tests.rs::archiving_selects_the_next_displayed_task.
func TestAgentsDashboardArchiveKeepsSelectionAdjacentLikeRust(t *testing.T) {
	source := newFakeDashboardSource()
	source.rows = []agentsoverview.Row{
		{ThreadID: "root-1", Name: "alpha", CWD: "/work/a", Group: agentsoverview.GroupReady},
		{ThreadID: "root-2", Name: "beta", CWD: "/work/b", Group: agentsoverview.GroupReady},
		{ThreadID: "root-3", Name: "gamma", CWD: "/work/c", Group: agentsoverview.GroupReady},
		{ThreadID: "root-4", Name: "delta", CWD: "/work/d", Group: agentsoverview.GroupReady},
	}
	model := newAgentsDashboardModel(context.Background(), source, nil)
	model.Update(agentsDashboardListMsg{rows: source.rows})
	model.view.Selected = 1 // root-2
	if got := model.view.SelectedThreadID(); got != "root-2" {
		t.Fatalf("selected task = %q, want root-2", got)
	}

	model.Update(keyRunes('a'))
	updated, command := model.Update(keyRunes('y'))
	model = updated.(*agentsDashboardModel)
	if command == nil {
		t.Fatal("confirmed archive returned no lifecycle command")
	}
	message := command()
	if len(source.archived) != 1 || source.archived[0] != "root-2" {
		t.Fatalf("archived = %#v, want [root-2]", source.archived)
	}

	// The archived task is gone from the next listing.
	source.rows = []agentsoverview.Row{source.rows[0], source.rows[2], source.rows[3]}
	updated, refresh := model.Update(message)
	model = updated.(*agentsDashboardModel)
	if refresh == nil {
		t.Fatal("archived task did not refresh the dashboard")
	}
	listMessage := refresh()
	updated, _ = model.Update(listMessage)
	model = updated.(*agentsDashboardModel)

	if got := model.view.SelectedThreadID(); got != "root-3" {
		t.Fatalf("selection after archive = %q, want the adjacent root-3", got)
	}
	if got := model.view.PendingSelectionAfterRemoval(); got != "" {
		t.Fatalf("pending successor was not consumed: %q", got)
	}
	// Later repaints keep the successor.
	model.Update(agentsDashboardListMsg{rows: source.rows})
	if got := model.view.SelectedThreadID(); got != "root-3" {
		t.Fatalf("selection after repaint = %q, want root-3", got)
	}
}
