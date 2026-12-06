package tui

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"codex_go/envutil"
)

// Rust parity: codex-rs/tui/src/get_git_diff.rs.

const (
	GitDiffCommandTimeout         = 30 * time.Second
	ExecutableFilterConfigPattern = `^filter\..*\.(clean|process)$`
	// MaxConcurrentUntrackedDiffs bounds how many untracked-file diffs one
	// collection runs at once. Rust: codex-rs/git-utils/src/info.rs:43
	// (`MAX_CONCURRENT_UNTRACKED_DIFFS`), used by the buffered stream at
	// info.rs:761.
	MaxConcurrentUntrackedDiffs = 8
)

type GitDiffRequest struct {
	CWD     string
	Staged  bool
	Context int
}

type GitFsmonitorOverride int

const (
	GitFsmonitorDisabled GitFsmonitorOverride = iota
	GitFsmonitorBuiltIn
)

func (o GitFsmonitorOverride) GitConfigArg() string {
	switch o {
	case GitFsmonitorBuiltIn:
		return "core.fsmonitor=true"
	default:
		return "core.fsmonitor=false"
	}
}

type GitConfigOverride struct {
	Key   string
	Value string
}

type GitCommandResult struct {
	Stdout   string
	ExitCode int
}

type LocalWorkspaceCommandRunner struct{}

func (LocalWorkspaceCommandRunner) RunWorkspaceCommand(ctx context.Context, command WorkspaceCommand) (WorkspaceCommandOutput, error) {
	if err := command.Validate(); err != nil {
		return WorkspaceCommandOutput{}, err
	}
	timeout := command.Timeout
	if timeout <= 0 {
		timeout = DefaultWorkspaceCommandTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, command.Argv[0], command.Argv[1:]...)
	cmd.Dir = strings.TrimSpace(command.CWD)
	cmd.Env = workspaceCommandEnv(os.Environ(), command.Env)
	// Rust #48483: workspace commands are piped, so they must not allocate a
	// console window when the TUI itself has no console.
	envutil.SuppressConsoleWindow(cmd)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if runCtx.Err() != nil {
		return WorkspaceCommandOutput{}, runCtx.Err()
	}
	output := WorkspaceCommandOutput{
		ExitCode: exitCodeFromError(err),
		Stdout:   commandOutputString(stdout.Bytes(), command),
		Stderr:   commandOutputString(stderr.Bytes(), command),
	}
	if err != nil {
		if _, ok := err.(*exec.ExitError); ok {
			return output, nil
		}
		return output, err
	}
	return output, nil
}

func DisableHooksConfig() string {
	if runtime.GOOS == "windows" {
		return "core.hooksPath=NUL"
	}
	return "core.hooksPath=/dev/null"
}

func GitNullDevice() string {
	if runtime.GOOS == "windows" {
		return "NUL"
	}
	return "/dev/null"
}

func BuildGitDiffCommand(cwd string, fsmonitor GitFsmonitorOverride, configOverrides []GitConfigOverride, args ...string) WorkspaceCommand {
	return BuildGitDiffCommandAt(nil, cwd, fsmonitor, configOverrides, args...)
}

// BuildGitDiffCommandAt is BuildGitDiffCommand for a run that already resolved
// the worktree root. The root flags follow `git` so the session directory stays
// the command cwd for permission resolution (Rust #65094 DiffCommands::command).
func BuildGitDiffCommandAt(rootArgs []string, cwd string, fsmonitor GitFsmonitorOverride, configOverrides []GitConfigOverride, args ...string) WorkspaceCommand {
	argv := append([]string{"git"}, rootArgs...)
	argv = append(argv, "-c", fsmonitor.GitConfigArg(), "-c", DisableHooksConfig())
	argv = append(argv, args...)
	command := keepGitDiffLocal(NewWorkspaceCommand(cwd, argv...).
		WithTimeout(GitDiffCommandTimeout).
		WithDisabledOutputCap())
	if len(configOverrides) > 0 {
		command = command.WithEnv("GIT_CONFIG_COUNT", fmt.Sprintf("%d", len(configOverrides)))
		for index, override := range configOverrides {
			command = command.
				WithEnv(fmt.Sprintf("GIT_CONFIG_KEY_%d", index), override.Key).
				WithEnv(fmt.Sprintf("GIT_CONFIG_VALUE_%d", index), override.Value)
		}
	}
	return command
}

