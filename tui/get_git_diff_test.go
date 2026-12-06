package tui

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBuildGitDiffCommandMatchesRust(t *testing.T) {
	overrides := []GitConfigOverride{
		{Key: "filter.evil.clean"},
		{Key: "filter.evil.process"},
		{Key: "filter.evil.required", Value: "false"},
	}
	command := BuildGitDiffCommand("/workspace", GitFsmonitorBuiltIn, overrides, GitTrackedDiffArgs()...)
	wantArgv := append([]string{"git", "-c", "core.fsmonitor=true", "-c", DisableHooksConfig()}, GitTrackedDiffArgs()...)
	if !reflect.DeepEqual(command.Argv, wantArgv) {
		t.Fatalf("argv = %#v, want %#v", command.Argv, wantArgv)
	}
	if command.CWD != "/workspace" || command.Timeout != GitDiffCommandTimeout || !command.DisableOutputCap {
		t.Fatalf("command metadata = %#v", command)
	}
	if got := command.Env["GIT_CONFIG_COUNT"]; got == nil || *got != "3" {
		t.Fatalf("GIT_CONFIG_COUNT = %v", got)
	}
	if got := command.Env["GIT_CONFIG_KEY_2"]; got == nil || *got != "filter.evil.required" {
		t.Fatalf("GIT_CONFIG_KEY_2 = %v", got)
	}
	if got := command.Env["GIT_CONFIG_VALUE_2"]; got == nil || *got != "false" {
		t.Fatalf("GIT_CONFIG_VALUE_2 = %v", got)
	}
}

func TestGitDiffArgsMatchRust(t *testing.T) {
	wantDiff := []string{"diff", "--no-textconv", "--no-ext-diff", "--submodule=short", "--ignore-submodules=dirty", "--color"}
	if got := GitDiffArgs(); !reflect.DeepEqual(got, wantDiff) {
		t.Fatalf("shared diff args = %#v", got)
	}
	if got := GitTrackedDiffArgs(); !reflect.DeepEqual(got, wantDiff) {
		t.Fatalf("tracked args = %#v", got)
	}
	// The staged comparison is the shared flags plus --cached, and the untracked
	// comparison adds only its own --no-index tail (Rust #65211).
	if got := GitStagedDiffArgs(); !reflect.DeepEqual(got, append(append([]string{}, wantDiff...), "--cached")) {
		t.Fatalf("staged args = %#v", got)
	}

	wantUntracked := []string{"--no-index", "--", "/dev/null", "new.txt"}
	if got := GitUntrackedDiffArgs("new.txt"); !reflect.DeepEqual(got, wantUntracked) {
		t.Fatalf("untracked args = %#v, want %#v", got, wantUntracked)
	}
	// Git reads /dev/null on every platform, and the name reaches diff exactly
	// as the decoded listing reported it (Rust #64616, #65094).
	if got := GitUntrackedDiffArgs(" café.txt"); got[len(got)-1] != " café.txt" {
		t.Fatalf("untracked arg for a spaced name = %q", got[len(got)-1])
	}
	// The listing keeps Git's quoting so every pathname stays ASCII until it is
	// decoded in the TUI (Rust #65094).
	wantListing := []string{"-c", "core.quotePath=true", "ls-files", "--others", "--exclude-standard"}
	if got := GitUntrackedListArgs(); !reflect.DeepEqual(got, wantListing) {
		t.Fatalf("untracked listing args = %#v, want %#v", got, wantListing)
	}
	wantProbe := []string{"rev-parse", "--is-inside-work-tree", "--show-cdup", "--absolute-git-dir"}
	if got := GitWorktreeProbeArgs(); !reflect.DeepEqual(got, wantProbe) {
		t.Fatalf("worktree probe args = %#v, want %#v", got, wantProbe)
	}
}

