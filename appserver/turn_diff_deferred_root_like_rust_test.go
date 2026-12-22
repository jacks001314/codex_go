package appserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex_go/model"
	"codex_go/runtimeutil"
	"codex_go/session"
	"codex_go/tool"
	"codex_go/turn"
	"codex_go/utils"
)

// TestTurnDiffDefersDisplayRootUntilFirstPatchLikeRust pins Rust #69666: the
// turn's display root is discovered the first time a patch touches an
// environment, not at turn start, so a repository that appears after the turn
// started is still used for the published diff paths.
func TestTurnDiffDefersDisplayRootUntilFirstPatchLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	sink := NewNotificationBuffer()
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	nested := filepath.Join(repo, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	agent := &lateGitMarkerRuntimeAgent{
		applyPatchRuntimeAgent: &applyPatchRuntimeAgent{
			patch: "*** Begin Patch\n*** Add File: diff.txt\n+hello diff\n*** End Patch",
		},
		gitRoot: repo,
	}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		Agent:        agent,
		ThreadStatus: NewThreadStatusManager(),
		Environment:  NewEnvironmentManager(EnvironmentShellInfo{Name: "sh"}, nested),
		DefaultCWD:   nested,
	})
	defer closeNotificationTestRouter(t, router)
	router.SetNotificationSink(sink)

	threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{
		CWD:    nested,
		Prompt: "patch turn",
	}))
	if threadStart.Error != nil {
		t.Fatalf("thread start error: %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID
	turnStart := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{
		ThreadID: threadID,
		Prompt:   "apply patch",
		CWD:      nested,
	}))
	if turnStart.Error != nil {
		t.Fatalf("turn start error: %+v", turnStart.Error)
	}
	waitNotificationTestTurnWorkers(t, router)
	diff := lastTurnDiffNotification(sink, turnStart.Result.(*turn.TurnStartResponse).Turn.ID)
	if diff == nil {
		t.Fatal("apply patch published no turn diff")
	}
	if !strings.Contains(diff.Diff, "diff --git a/nested/diff.txt b/nested/diff.txt") {
		t.Fatalf("turn diff paths are not repo-relative: %q", diff.Diff)
	}
	if strings.Contains(diff.Diff, filepath.ToSlash(repo)) {
		t.Fatalf("turn diff leaked an absolute path: %q", diff.Diff)
	}
}

// lateGitMarkerRuntimeAgent creates the repository marker after the turn
// started (when the model is first sampled) but before the first edit, which is
// the #69666 timing a turn-start root lookup cannot see.
type lateGitMarkerRuntimeAgent struct {
	*applyPatchRuntimeAgent
	gitRoot string
	marked  bool
}

func (a *lateGitMarkerRuntimeAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if !a.marked {
		a.marked = true
		if err := os.MkdirAll(filepath.Join(a.gitRoot, ".git"), 0o755); err != nil {
			return nil, err
		}
	}
	return a.applyPatchRuntimeAgent.Run(ctx, request)
}

// TestTurnDiffReportedFromCommittedItemResolvesRootLikeRust pins the path the
// Go runtime publishes turn diffs through: the committed apply_patch session
// item carries its registered working directory, which suffices to render a
// repo-relative path even though the active turn is already consumed.
func TestTurnDiffReportedFromCommittedItemResolvesRootLikeRust(t *testing.T) {
	cwd := t.TempDir()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter:   NewRouter(session.NewStore(t.TempDir())),
		Turns:          turn.NewTurnService(),
		ThreadStatus:   NewThreadStatusManager(),
		ServerRequests: NewServerRequestBroker(),
		Environment:    NewEnvironmentManager(EnvironmentShellInfo{Name: "sh"}, cwd),
		DefaultCWD:     cwd,
	})
	sink := NewNotificationBuffer()
	router.SetNotificationSink(sink)
	const threadID = "thread-turn-diff-registered"
	const turnID = "turn-turn-diff-registered"
	params := &turn.TurnStartParams{ThreadID: threadID, CWD: cwd}
	if err := router.threads.RegisterTurn(threadID, turnID, func() {}, time.Now().UTC().UnixMilli(), params); err != nil {
		t.Fatalf("register turn: %v", err)
	}
	cwdURI, ok := utils.InferredPathURI(cwd)
	if !ok || cwdURI == nil {
		t.Fatalf("InferredPathURI(%q) failed", cwd)
	}
	registered := tool.RegisteredPathForEnvironmentCWD(localEnvironmentID, cwd)
	if registered == nil {
		t.Fatal("RegisteredPathForEnvironmentCWD returned nil")
	}
	router.notifyTurnDiffFromSessionItem(threadID, turnID, &session.Item{
		Name: "apply_patch",
		Data: map[string]any{
			"success":        true,
			"environmentCwd": registered,
			"appliedChanges": []runtimeutil.FileChange{{
				Kind:       runtimeutil.ChangeAdd,
				Path:       "diff.txt",
				NewContent: "hello\n",
			}},
		},
	})
	diff := lastTurnDiffNotification(sink, turnID)
	if diff == nil || !strings.Contains(diff.Diff, "diff --git a/diff.txt b/diff.txt") {
		t.Fatalf("turn diff = %#v, want repo-relative paths", diff)
	}
}

// TestTurnDiffPrefixesFirstDiffOfMultiEnvironmentTurnLikeRust pins the other
// half of Rust #69666: the environment count decides when diff headers gain an
// environment id prefix, so the very first diff of a multi-environment turn is
// already prefixed even though only one root has been resolved.
func TestTurnDiffPrefixesFirstDiffOfMultiEnvironmentTurnLikeRust(t *testing.T) {
	cwd := t.TempDir()
	manager := NewEnvironmentManager(EnvironmentShellInfo{Name: "sh"}, cwd)
	manager.records["local"] = EnvironmentRecord{EnvironmentID: "local"}
	manager.records["remote"] = EnvironmentRecord{EnvironmentID: "remote"}
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(session.NewStore(t.TempDir())),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
		Environment:  manager,
		DefaultCWD:   cwd,
	})
	defer router.Close()
	params := &turn.TurnStartParams{
		ThreadID: "thread-multi-env",
		CWD:      cwd,
		Environments: []map[string]any{
			{"environmentId": "local", "cwd": cwd},
			{"environmentId": "remote", "cwd": "/remote/cwd"},
		},
	}
	if err := router.registerTrackedActiveRuntimeTurn(params.ThreadID, "turn-multi-env", nil, 1, params); err != nil {
		t.Fatalf("register turn: %v", err)
	}
	tracker := router.activeDiffTracker(params.ThreadID, "turn-multi-env")
	if tracker == nil {
		t.Fatal("no diff tracker for the active turn")
	}
	if count := router.turnDiffEnvironmentCount(params.ThreadID); count != 2 {
		t.Fatalf("turnDiffEnvironmentCount() = %d, want 2", count)
	}
	router.resolveTurnDiffDisplayRootForEnvironment(params.ThreadID, tracker, "local", cwd)
	tracker.Track("local", []runtimeutil.FileChange{{
		Kind:       runtimeutil.ChangeAdd,
		Path:       filepath.Join(cwd, "local.txt"),
		NewContent: "local\n",
	}}, true)
	diff := tracker.UnifiedDiff()
	if diff == nil {
		t.Fatal("no unified diff for the first patch of a multi-environment turn")
	}
	if !strings.HasPrefix(*diff, "diff --git a/local/local.txt") {
		t.Fatalf("first diff of a multi-environment turn = %q, want an environment prefix", *diff)
	}
}