func BuildGitProbeCommand(cwd string, args ...string) WorkspaceCommand {
	return BuildGitProbeCommandAt(nil, cwd, args...)
}

func BuildGitProbeCommandAt(rootArgs []string, cwd string, args ...string) WorkspaceCommand {
	argv := append([]string{"git"}, rootArgs...)
	argv = append(argv, args...)
	return keepGitDiffLocal(NewWorkspaceCommand(cwd, argv...))
}

// keepGitDiffLocal keeps `/diff` informational regardless of the session's
// network permissions: deny every transport for older Git versions that ignore
// GIT_NO_LAZY_FETCH, and never fetch a missing blob (Rust #65211).
func keepGitDiffLocal(command WorkspaceCommand) WorkspaceCommand {
	command = command.WithEnv("GIT_NO_LAZY_FETCH", "1")
	return command.WithEnv("GIT_ALLOW_PROTOCOL", "")
}

func ReadGitDiff(cwd string) (string, bool, error) {
	return ReadGitDiffWithRunner(context.Background(), LocalWorkspaceCommandRunner{}, cwd)
}

func ReadGitDiffWithRunner(ctx context.Context, runner WorkspaceCommandRunner, cwd string) (string, bool, error) {
	return ReadGitDiffWithProfile(ctx, runner, cwd, "")
}

// WorkspacePermissionProfileProber reports whether a named permission profile
// can be resolved for a working directory (Rust #63400
// WorkspaceCommandExecutor::has_permission_profile). App-server-backed runners
// implement it through `permissionProfile/list`.
type WorkspacePermissionProfileProber interface {
	HasPermissionProfile(ctx context.Context, cwd string, profileID string) (bool, error)
}

// ReadGitDiffWithProfile runs `/diff` Git commands under a session permission
// profile when the runner can still resolve it. A reattached client inherits
// the profile id but not the flags that defined it, so a custom id is probed
// once and the whole run falls back to the server defaults when it is gone
// (Rust #63400 get_git_diff).
func ReadGitDiffWithProfile(ctx context.Context, runner WorkspaceCommandRunner, cwd string, permissionProfile string) (string, bool, error) {
	if runner == nil {
		runner = LocalWorkspaceCommandRunner{}
	}
	cwd = strings.TrimSpace(cwd)
	profile, err := resolveDiffPermissionProfile(ctx, runner, cwd, permissionProfile)
	if err != nil {
		return "", false, err
	}
	runner = workspacePermissionProfiledRunner{runner: runner, profile: profile}
	rootArgs, inside, err := gitWorktreeRootArgs(ctx, runner, cwd, profile)
	if err != nil {
		return "", false, err
	}
	if !inside {
		return "", false, nil
	}

	fsmonitor := detectGitFsmonitorOverrideWithRootArgs(ctx, runner, cwd, rootArgs)
	overrides, err := diffFilterConfigOverridesForGit(ctx, runner, cwd, rootArgs, fsmonitor)
	if err != nil {
		return "", true, err
	}

	// Both comparisons are needed even when the working tree matches the last
	// commit, so `/diff` runs the unstaged comparison, the staged comparison,
	// and the untracked listing together (Rust #65211).
	type capture struct {
		stdout string
		err    error
	}
	var unstaged, staged, untracked capture
	var waitGroup sync.WaitGroup
	waitGroup.Add(3)
	go func() {
		defer waitGroup.Done()
		unstaged.stdout, unstaged.err = runGitCaptureDiff(ctx, runner, cwd, rootArgs, fsmonitor, overrides, nil)
	}()
	go func() {
		defer waitGroup.Done()
		staged.stdout, staged.err = runGitCaptureDiff(ctx, runner, cwd, rootArgs, fsmonitor, overrides, []string{"--cached"})
	}()
	go func() {
		defer waitGroup.Done()
		untracked.stdout, untracked.err = runGitCaptureStdout(ctx, runner, cwd, rootArgs, fsmonitor, nil, GitUntrackedListArgs())
	}()
	waitGroup.Wait()
	if unstaged.err != nil {
		return "", true, unstaged.err
	}
	if untracked.err != nil {
		return "", true, untracked.err
	}

	warnings := ""
	stagedDiff := staged.stdout
	if staged.err != nil {
		// A partial clone may lack a HEAD blob needed only for the staged comparison.
		warnings += "Warning: incomplete diff. Staged changes are unavailable.\n"
		stagedDiff = ""
	}
	// The workspace runner decodes stdout as text, so the listing stays ASCII and
	// each pathname is decoded on its own (Rust #65094).
	untrackedFiles, decodeWarnings := ParseUntrackedGitFiles(untracked.stdout)
	warnings += strings.Join(decodeWarnings, "")
	untrackedDiffs, diffWarnings, err := collectUntrackedGitDiffs(ctx, runner, cwd, rootArgs, fsmonitor, overrides, untrackedFiles)
	if err != nil {
		return "", true, err
	}
	// A file that vanished between the listing and its diff leaves the report
	// incomplete, so the warning leads the diff the user sees (Rust #64616).
	warnings += strings.Join(diffWarnings, "")
	return warnings + FormatGitDiff(stagedDiff, ComposeGitDiff(unstaged.stdout, untrackedDiffs)), true, nil
}