func TestDiffFilterConfigOverridesMatchRust(t *testing.T) {
	got := DiffFilterConfigOverrides("filter.z.process\x00filter.evil.clean\x00filter.evil.process\x00")
	want := []GitConfigOverride{
		{Key: "filter.evil.clean"},
		{Key: "filter.evil.process"},
		{Key: "filter.evil.required", Value: "false"},
		{Key: "filter.z.clean"},
		{Key: "filter.z.process"},
		{Key: "filter.z.required", Value: "false"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("overrides = %#v, want %#v", got, want)
	}
}

func TestGitCaptureStatusHandlingMatchesRust(t *testing.T) {
	if got, err := GitCaptureDiff(GitTrackedDiffArgs(), GitCommandResult{Stdout: "diff\n", ExitCode: 1}); err != nil || got != "diff\n" {
		t.Fatalf("diff exit 1 = %q err=%v", got, err)
	}
	_, err := GitCaptureDiff(GitTrackedDiffArgs(), GitCommandResult{ExitCode: 2})
	if err == nil || err.Error() != `git ["diff", "--no-textconv", "--no-ext-diff", "--submodule=short", "--ignore-submodules=dirty", "--color"] failed with status 2` {
		t.Fatalf("diff exit 2 err = %v", err)
	}
	_, err = GitCaptureDiff(GitStagedDiffArgs(), GitCommandResult{ExitCode: 128})
	if err == nil || err.Error() != `git ["diff", "--no-textconv", "--no-ext-diff", "--submodule=short", "--ignore-submodules=dirty", "--color", "--cached"] failed with status 128` {
		t.Fatalf("staged exit 128 err = %v", err)
	}
	_, err = GitCaptureStdout(GitUntrackedListArgs(), GitCommandResult{ExitCode: 1})
	if err == nil || err.Error() != `git ["-c", "core.quotePath=true", "ls-files", "--others", "--exclude-standard"] failed with status 1` {
		t.Fatalf("stdout exit 1 err = %v", err)
	}
}

func TestParseUntrackedAndComposeGitDiffMatchesRust(t *testing.T) {
	// Git quotes the names it cannot print as-is; untracked nested repositories
	// are listed as directories and skipped (Rust #65094).
	files, warnings := ParseUntrackedGitFiles("\" caf\\303\\251.txt\"\nnested/\nplain file.txt\n")
	if want := []string{" café.txt", "plain file.txt"}; !reflect.DeepEqual(files, want) {
		t.Fatalf("files = %#v", files)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %#v", warnings)
	}
	// A path that cannot be decoded is reported instead of being dropped.
	files, warnings = ParseUntrackedGitFiles("ok.txt\n\"bad-\\351\"\n")
	if want := []string{"ok.txt"}; !reflect.DeepEqual(files, want) {
		t.Fatalf("files = %#v", files)
	}
	if want := []string{"Warning: incomplete diff. Unsupported untracked path \"bad-\\351\".\n"}; !reflect.DeepEqual(warnings, want) {
		t.Fatalf("warnings = %#v, want %#v", warnings, want)
	}
	if files, _ := ParseUntrackedGitFiles(""); len(files) != 0 {
		t.Fatalf("empty listing = %#v", files)
	}
	if got := ComposeGitDiff("tracked\n", []string{"untracked-a\n", "untracked-b\n"}); got != "tracked\nuntracked-a\nuntracked-b\n" {
		t.Fatalf("composed diff = %q", got)
	}
}

// TestFormatGitDiffMatchesRust covers Rust #65211's two sections: the staged
// patch leads under its own header, and the remaining patches follow only when
// there are any.
func TestFormatGitDiffMatchesRust(t *testing.T) {
	if got := FormatGitDiff("", "working\n"); got != "working\n" {
		t.Fatalf("unstaged only = %q", got)
	}
	if got := FormatGitDiff("staged\n", ""); got != "\x1b[1mStaged\x1b[0m\nstaged\n" {
		t.Fatalf("staged only = %q", got)
	}
	want := "\x1b[1mStaged\x1b[0m\nstaged\n\n\x1b[1mUnstaged and untracked\x1b[0m\nworking\n"
	if got := FormatGitDiff("staged\n", "working\n"); got != want {
		t.Fatalf("both sections = %q, want %q", got, want)
	}
}

func TestReadGitDiffWithRunnerMatchesRustCommandFlow(t *testing.T) {
	cwd := "/workspace"
	overrides := []GitConfigOverride{
		{Key: "filter.evil.clean"},
		{Key: "filter.evil.process"},
		{Key: "filter.evil.required", Value: "false"},
	}
	runner := newScriptedGitDiffRunner(t, []scriptedGitDiffResponse{
		{command: BuildGitProbeCommand(cwd, GitWorktreeProbeArgs()...), output: WorkspaceCommandOutput{ExitCode: 0, Stdout: "true\n"}},
		{command: BuildGitProbeCommand(cwd, "config", "--null", "--get", "core.fsmonitor"), output: WorkspaceCommandOutput{ExitCode: 0, Stdout: "/tmp/fsmonitor-helper\x00"}},
		{command: BuildGitProbeCommand(cwd, "config", "--null", "--type=bool", "--fixed-value", "--get", "core.fsmonitor", "/tmp/fsmonitor-helper"), output: WorkspaceCommandOutput{ExitCode: 128}},
		{command: BuildGitDiffCommand(cwd, GitFsmonitorDisabled, nil, "config", "--null", "--name-only", "--get-regexp", ExecutableFilterConfigPattern), output: WorkspaceCommandOutput{ExitCode: 0, Stdout: "filter.evil.clean\x00filter.evil.process\x00"}},
		{command: BuildGitDiffCommand(cwd, GitFsmonitorDisabled, overrides, GitDiffArgs()...), output: WorkspaceCommandOutput{ExitCode: 1, Stdout: "tracked\n"}},
		{command: BuildGitDiffCommand(cwd, GitFsmonitorDisabled, overrides, GitStagedDiffArgs()...), output: WorkspaceCommandOutput{ExitCode: 0}},
		{command: BuildGitDiffCommand(cwd, GitFsmonitorDisabled, nil, GitUntrackedListArgs()...), output: WorkspaceCommandOutput{ExitCode: 0, Stdout: "new.txt\n"}},
		{command: BuildGitDiffCommand(cwd, GitFsmonitorDisabled, overrides, append(GitDiffArgs(), GitUntrackedDiffArgs("new.txt")...)...), output: WorkspaceCommandOutput{ExitCode: 1, Stdout: "untracked\n"}},
	})

	diff, isRepo, err := ReadGitDiffWithRunner(context.Background(), runner, cwd)
	if err != nil {
		t.Fatalf("ReadGitDiffWithRunner returned error: %v", err)
	}
	if !isRepo || diff != "tracked\nuntracked\n" {
		t.Fatalf("result = (%v, %q), want git repo tracked+untracked", isRepo, diff)
	}
	runner.assertComplete()
}

func TestReadGitDiffWithRunnerReturnsNoRepoLikeRust(t *testing.T) {
	cwd := "/workspace"
	runner := newScriptedGitDiffRunner(t, []scriptedGitDiffResponse{
		{command: BuildGitProbeCommand(cwd, GitWorktreeProbeArgs()...), output: WorkspaceCommandOutput{ExitCode: 128}},
	})

	diff, isRepo, err := ReadGitDiffWithRunner(context.Background(), runner, cwd)
	if err != nil {
		t.Fatalf("ReadGitDiffWithRunner returned error: %v", err)
	}
	if isRepo || diff != "" {
		t.Fatalf("result = (%v, %q), want no repo", isRepo, diff)
	}
	runner.assertComplete()
}

// `/diff` compares the index with HEAD and the working tree with the index, and
// labels both groups when the staged side has a patch (Rust #65211).
func TestReadGitDiffWithRunnerShowsStagedChangesLikeRust(t *testing.T) {
	cwd := "/workspace"
	runner := newScriptedGitDiffRunner(t, []scriptedGitDiffResponse{
		{command: BuildGitProbeCommand(cwd, GitWorktreeProbeArgs()...), output: WorkspaceCommandOutput{ExitCode: 0, Stdout: "true\n"}},
		{command: BuildGitProbeCommand(cwd, "config", "--null", "--get", "core.fsmonitor"), output: WorkspaceCommandOutput{ExitCode: 1}},
		{command: BuildGitDiffCommand(cwd, GitFsmonitorDisabled, nil, "config", "--null", "--name-only", "--get-regexp", ExecutableFilterConfigPattern), output: WorkspaceCommandOutput{ExitCode: 1}},
		{command: BuildGitDiffCommand(cwd, GitFsmonitorDisabled, nil, GitDiffArgs()...), output: WorkspaceCommandOutput{ExitCode: 1, Stdout: "working\n"}},
		{command: BuildGitDiffCommand(cwd, GitFsmonitorDisabled, nil, GitStagedDiffArgs()...), output: WorkspaceCommandOutput{ExitCode: 1, Stdout: "staged\n"}},
		{command: BuildGitDiffCommand(cwd, GitFsmonitorDisabled, nil, GitUntrackedListArgs()...), output: WorkspaceCommandOutput{ExitCode: 0}},
	})

	diff, isRepo, err := ReadGitDiffWithRunner(context.Background(), runner, cwd)
	if err != nil || !isRepo {
		t.Fatalf("ReadGitDiffWithRunner = (%v, %q, %v)", isRepo, diff, err)
	}
	want := "\x1b[1mStaged\x1b[0m\nstaged\n\n\x1b[1mUnstaged and untracked\x1b[0m\nworking\n"
	if diff != want {
		t.Fatalf("diff = %q, want %q", diff, want)
	}
	runner.assertComplete()
}

// A partial clone may miss a HEAD blob that only the staged comparison needs, so
// that failure is reported beside the patches that are still available
// (Rust #65211).
func TestReadGitDiffWithRunnerWarnsWhenStagedComparisonFailsLikeRust(t *testing.T) {
	cwd := "/workspace"
	runner := newScriptedGitDiffRunner(t, []scriptedGitDiffResponse{
		{command: BuildGitProbeCommand(cwd, GitWorktreeProbeArgs()...), output: WorkspaceCommandOutput{ExitCode: 0, Stdout: "true\n"}},
		{command: BuildGitProbeCommand(cwd, "config", "--null", "--get", "core.fsmonitor"), output: WorkspaceCommandOutput{ExitCode: 1}},
		{command: BuildGitDiffCommand(cwd, GitFsmonitorDisabled, nil, "config", "--null", "--name-only", "--get-regexp", ExecutableFilterConfigPattern), output: WorkspaceCommandOutput{ExitCode: 1}},
		{command: BuildGitDiffCommand(cwd, GitFsmonitorDisabled, nil, GitDiffArgs()...), output: WorkspaceCommandOutput{ExitCode: 1, Stdout: "working\n"}},
		{command: BuildGitDiffCommand(cwd, GitFsmonitorDisabled, nil, GitStagedDiffArgs()...), output: WorkspaceCommandOutput{ExitCode: 128}},
		{command: BuildGitDiffCommand(cwd, GitFsmonitorDisabled, nil, GitUntrackedListArgs()...), output: WorkspaceCommandOutput{ExitCode: 0}},
	})

	diff, isRepo, err := ReadGitDiffWithRunner(context.Background(), runner, cwd)
	if err != nil || !isRepo {
		t.Fatalf("ReadGitDiffWithRunner = (%v, %q, %v)", isRepo, diff, err)
	}
	want := "Warning: incomplete diff. Staged changes are unavailable.\nworking\n"
	if diff != want {
		t.Fatalf("diff = %q, want %q", diff, want)
	}
	runner.assertComplete()
}

// Running `/diff` from a subdirectory still covers the whole worktree: Git runs
// from the discovered root with the repository pinned, and quoted untracked
// names are decoded before their patch is requested (Rust #65094).
func TestReadGitDiffWithRunnerUsesWorktreeRootLikeRust(t *testing.T) {
	cwd := "/workspace/sub"
	rootArgs := []string{"-C", "../", "--git-dir=/workspace/.git", "--work-tree=."}
	runner := newScriptedGitDiffRunner(t, []scriptedGitDiffResponse{
		{command: BuildGitProbeCommand(cwd, GitWorktreeProbeArgs()...), output: WorkspaceCommandOutput{ExitCode: 0, Stdout: "true\n../\n/workspace/.git\n"}},
		{command: BuildGitProbeCommandAt(rootArgs, cwd, "config", "--null", "--get", "core.fsmonitor"), output: WorkspaceCommandOutput{ExitCode: 1}},
		{command: BuildGitDiffCommandAt(rootArgs, cwd, GitFsmonitorDisabled, nil, "config", "--null", "--name-only", "--get-regexp", ExecutableFilterConfigPattern), output: WorkspaceCommandOutput{ExitCode: 1}},
		{command: BuildGitDiffCommandAt(rootArgs, cwd, GitFsmonitorDisabled, nil, GitDiffArgs()...), output: WorkspaceCommandOutput{ExitCode: 1, Stdout: "working\n"}},
		{command: BuildGitDiffCommandAt(rootArgs, cwd, GitFsmonitorDisabled, nil, GitStagedDiffArgs()...), output: WorkspaceCommandOutput{ExitCode: 0}},
		{command: BuildGitDiffCommandAt(rootArgs, cwd, GitFsmonitorDisabled, nil, GitUntrackedListArgs()...), output: WorkspaceCommandOutput{ExitCode: 0, Stdout: "\" caf\\303\\251.txt\"\n"}},
		{command: BuildGitDiffCommandAt(rootArgs, cwd, GitFsmonitorDisabled, nil, append(GitDiffArgs(), GitUntrackedDiffArgs(" café.txt")...)...), output: WorkspaceCommandOutput{ExitCode: 1, Stdout: "untracked\n"}},
	})

	diff, isRepo, err := ReadGitDiffWithRunner(context.Background(), runner, cwd)
	if err != nil || !isRepo {
		t.Fatalf("ReadGitDiffWithRunner = (%v, %q, %v)", isRepo, diff, err)
	}
	if want := "working\nuntracked\n"; diff != want {
		t.Fatalf("diff = %q, want %q", diff, want)
	}
	runner.assertComplete()
}

// TestGitWorktreeRootArgsMatchesRust covers the probe parse: no repository means
// no diff, a root-level directory needs no root flags, and a subdirectory must
// name the Git directory it was discovered through.
func TestGitWorktreeRootArgsMatchesRust(t *testing.T) {
	cwd := "/workspace"
	probe := func(stdout string, exitCode int) *scriptedGitDiffRunner {
		return newScriptedGitDiffRunner(t, []scriptedGitDiffResponse{
			{command: BuildGitProbeCommand(cwd, GitWorktreeProbeArgs()...), output: WorkspaceCommandOutput{ExitCode: exitCode, Stdout: stdout}},
		})
	}
	if args, inside, err := gitWorktreeRootArgs(context.Background(), probe("false\n", 0), cwd, ""); err != nil || inside || args != nil {
		t.Fatalf("outside a worktree = (%#v, %v, %v)", args, inside, err)
	}
	if args, inside, err := gitWorktreeRootArgs(context.Background(), probe("true\n\n/workspace/.git\n", 0), cwd, ""); err != nil || !inside || len(args) != 0 {
		t.Fatalf("worktree root = (%#v, %v, %v)", args, inside, err)
	}
	args, inside, err := gitWorktreeRootArgs(context.Background(), probe("true\nsub/\n/workspace/.git\n", 0), cwd, "")
	if err != nil || !inside {
		t.Fatalf("subdirectory = (%#v, %v, %v)", args, inside, err)
	}
	want := []string{"-C", "sub/", "--git-dir=/workspace/.git", "--work-tree=."}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("root args = %#v, want %#v", args, want)
	}
	if _, _, err := gitWorktreeRootArgs(context.Background(), probe("true\nsub/\n", 0), cwd, ""); err == nil {
		t.Fatal("a missing Git directory must fail the read")
	}
}

