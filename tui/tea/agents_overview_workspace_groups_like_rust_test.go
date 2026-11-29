package tea

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bubbletea "charm.land/bubbletea/v2"

	agentsoverview "codex_go/tui/agents_overview"
	"codex_go/utils"
)

func runAgentsOverviewGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
}

func agentsOverviewWorktreeFixture(t *testing.T) (string, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	primary := t.TempDir()
	runAgentsOverviewGit(t, primary, "init")
	if err := os.WriteFile(filepath.Join(primary, "file.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runAgentsOverviewGit(t, primary, "add", "-A")
	runAgentsOverviewGit(t, primary, "commit", "-m", "initial")
	linked := filepath.Join(t.TempDir(), "linked")
	runAgentsOverviewGit(t, primary, "worktree", "add", linked, "-b", "linked-branch")
	for _, root := range []string{primary, linked} {
		if err := os.MkdirAll(filepath.Join(root, "pkg"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return primary, linked
}

// TestAgentsOverviewBackgroundWorktreeGroupsRepaintLikeRust covers the Tea
// event boundary added by Rust afe555b9d3: initial saved-path groups paint
// immediately; a background completion repaints them as one project without
// changing the selected thread.
func TestAgentsOverviewBackgroundWorktreeGroupsRepaintLikeRust(t *testing.T) {
	primary, linked := agentsOverviewWorktreeFixture(t)
	primaryCWD := filepath.Join(primary, "pkg")
	linkedCWD := filepath.Join(linked, "pkg")
	rows := []agentsoverview.Row{
		{ThreadID: "primary", Name: "primary", CWD: primaryCWD, Group: agentsoverview.GroupReady},
		{ThreadID: "linked", Name: "linked", CWD: linkedCWD, Group: agentsoverview.GroupReady},
	}
	model := NewModel(nil, Options{Width: 180, Height: 30, LocalSession: true})
	model.agentsOverview = agentsoverview.New(rows, "linked", false)
	model.agentsOverviewWorkspaceGroups = agentsoverview.NewWorkspaceGroups()
	model.agentsOverview.SetWorkspaceGroups(model.agentsOverviewWorkspaceGroups)
	model.agentsOverview.SetWorktreesEnabled(true)
	model.agentsOverviewWorkspaceSubscription = model.agentsOverviewWorkspaceGroups.Subscribe()
	events := make(chan any, 8)
	model.frames.attach(func(message bubbletea.Msg) { events <- message })
	model.startAgentsOverviewGroupsWaiter()
	defer model.closeAgentsOverview()

	initial := utils.StripANSI(strings.Join(model.agentsOverview.Render(180, 30), "\n"))
	if !strings.Contains(initial, primaryCWD) || !strings.Contains(initial, linkedCWD) {
		t.Fatalf("initial saved-path groups missing:\n%s", initial)
	}
	if got := model.agentsOverview.SelectedThreadID(); got != "linked" {
		t.Fatalf("initial selection = %q, want linked", got)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case message := <-events:
			updated, _ := model.Update(message)
			model = updated.(*Model)
		case <-time.After(time.Until(deadline)):
			t.Fatal("timed out waiting for workspace-group repaint")
		}
		rendered := utils.StripANSI(strings.Join(model.agentsOverview.Render(180, 30), "\n"))
		if strings.Contains(rendered, linkedCWD) {
			continue
		}
		canonicalPrimary, err := filepath.EvalSymlinks(primaryCWD)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(rendered, canonicalPrimary) {
			t.Fatalf("resolved primary heading missing:\n%s", rendered)
		}
		if got := model.agentsOverview.SelectedThreadID(); got != "linked" {
			t.Fatalf("selection after regrouping = %q, want linked", got)
		}
		break
	}
}