// FormatGitDiff renders `/diff`: the staged patch under its own header, then the
// working-tree and untracked patches when there are any (Rust #65211).
func FormatGitDiff(staged string, workingTree string) string {
	if staged == "" {
		return workingTree
	}
	diff := "\x1b[1mStaged\x1b[0m\n" + staged
	if workingTree != "" {
		diff += "\n\x1b[1mUnstaged and untracked\x1b[0m\n" + workingTree
	}
	return diff
}

// collectUntrackedGitDiffs runs the per-file untracked diffs with at most
// MaxConcurrentUntrackedDiffs in flight and returns the patches in the order of
// files. The bound only limits live git processes; patches and failures still
// read as Rust's sequential loop in codex-rs/tui/src/get_git_diff.rs, where a
// per-file diff that cannot be spawned or that reports a status outside 0/1
// fails the whole read. The first failing entry in file order wins, which is
// the entry Rust reaches first.
func collectUntrackedGitDiffs(ctx context.Context, runner WorkspaceCommandRunner, cwd string, rootArgs []string, fsmonitor GitFsmonitorOverride, overrides []GitConfigOverride, files []string) ([]string, []string, error) {
	if len(files) == 0 {
		return nil, nil, nil
	}
	diffs := make([]string, len(files))
	warnings := make([]string, len(files))
	failures := make([]error, len(files))
	semaphore := make(chan struct{}, MaxConcurrentUntrackedDiffs)
	var waitGroup sync.WaitGroup
	for index, file := range files {
		// Take the slot before spawning so at most MaxConcurrentUntrackedDiffs
		// git processes are alive for this collection.
		semaphore <- struct{}{}
		waitGroup.Add(1)
		go func(index int, file string) {
			defer waitGroup.Done()
			defer func() { <-semaphore }()
			args := append(GitDiffArgs(), GitUntrackedDiffArgs(file)...)
			output, err := runGitCommandAt(ctx, runner, cwd, rootArgs, fsmonitor, overrides, args)
			if err != nil {
				failures[index] = err
				return
			}
			diff, err := GitCaptureDiff(args, GitCommandResult{Stdout: output.Stdout, ExitCode: output.ExitCode})
			if err != nil {
				failures[index] = err
				return
			}
			// An input can disappear between ls-files and diff; keep the other
			// patches visible and report the gap (Rust #64616).
			if output.ExitCode == 1 && output.Stdout == "" && output.Stderr != "" {
				warnings[index] = fmt.Sprintf("Warning: incomplete diff. Could not compare %q.\n", file)
			}
			// Index addressing keeps the patches in input order even though the
			// diffs finish out of order.
			diffs[index] = diff
		}(index, file)
	}
	waitGroup.Wait()
	for _, failure := range failures {
		if failure != nil {
			return nil, nil, failure
		}
	}
	orderedWarnings := make([]string, 0, len(warnings))
	for _, warning := range warnings {
		if warning != "" {
			orderedWarnings = append(orderedWarnings, warning)
		}
	}
	return diffs, orderedWarnings, nil
}

func DetectGitFsmonitorOverride(ctx context.Context, runner WorkspaceCommandRunner, cwd string) GitFsmonitorOverride {
	return detectGitFsmonitorOverrideWithRootArgs(ctx, runner, cwd, nil)
}