func TestReadGitDiffIncludesTrackedAndUntrackedWithRustNoIndexPath(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := initTUIDiffRepo(t)
	writeTUIDiffFile(t, dir, "tracked.txt", "old\nnew\n")
	writeTUIDiffFile(t, dir, "untracked.txt", "fresh\n")

	diff, isRepo, err := ReadGitDiff(dir)
	if err != nil {
		t.Fatalf("ReadGitDiff returned error: %v", err)
	}
	if !isRepo {
		t.Fatal("ReadGitDiff reported non-git repo")
	}
	cleanDiff := stripANSIGitDiffTest(diff)
	for _, want := range []string{"diff --git", "tracked.txt", "+new", "untracked.txt", "+fresh"} {
		if !strings.Contains(cleanDiff, want) {
			t.Fatalf("diff missing %q:\n%s", want, cleanDiff)
		}
	}
}

type scriptedGitDiffResponse struct {
	command WorkspaceCommand
	output  WorkspaceCommandOutput
	err     error
}

type scriptedGitDiffRunner struct {
	t         *testing.T
	responses []scriptedGitDiffResponse
	mu        sync.Mutex
	used      map[string]bool
}

func newScriptedGitDiffRunner(t *testing.T, responses []scriptedGitDiffResponse) *scriptedGitDiffRunner {
	t.Helper()
	return &scriptedGitDiffRunner{t: t, responses: responses, used: map[string]bool{}}
}