func detectGitFsmonitorOverrideWithRootArgs(ctx context.Context, runner WorkspaceCommandRunner, cwd string, rootArgs []string) GitFsmonitorOverride {
	configBytes, ok := runGitProbeAt(ctx, runner, cwd, rootArgs, "config", "--null", "--get", "core.fsmonitor")
	if !ok || !bytes.HasSuffix(configBytes, []byte{0}) {
		return GitFsmonitorDisabled
	}
	configBytes = bytes.TrimSuffix(configBytes, []byte{0})
	if bytes.Contains(configBytes, []byte{0}) {
		return GitFsmonitorDisabled
	}
	config := string(configBytes)
	configured := false
	switch {
	case strings.EqualFold(config, "true"), strings.EqualFold(config, "yes"), strings.EqualFold(config, "on"):
		configured = true
	case strings.EqualFold(config, "false"), strings.EqualFold(config, "no"), strings.EqualFold(config, "off"):
		configured = false
	default:
		typed, ok := runGitProbeAt(ctx, runner, cwd, rootArgs, "config", "--null", "--type=bool", "--fixed-value", "--get", "core.fsmonitor", config)
		configured = ok && bytes.Equal(typed, []byte("true\x00"))
	}
	if !configured {
		return GitFsmonitorDisabled
	}
	buildOptions, ok := runGitProbeAt(ctx, runner, cwd, rootArgs, "version", "--build-options")
	if !ok {
		return GitFsmonitorDisabled
	}
	for _, line := range bytes.Split(buildOptions, []byte{'\n'}) {
		if string(bytes.TrimSpace(line)) == "feature: fsmonitor--daemon" {
			return GitFsmonitorBuiltIn
		}
	}
	return GitFsmonitorDisabled
}

// GitDiffArgs are the flags every `/diff` comparison shares (Rust DIFF_ARGS).
func GitDiffArgs() []string {
	return []string{
		"diff",
		"--no-textconv",
		"--no-ext-diff",
		"--submodule=short",
		"--ignore-submodules=dirty",
		"--color",
	}
}

func GitTrackedDiffArgs() []string {
	return GitDiffArgs()
}

// GitStagedDiffArgs compares the index with HEAD, which `/diff` shows on its own
// because staged patches are absent from the working-tree comparison
// (Rust #65211).
func GitStagedDiffArgs() []string {
	return append(GitDiffArgs(), "--cached")
}

// GitWorktreeProbeArgs reports whether the directory is inside a worktree, the
// relative path back to the session directory, and the absolute Git directory
// (Rust #65094 WORKTREE_PROBE).
func GitWorktreeProbeArgs() []string {
	return []string{"rev-parse", "--is-inside-work-tree", "--show-cdup", "--absolute-git-dir"}
}

// gitWorktreeRootArgs discovers the worktree root and the flags that pin it, so
// `/diff` sees the whole worktree even when Git runs from a subdirectory. It
// reports inside=false outside a repository (Rust #65094 worktree_root_args).
func gitWorktreeRootArgs(ctx context.Context, runner WorkspaceCommandRunner, cwd string, permissionProfile string) ([]string, bool, error) {
	output, err := runner.RunWorkspaceCommand(ctx, BuildGitProbeCommandAt(nil, cwd, GitWorktreeProbeArgs()...))
	if err != nil {
		return nil, false, err
	}
	// Exit 128 also covers inaccessible worktree metadata. Recognize the
	// ordinary discovery miss and keep other diagnostics visible (Rust #63400).
	if permissionProfile != "" && !output.Success() {
		stderr := strings.TrimRight(strings.ReplaceAll(output.Stderr, "\r\n", "\n"), "\n")
		if !(output.ExitCode == 128 && stderr == "fatal: not a git repository (or any of the parent directories): .git") {
			return nil, false, fmt.Errorf("git rev-parse failed under the session permission profile (exit %d).\n%s", output.ExitCode, stderr)
		}
	}
	fields := strings.SplitN(output.Stdout, "\n", 3)
	if !output.Success() || len(fields) == 0 || fields[0] != "true" {
		return nil, false, nil
	}
	if len(fields) < 2 {
		return nil, false, fmt.Errorf("git rev-parse did not return the worktree root")
	}
	cdup := fields[1]
	if cdup == "" {
		return nil, true, nil
	}
	gitDir := ""
	if len(fields) == 3 {
		gitDir = strings.TrimSuffix(fields[2], "\n")
	}
	if gitDir == "" {
		return nil, false, fmt.Errorf("git rev-parse did not return the Git directory")
	}
	return []string{"-C", cdup, "--git-dir=" + gitDir, "--work-tree=."}, true, nil
}