// RunWorkspaceCommand answers by argv rather than by call order: `/diff` runs
// the unstaged, staged, and untracked commands together (Rust #65211 joins
// them), so the order they reach the runner is not fixed.
func (r *scriptedGitDiffRunner) RunWorkspaceCommand(ctx context.Context, command WorkspaceCommand) (WorkspaceCommandOutput, error) {
	r.t.Helper()
	_ = ctx
	r.mu.Lock()
	defer r.mu.Unlock()
	key := strings.Join(command.Argv, " ")
	for index := range r.responses {
		response := r.responses[index]
		if strings.Join(response.command.Argv, " ") != key || r.used[key] {
			continue
		}
		r.used[key] = true
		if !reflect.DeepEqual(command, response.command) {
			r.t.Fatalf("command %s = %#v, want %#v", key, command, response.command)
		}
		return response.output, response.err
	}
	r.t.Fatalf("unexpected command: %s", key)
	return WorkspaceCommandOutput{}, nil
}

func (r *scriptedGitDiffRunner) assertComplete() {
	r.t.Helper()
	for _, response := range r.responses {
		key := strings.Join(response.command.Argv, " ")
		if !r.used[key] {
			r.t.Fatalf("unused response: %s", key)
		}
	}
}

func initTUIDiffRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runTUIDiffGit(t, dir, "init")
	runTUIDiffGit(t, dir, "config", "user.email", "codex@example.test")
	runTUIDiffGit(t, dir, "config", "user.name", "Codex Test")
	writeTUIDiffFile(t, dir, "tracked.txt", "old\n")
	runTUIDiffGit(t, dir, "add", "tracked.txt")
	runTUIDiffGit(t, dir, "commit", "-m", "initial")
	return dir
}

func writeTUIDiffFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll returned error: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
}

func runTUIDiffGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, string(output))
	}
}

func stripANSIGitDiffTest(value string) string {
	return regexp.MustCompile(`\x1b\[[0-9;]*m`).ReplaceAllString(value, "")
}

// untrackedDiffRunnerOptions configures the fake runner used by the untracked
// diff collection tests below.
type untrackedDiffRunnerOptions struct {
	files []string
	// gated makes every per-file diff wait for release() so the peak number of
	// in-flight diffs is observable without guessing at timings.
	gated  bool
	target int
	// skew makes later files finish first, so an implementation that appended
	// patches in completion order would emit a reversed order.
	skew time.Duration
	// failExit marks files whose git diff fails with a status outside 0/1.
	failExit map[string]bool
	// failSpawn marks files whose git diff cannot be spawned at all.
	failSpawn map[string]bool
	// missing marks files that vanish between the listing and their diff: git
	// exits 1 with no output and an error on stderr (Rust #64616).
	missing map[string]bool
	// stderr attaches git's diagnostics to a per-file diff, which still emits
	// its patch when the file is readable.
	stderr map[string]string
	// trackedExit / untrackedListExit override the tracked diff and ls-files
	// statuses, which keep their original failure semantics.
	trackedExit       int
	untrackedListExit int
	// stagedExit / stagedStdout shape the staged comparison, which is empty by
	// default so the tests only see the working-tree sections they ask for.
	stagedExit   int
	stagedStdout string
}