// resolveDiffPermissionProfile decides whether the asked-for profile survives
// into this run. Built-in `:` ids and an unset profile are used as-is; a named
// id the runner cannot resolve falls back to the server defaults.
func resolveDiffPermissionProfile(ctx context.Context, runner WorkspaceCommandRunner, cwd string, permissionProfile string) (string, error) {
	profile := strings.TrimSpace(permissionProfile)
	if profile == "" || strings.HasPrefix(profile, ":") {
		return profile, nil
	}
	prober, ok := runner.(WorkspacePermissionProfileProber)
	if !ok {
		return profile, nil
	}
	exists, err := prober.HasPermissionProfile(ctx, cwd, profile)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", nil
	}
	return profile, nil
}

// workspacePermissionProfiledRunner attaches the session profile to every Git
// command. Keeping the diff local is not a profile concern: every `/diff`
// command denies transports and lazy fetches (Rust #65211).
type workspacePermissionProfiledRunner struct {
	runner  WorkspaceCommandRunner
	profile string
}

func (r workspacePermissionProfiledRunner) RunWorkspaceCommand(ctx context.Context, command WorkspaceCommand) (WorkspaceCommandOutput, error) {
	if r.profile != "" {
		command.PermissionProfile = r.profile
	}
	return r.runner.RunWorkspaceCommand(ctx, command)
}

func diffFilterConfigOverridesForGit(ctx context.Context, runner WorkspaceCommandRunner, cwd string, rootArgs []string, fsmonitor GitFsmonitorOverride) ([]GitConfigOverride, error) {
	args := []string{"config", "--null", "--name-only", "--get-regexp", ExecutableFilterConfigPattern}
	output, err := runGitCommandAt(ctx, runner, cwd, rootArgs, fsmonitor, nil, args)
	if err != nil {
		return nil, err
	}
	if output.ExitCode != 0 && output.ExitCode != 1 {
		return nil, fmt.Errorf("git %s failed with status %d", quoteArgs(args), output.ExitCode)
	}
	return DiffFilterConfigOverrides(output.Stdout), nil
}

func runGitCaptureStdout(ctx context.Context, runner WorkspaceCommandRunner, cwd string, rootArgs []string, fsmonitor GitFsmonitorOverride, configOverrides []GitConfigOverride, args []string) (string, error) {
	output, err := runGitCommandAt(ctx, runner, cwd, rootArgs, fsmonitor, configOverrides, args)
	if err != nil {
		return "", err
	}
	return GitCaptureStdout(args, GitCommandResult{Stdout: output.Stdout, ExitCode: output.ExitCode})
}

// runGitCaptureDiff runs one `/diff` comparison. The shared DIFF_ARGS come from
// GitDiffArgs so staged, unstaged, and untracked patches agree (Rust #65211).
func runGitCaptureDiff(ctx context.Context, runner WorkspaceCommandRunner, cwd string, rootArgs []string, fsmonitor GitFsmonitorOverride, configOverrides []GitConfigOverride, args []string) (string, error) {
	fullArgs := append(GitDiffArgs(), args...)
	output, err := runGitCommandAt(ctx, runner, cwd, rootArgs, fsmonitor, configOverrides, fullArgs)
	if err != nil {
		return "", err
	}
	return GitCaptureDiff(fullArgs, GitCommandResult{Stdout: output.Stdout, ExitCode: output.ExitCode})
}

func runGitCommandAt(ctx context.Context, runner WorkspaceCommandRunner, cwd string, rootArgs []string, fsmonitor GitFsmonitorOverride, configOverrides []GitConfigOverride, args []string) (WorkspaceCommandOutput, error) {
	return runner.RunWorkspaceCommand(ctx, BuildGitDiffCommandAt(rootArgs, cwd, fsmonitor, configOverrides, args...))
}

func runGitProbeAt(ctx context.Context, runner WorkspaceCommandRunner, cwd string, rootArgs []string, args ...string) ([]byte, bool) {
	output, err := runner.RunWorkspaceCommand(ctx, BuildGitProbeCommandAt(rootArgs, cwd, args...))
	if err != nil || !output.Success() {
		return nil, false
	}
	return []byte(output.Stdout), true
}

// GitUntrackedListArgs lists untracked files with Git's quoting on, so every
// pathname stays ASCII until DecodeGitPath can decode it losslessly
// (Rust #65094 UNTRACKED_LIST).
func GitUntrackedListArgs() []string {
	return []string{"-c", "core.quotePath=true", "ls-files", "--others", "--exclude-standard"}
}