type untrackedDiffRunner struct {
	mu          sync.Mutex
	inFlight    int
	peak        int
	options     untrackedDiffRunnerOptions
	filled      chan struct{}
	fillOnce    sync.Once
	release     chan struct{}
	releaseOnce sync.Once
	// overflow records that more than MaxConcurrentUntrackedDiffs per-file
	// diffs were ever in flight at the same time; overCap is closed on the
	// first such observation so a test can fail deterministically instead of
	// sampling a timing window.
	overflow    bool
	overCap     chan struct{}
	overCapOnce sync.Once
}

func newUntrackedDiffRunner(options untrackedDiffRunnerOptions) *untrackedDiffRunner {
	if options.trackedExit == 0 {
		// 1 is "success with a diff" for git diff.
		options.trackedExit = 1
	}
	return &untrackedDiffRunner{
		options: options,
		filled:  make(chan struct{}),
		release: make(chan struct{}),
		overCap: make(chan struct{}),
	}
}

func (r *untrackedDiffRunner) releaseAll() {
	r.releaseOnce.Do(func() { close(r.release) })
}

func (r *untrackedDiffRunner) peakInFlight() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.peak
}

// capViolated reports whether any observation saw more than
// MaxConcurrentUntrackedDiffs per-file diffs in flight at once.
func (r *untrackedDiffRunner) capViolated() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.overflow
}

func (r *untrackedDiffRunner) RunWorkspaceCommand(_ context.Context, command WorkspaceCommand) (WorkspaceCommandOutput, error) {
	subcommand, args := gitDiffTestSubcommand(command.Argv)
	joined := strings.Join(command.Argv, " ")
	switch {
	case subcommand == "rev-parse":
		return WorkspaceCommandOutput{ExitCode: 0, Stdout: "true\n"}, nil
	case subcommand == "config":
		// No fsmonitor and no diff-filter overrides.
		return WorkspaceCommandOutput{ExitCode: 1}, nil
	case subcommand == "ls-files":
		return WorkspaceCommandOutput{
			ExitCode: r.options.untrackedListExit,
			Stdout:   strings.Join(append(append([]string{}, r.options.files...), ""), "\n"),
		}, nil
	case strings.Contains(joined, "--cached"):
		// The staged comparison is empty unless a test asks for it.
		return WorkspaceCommandOutput{ExitCode: r.options.stagedExit, Stdout: r.options.stagedStdout}, nil
	case strings.Contains(joined, "--no-index"):
		file := args[len(args)-1]
		r.mu.Lock()
		r.inFlight++
		if r.inFlight > r.peak {
			r.peak = r.inFlight
		}
		if r.options.target > 0 && r.inFlight >= r.options.target {
			r.fillOnce.Do(func() { close(r.filled) })
		}
		if r.inFlight > MaxConcurrentUntrackedDiffs {
			r.overflow = true
			r.overCapOnce.Do(func() { close(r.overCap) })
		}
		r.mu.Unlock()

		if r.options.gated {
			<-r.release
		}
		if r.options.skew > 0 {
			index := len(r.options.files)
			for i, name := range r.options.files {
				if name == file {
					index = i
				}
			}
			time.Sleep(time.Duration(len(r.options.files)-index) * r.options.skew)
		}

		r.mu.Lock()
		r.inFlight--
		r.mu.Unlock()

		if r.options.failSpawn[file] {
			return WorkspaceCommandOutput{}, fmt.Errorf("git %s failed to spawn", file)
		}
		if r.options.failExit[file] {
			return WorkspaceCommandOutput{ExitCode: 2, Stdout: "failed-output\n"}, nil
		}
		if r.options.missing[file] {
			return WorkspaceCommandOutput{ExitCode: 1, Stderr: r.options.stderr[file]}, nil
		}
		return WorkspaceCommandOutput{ExitCode: 1, Stdout: file + "\n", Stderr: r.options.stderr[file]}, nil
	default:
		return WorkspaceCommandOutput{ExitCode: r.options.trackedExit, Stdout: "tracked\n"}, nil
	}
}

func gitDiffTestSubcommand(argv []string) (string, []string) {
	rest := argv
	for len(rest) > 0 {
		if rest[0] == "git" {
			rest = rest[1:]
			continue
		}
		if rest[0] == "-c" && len(rest) > 2 {
			rest = rest[2:]
			continue
		}
		return rest[0], rest
	}
	return "", nil
}

func untrackedDiffTestFiles(count int) []string {
	files := make([]string, 0, count)
	for index := 0; index < count; index++ {
		files = append(files, fmt.Sprintf("file-%02d.txt", index))
	}
	return files
}

func expectedUntrackedDiff(files []string, skipped map[string]bool) string {
	var builder strings.Builder
	builder.WriteString("tracked\n")
	for _, file := range files {
		if skipped[file] {
			continue
		}
		builder.WriteString(file + "\n")
	}
	return builder.String()
}

// Rust bounds one collection to MAX_CONCURRENT_UNTRACKED_DIFFS = 8
// (git-utils/src/info.rs:43, buffered at info.rs:761): twelve untracked files
// must never put more than eight diffs in flight at once.
func TestReadGitDiffBoundsUntrackedDiffConcurrencyLikeRust(t *testing.T) {
	files := untrackedDiffTestFiles(12)
	runner := newUntrackedDiffRunner(untrackedDiffRunnerOptions{
		files:  files,
		gated:  true,
		target: MaxConcurrentUntrackedDiffs,
	})

	type result struct {
		diff   string
		isRepo bool
		err    error
	}
	done := make(chan result, 1)
	go func() {
		diff, isRepo, err := ReadGitDiffWithRunner(context.Background(), runner, "")
		done <- result{diff: diff, isRepo: isRepo, err: err}
	}()

	select {
	case <-runner.filled:
	case <-time.After(10 * time.Second):
		runner.releaseAll()
		got := <-done
		t.Fatalf("untracked diffs never reached %d in flight (peak %d, err %v)", MaxConcurrentUntrackedDiffs, runner.peakInFlight(), got.err)
	}
	// Every in-flight diff is parked inside the runner, so a bounded collector
	// can never start a ninth one. Waiting for that violation is an event wait
	// rather than a timing assertion: with the semaphore in place it cannot
	// fire no matter how slowly the machine runs.
	select {
	case <-runner.overCap:
		runner.releaseAll()
		<-done
		t.Fatalf("peak in-flight untracked diffs = %d, want at most %d", runner.peakInFlight(), MaxConcurrentUntrackedDiffs)
	case <-time.After(3 * time.Second):
	}
	if peak := runner.peakInFlight(); peak > MaxConcurrentUntrackedDiffs {
		runner.releaseAll()
		<-done
		t.Fatalf("peak in-flight untracked diffs = %d, want at most %d", peak, MaxConcurrentUntrackedDiffs)
	}
	runner.releaseAll()
	got := <-done
	if got.err != nil || !got.isRepo {
		t.Fatalf("ReadGitDiffWithRunner = (%v, %q, %v)", got.isRepo, got.diff, got.err)
	}
	// Twelve files with eight slots must fill every slot exactly once.
	if peak := runner.peakInFlight(); peak != MaxConcurrentUntrackedDiffs {
		t.Fatalf("peak in-flight untracked diffs = %d, want exactly %d", peak, MaxConcurrentUntrackedDiffs)
	}
	if want := expectedUntrackedDiff(files, nil); got.diff != want {
		t.Fatalf("diff = %q, want %q", got.diff, want)
	}
}