// GitUntrackedDiffArgs compares one untracked file with the null device. The
// shared DIFF_ARGS are prefixed by runGitCaptureDiff (Rust #65211).
func GitUntrackedDiffArgs(file string) []string {
	return []string{
		"--no-index",
		"--",
		// Git recognizes /dev/null even on Windows, and the workspace may be
		// remote, so never substitute the platform null device here.
		"/dev/null",
		file,
	}
}

func DiffFilterConfigOverrides(configStdout string) []GitConfigOverride {
	drivers := map[string]bool{}
	for _, key := range strings.Split(configStdout, "\x00") {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if driver, ok := strings.CutSuffix(key, ".clean"); ok {
			drivers[driver] = true
			continue
		}
		if driver, ok := strings.CutSuffix(key, ".process"); ok {
			drivers[driver] = true
		}
	}

	names := make([]string, 0, len(drivers))
	for driver := range drivers {
		names = append(names, driver)
	}
	sort.Strings(names)

	overrides := make([]GitConfigOverride, 0, len(names)*3)
	for _, driver := range names {
		overrides = append(overrides,
			GitConfigOverride{Key: driver + ".clean"},
			GitConfigOverride{Key: driver + ".process"},
			GitConfigOverride{Key: driver + ".required", Value: "false"},
		)
	}
	return overrides
}

func GitCaptureStdout(args []string, result GitCommandResult) (string, error) {
	if result.ExitCode == 0 {
		return result.Stdout, nil
	}
	return "", fmt.Errorf("git %s failed with status %d", quoteArgs(args), result.ExitCode)
}

func GitCaptureDiff(args []string, result GitCommandResult) (string, error) {
	if result.ExitCode == 0 || result.ExitCode == 1 {
		return result.Stdout, nil
	}
	return "", fmt.Errorf("git %s failed with status %d", quoteArgs(args), result.ExitCode)
}

// ParseUntrackedGitFiles decodes Git's quoted untracked listing. A pathname that
// cannot be represented as UTF-8 is reported instead of being dropped silently,
// and untracked nested repositories arrive as directories, which are skipped
// (Rust #65094).
func ParseUntrackedGitFiles(stdout string) ([]string, []string) {
	files := []string{}
	warnings := []string{}
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		file, ok := DecodeGitPath(line)
		if !ok {
			warnings = append(warnings, fmt.Sprintf("Warning: incomplete diff. Unsupported untracked path %s.\n", line))
			continue
		}
		if strings.HasSuffix(file, "/") {
			continue
		}
		files = append(files, file)
	}
	return files, warnings
}

func ComposeGitDiff(trackedDiff string, untrackedDiffs []string) string {
	var builder strings.Builder
	builder.WriteString(trackedDiff)
	for _, diff := range untrackedDiffs {
		builder.WriteString(diff)
	}
	return builder.String()
}

func quoteArgs(args []string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, fmt.Sprintf("%q", arg))
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func workspaceCommandEnv(base []string, updates map[string]*string) []string {
	if len(updates) == 0 {
		return base
	}
	values := map[string]string{}
	order := []string{}
	for _, entry := range base {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, seen := values[key]; !seen {
			order = append(order, key)
		}
		values[key] = value
	}
	updateKeys := make([]string, 0, len(updates))
	for key := range updates {
		updateKeys = append(updateKeys, key)
	}
	sort.Strings(updateKeys)
	for _, key := range updateKeys {
		value := updates[key]
		if value == nil {
			delete(values, key)
			continue
		}
		if _, seen := values[key]; !seen {
			order = append(order, key)
		}
		values[key] = *value
	}
	out := make([]string, 0, len(values))
	for _, key := range order {
		value, ok := values[key]
		if !ok {
			continue
		}
		out = append(out, key+"="+value)
	}
	return out
}

func exitCodeFromError(err error) int {
	if err == nil {
		return 0
	}
	if exitErr, ok := err.(*exec.ExitError); ok {
		return exitErr.ExitCode()
	}
	return -1
}

// commandOutputString applies the executor's output bound.
//
// Rust #50477: the TUI stopped carrying its own 64 KiB cap, so bounded commands
// fall back to the host's `command/exec` default (the app-server still caps a
// `command/exec` whose `output_bytes_cap` is `None`). Only callers that own a
// full user-visible payload opt out through DisableOutputCap.
func commandOutputString(data []byte, command WorkspaceCommand) string {
	if command.DisableOutputCap || len(data) <= DefaultWorkspaceCommandOutputBytesCap {
		return string(data)
	}
	return string(data[:DefaultWorkspaceCommandOutputBytesCap])
}