// The patches follow the ls-files order even though the diffs finish out of
// order (later files finish first here), matching Rust's buffered append.
func TestReadGitDiffPreservesUntrackedDiffOrderLikeRust(t *testing.T) {
	files := untrackedDiffTestFiles(12)
	runner := newUntrackedDiffRunner(untrackedDiffRunnerOptions{
		files: files,
		skew:  3 * time.Millisecond,
	})
	diff, isRepo, err := ReadGitDiffWithRunner(context.Background(), runner, "")
	if err != nil || !isRepo {
		t.Fatalf("ReadGitDiffWithRunner = (%v, %q, %v)", isRepo, diff, err)
	}
	if want := expectedUntrackedDiff(files, nil); diff != want {
		t.Fatalf("diff = %q, want %q", diff, want)
	}
	if peak := runner.peakInFlight(); peak > MaxConcurrentUntrackedDiffs {
		t.Fatalf("peak in-flight untracked diffs = %d, want at most %d", peak, MaxConcurrentUntrackedDiffs)
	}
	if runner.capViolated() {
		t.Fatal("untracked diffs ran over the concurrency bound")
	}
}

// Rust's `/diff` loop awaits every per-file diff with `?`
// (codex-rs/tui/src/get_git_diff.rs), so a status outside 0/1 or a diff that
// cannot be spawned fails the whole read instead of dropping that patch. The
// first failing file in `ls-files` order is the one Rust reaches first.
func TestReadGitDiffFailsOnUntrackedDiffErrorLikeRust(t *testing.T) {
	files := untrackedDiffTestFiles(12)
	runner := newUntrackedDiffRunner(untrackedDiffRunnerOptions{
		files:    files,
		failExit: map[string]bool{"file-04.txt": true, "file-08.txt": true},
	})
	_, isRepo, err := ReadGitDiffWithRunner(context.Background(), runner, "")
	if err == nil || !isRepo {
		t.Fatalf("untracked diff failure = (%v, %v), want an error", isRepo, err)
	}
	if !strings.Contains(err.Error(), "file-04.txt") || !strings.Contains(err.Error(), "status 2") {
		t.Fatalf("untracked diff failure = %v, want the file-04 status 2 failure", err)
	}

	spawn := newUntrackedDiffRunner(untrackedDiffRunnerOptions{
		files:     []string{"a.txt", "b.txt"},
		failSpawn: map[string]bool{"b.txt": true},
	})
	_, isRepo, err = ReadGitDiffWithRunner(context.Background(), spawn, "")
	if err == nil || !isRepo {
		t.Fatalf("untracked spawn failure = (%v, %v), want an error", isRepo, err)
	}
	if !strings.Contains(err.Error(), "b.txt") {
		t.Fatalf("untracked spawn failure = %v, want the b.txt failure", err)
	}
}

// A file that vanishes between the listing and its diff is reported, and the
// patches that could still be produced stay visible. A line-ending warning
// alongside a real patch is not an incomplete diff (Rust #64616).
func TestReadGitDiffWarnsOnUncomparableUntrackedFileLikeRust(t *testing.T) {
	runner := newUntrackedDiffRunner(untrackedDiffRunnerOptions{
		files:   []string{"gone.txt", "new.txt"},
		missing: map[string]bool{"gone.txt": true},
		stderr: map[string]string{
			"gone.txt": "error: Could not access 'gone.txt'\n",
			"new.txt":  "warning: LF will be replaced by CRLF\n",
		},
	})
	diff, isRepo, err := ReadGitDiffWithRunner(context.Background(), runner, "")
	if err != nil || !isRepo {
		t.Fatalf("ReadGitDiffWithRunner = (%v, %q, %v)", isRepo, diff, err)
	}
	want := "Warning: incomplete diff. Could not compare \"gone.txt\".\ntracked\nnew.txt\n"
	if diff != want {
		t.Fatalf("diff = %q, want %q", diff, want)
	}
}

// The tracked diff and the ls-files listing keep Rust's failure semantics: a
// status outside 0/1 still fails the whole read.
func TestReadGitDiffKeepsTrackedAndUntrackedListFailureSemantics(t *testing.T) {
	trackedFailure := newUntrackedDiffRunner(untrackedDiffRunnerOptions{
		files:       []string{"new.txt"},
		trackedExit: 2,
	})
	if _, isRepo, err := ReadGitDiffWithRunner(context.Background(), trackedFailure, ""); err == nil || !isRepo {
		t.Fatalf("tracked diff failure = (%v, %v), want an error", isRepo, err)
	}

	listFailure := newUntrackedDiffRunner(untrackedDiffRunnerOptions{
		files:             []string{"new.txt"},
		untrackedListExit: 1,
	})
	if _, isRepo, err := ReadGitDiffWithRunner(context.Background(), listFailure, ""); err == nil || !isRepo {
		t.Fatalf("ls-files failure = (%v, %v), want an error", isRepo, err)
	}
}
