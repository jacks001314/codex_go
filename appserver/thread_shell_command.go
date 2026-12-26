package appserver

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"codex_go/config"
	"codex_go/envutil"
	"codex_go/execpolicy"
	"codex_go/model"
	"codex_go/network"
	"codex_go/sandbox"
	"codex_go/session"
	usershell "codex_go/shell"
	"codex_go/tool"
	"codex_go/turn"
)

type threadShellCommandRun struct {
	ThreadID   string
	TurnID     string
	Command    string
	CWD        string
	Standalone bool
	StartedAt  int64
	TimeoutMs  *int64
	// ConnectionID and RunConfig carry the app-server connection and step
	// settings for command analytics (Rust #47568); a standalone shell command
	// has no inherited model context.
	ConnectionID string
	RunConfig    *appTurnRunConfig
}

// LocalUserShellCommandStart describes the item an embedder paints before a
// local user shell command runs. The embedded TUI has no app-server round trip
// to emit thread/shellCommand notifications, so it mirrors the same item here.
type LocalUserShellCommandStart struct {
	ItemID      string
	ProcessID   string
	Command     string
	CWD         string
	StartedAtMS int64
}

// LocalUserShellCommandResult is the completed user shell command item.
type LocalUserShellCommandResult struct {
	ItemID        string
	ProcessID     string
	Command       string
	CWD           string
	StartedAtMS   int64
	CompletedAtMS int64
	DurationMS    int64
	ExitCode      int64
	Status        CommandExecutionStatus
	Output        string
}

// RunLocalUserShellCommand executes one user shell command in-process. Rust's
// embedded TUI reaches its in-process app server for thread/shellCommand; the
// Go TUI drives turns through codexexec, so a host without an app-server RPC
// runs the same full-access user shell task here. onStart receives the item to
// paint while the command is running.
func RunLocalUserShellCommand(ctx context.Context, threadID string, command string, cwd string, timeout time.Duration, onStart func(LocalUserShellCommandStart)) *LocalUserShellCommandResult {
	threadID = strings.TrimSpace(threadID)
	command = strings.TrimSpace(command)
	now := time.Now().UTC()
	itemID := "user-shell-" + safeIdentifier(threadID) + "-" + safeIdentifier(fmt.Sprintf("%d", now.UnixNano()))
	processID := "process-" + safeIdentifier(itemID)
	startedAtMS := now.UnixMilli()
	if onStart != nil {
		onStart(LocalUserShellCommandStart{
			ItemID:      itemID,
			ProcessID:   processID,
			Command:     command,
			CWD:         cwd,
			StartedAtMS: startedAtMS,
		})
	}
	if timeout <= 0 {
		// Rust's thread shell command defaults to one hour.
		timeout = time.Hour
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	output := &localUserShellOutput{}
	argv := localUserShellCommandArgv(command)
	cmd := osexec.CommandContext(runCtx, argv[0], argv[1:]...)
	if strings.TrimSpace(cwd) != "" {
		cmd.Dir = cwd
	}
	env := os.Environ()
	if threadID != "" {
		env = append(env, "CODEX_THREAD_ID="+threadID)
	}
	cmd.Env = env
	envutil.SuppressConsoleWindow(cmd)

	startedAt := time.Now()
	exitCode := int64(1)
	status := CommandExecutionFailed
	if stdout, err := cmd.StdoutPipe(); err != nil {
		output.write("failed to capture stdout: " + err.Error())
	} else if stderr, err := cmd.StderrPipe(); err != nil {
		output.write("failed to capture stderr: " + err.Error())
	} else if err := cmd.Start(); err != nil {
		if runCtx.Err() == context.DeadlineExceeded {
			output.write("Timeout")
			exitCode = -1
		} else {
			output.write("failed to start shell command: " + err.Error())
		}
	} else {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(output, stdout)
		}()
		go func() {
			defer wg.Done()
			_, _ = io.Copy(output, stderr)
		}()
		waitErr := cmd.Wait()
		wg.Wait()
		if waitErr != nil && runCtx.Err() == context.DeadlineExceeded {
			if strings.TrimSpace(output.String()) != "" {
				output.write("\n")
			}
			output.write("Timeout")
			exitCode = -1
		} else {
			code, waitFailure := commandExecExitCode(runCtx, waitErr)
			exitCode = int64(code)
			if waitFailure != nil {
				if strings.TrimSpace(output.String()) != "" {
					output.write("\n")
				}
				output.write(waitFailure.Error())
				exitCode = 1
			} else if exitCode == 0 {
				status = CommandExecutionCompleted
			}
		}
	}
	durationMS := time.Since(startedAt).Milliseconds()
	return &LocalUserShellCommandResult{
		ItemID:        itemID,
		ProcessID:     processID,
		Command:       command,
		CWD:           cwd,
		StartedAtMS:   startedAtMS,
		CompletedAtMS: time.Now().UTC().UnixMilli(),
		DurationMS:    durationMS,
		ExitCode:      exitCode,
		Status:        status,
		Output:        output.String(),
	}
}

type localUserShellOutput struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (o *localUserShellOutput) Write(data []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buffer.Write(data)
}

func (o *localUserShellOutput) write(text string) {
	_, _ = o.Write([]byte(text))
}

func (o *localUserShellOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buffer.String()
}

// threadShellCommandLaunch prepares a user shell command the way Rust's
// `tasks/user_shell.rs` does: the session's own shell runs it as a login
// command, the session's shell snapshot is replayed so the user's aliases,
// functions and options still apply, and Codex's own PATH entries stay on PATH
// after the snapshot restores the user's.
//
// The command itself runs outside the sandbox - `/shell` is the explicit
// full-access escape hatch - so the snapshot is captured without one too.
func (r *RuntimeRouter) threadShellCommandLaunch(ctx context.Context, run *threadShellCommandRun) ([]string, []string) {
	if r == nil || run == nil {
		return threadShellCommandArgv(""), nil
	}
	shellType, shellPath, _ := r.sessionShellForThread(run.ThreadID)
	if shellPath == "" {
		// The environment reported no shell; keep the previous behavior rather
		// than failing a command the user typed.
		return threadShellCommandArgv(run.Command), nil
	}
	sessionShell := &tool.Shell{Type: tool.DetectShellType(shellPath), Path: shellPath}
	if shellType != tool.ShellUnknown {
		sessionShell.Type = shellType
	}
	argv := sessionShell.DeriveExecArgs(run.Command, true)

	cfg := r.effectiveWriteStdinConfig(run.ThreadID)
	env, explicitOverrides := r.threadShellCommandEnv(run, cfg)
	prepends := &tool.RuntimePathPrepends{}
	if runtime.GOOS != "windows" {
		tool.ApplyPackagePathPrepends(env, prepends)
	}
	if provider := r.shellSnapshotProviderForTurn(run.ThreadID, cfg); provider != nil {
		snapshot := provider(ctx, tool.SnapshotProviderRequest{
			ShellType:         sessionShell.Type,
			ShellPath:         sessionShell.Path,
			CWD:               run.CWD,
			AllowLoginShell:   true,
			EnvironmentPolicy: r.shellSnapshotEnvironmentPolicyTable(cfg),
			Protected:         env[network.CredentialBrokerActiveEnvKey] == "1",
			Env:               env,
		})
		if len(snapshot.Env) > 0 {
			if env == nil {
				env = map[string]string{}
			}
			for key, value := range snapshot.Env {
				env[key] = value
			}
		}
		used := false
		if snapshot.Path != "" {
			wrapped := tool.MaybeWrapShellLCWithSnapshot(argv, sessionShell, snapshot.Path, explicitOverrides, env, prepends.Entries())
			used = !slices.Equal(wrapped, argv)
			argv = wrapped
		}
		if snapshot.ObserveCommandOutcome != nil {
			snapshot.ObserveCommandOutcome(used)
		}
	}
	return argv, envSliceFromMap(env)
}

// sessionShellForThread resolves the shell the thread's environment runs, and
// whether that environment is remote (a remote shell cannot be captured or
// snapshotted on this host).
func (r *RuntimeRouter) sessionShellForThread(threadID string) (tool.ShellType, string, bool) {
	if r == nil || r.services.Environment == nil {
		return tool.ShellUnknown, "", false
	}
	// Rust uses the turn environment's shell; Go resolves the same selection the
	// turn's launches use, and falls back to the implicit local environment.
	for _, environment := range r.unifiedExecEnvironmentsForTurn(&turn.TurnStartParams{ThreadID: strings.TrimSpace(threadID)}) {
		if environment.Shell == nil || strings.TrimSpace(environment.Shell.Path) == "" {
			continue
		}
		remote := strings.TrimSpace(environment.ExecServerURL) != "" ||
			environment.NoiseProvider != nil ||
			environment.ExecServerStdioCommand != nil
		return environment.Shell.Type, strings.TrimSpace(environment.Shell.Path), remote
	}
	local := r.services.Environment.LocalShell()
	if shellPath := strings.TrimSpace(local.Path); shellPath != "" {
		shellType := tool.DetectShellType(shellPath)
		if detected := tool.DetectShellType(local.Name); detected != tool.ShellUnknown {
			shellType = detected
		}
		return shellType, shellPath, false
	}
	return tool.ShellUnknown, "", false
}

// threadShellCommandEnv builds the user shell command's environment from the
// thread's shell environment policy, with the session identity and apply-patch
// mode injected, and reports the policy's explicit overrides so the snapshot
// wrapper restores them after sourcing.
func (r *RuntimeRouter) threadShellCommandEnv(run *threadShellCommandRun, cfg *config.Config) (map[string]string, map[string]string) {
	env := map[string]string{}
	for _, entry := range os.Environ() {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		env[key] = value
	}
	explicitOverrides := map[string]string{}
	if cfg != nil {
		if table, ok := cfg.Values["shell_environment_policy"].(map[string]any); ok {
			if policy := execpolicy.EnvPolicyFromShellEnvironmentPolicy(table, run.CWD); policy != nil {
				env = execpolicy.CreateEnv(policy, &run.ThreadID, env)
				for key, value := range policy.Set {
					explicitOverrides[key] = value
				}
			}
		}
		env = envutil.InjectApplyPatchEnv(env)
	}
	// Rust 97729885d4: the shared root-session identity, falling back to the
	// thread id when the thread record has none.
	sessionID := strings.TrimSpace(run.ThreadID)
	if r != nil {
		if record, err := r.threadRecord(session.ThreadID(strings.TrimSpace(run.ThreadID)), false, false); err == nil && record != nil && strings.TrimSpace(record.SessionID) != "" {
			sessionID = strings.TrimSpace(record.SessionID)
		}
	}
	var sessionIDPtr *string
	if sessionID != "" {
		sessionIDPtr = &sessionID
	}
	// Rust #42395: inject the session identity and the running harness version
	// after the shell policy, overriding stale policy or snapshot values.
	execpolicy.InjectSessionEnv(env, sessionIDPtr, appServerVersion())
	if threadID := strings.TrimSpace(run.ThreadID); threadID != "" {
		env["CODEX_THREAD_ID"] = threadID
	}
	return env, explicitOverrides
}

// envSliceFromMap renders an environment map for exec.Cmd.
func envSliceFromMap(values map[string]string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for key, value := range values {
		out = append(out, key+"="+value)
	}
	return out
}

func (r *RuntimeRouter) handleThreadShellCommand(request *Request, params *ShellCommandParams) (*ShellCommandResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	if r == nil {
		return nil, fmt.Errorf("%w: runtime router is nil", ErrInvalidThreadExtraRequest)
	}
	threadID := strings.TrimSpace(params.ThreadID)
	if err := r.requireLoadedThreadForRuntimeOp(threadID); err != nil {
		return nil, err
	}
	// Rust `thread_shell_command_inner` loads the thread and then enforces the
	// direct-input policy before running the shell command.
	if err := r.ensureDirectInputAllowed(request, threadID); err != nil {
		return nil, err
	}
	command := strings.TrimSpace(params.Command)
	cwd, err := r.threadShellCommandCWD(threadID)
	if err != nil {
		return nil, err
	}
	params.Command = command
	timeoutMs := cloneInt64(params.TimeoutMs)
	response, err := r.requireThreadExtras().ShellCommand(params)
	if err != nil {
		return nil, err
	}
	run, err := r.prepareThreadShellCommandRun(threadID, command, cwd, timeoutMs)
	if err != nil {
		return nil, err
	}
	run.ConnectionID = request.normalizedConnectionID()
	go r.runThreadShellCommand(context.Background(), run)
	return response, nil
}

func (r *RuntimeRouter) threadShellCommandCWD(threadID string) (string, error) {
	cwd := ""
	if r != nil && r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil {
		record, err := r.threadRecord(session.ThreadID(threadID), false, false)
		if err != nil {
			return "", err
		}
		cwd = strings.TrimSpace(record.Metadata.CWD)
	}
	if cwd == "" && r != nil {
		cwd = strings.TrimSpace(r.services.DefaultCWD)
	}
	if cwd == "" {
		if current, err := os.Getwd(); err == nil {
			cwd = current
		}
	}
	return cwd, nil
}

func (r *RuntimeRouter) prepareThreadShellCommandRun(threadID string, command string, cwd string, timeoutMs *int64) (*threadShellCommandRun, error) {
	if active := r.activeRuntimeTurnForShellCommand(threadID); active != nil && strings.TrimSpace(active.TurnID) != "" {
		return &threadShellCommandRun{
			ThreadID:   threadID,
			TurnID:     active.TurnID,
			Command:    command,
			CWD:        cwd,
			Standalone: false,
			StartedAt:  active.StartedAtMS,
			TimeoutMs:  cloneInt64(timeoutMs),
			RunConfig:  active.RunConfig,
		}, nil
	}
	start := &turn.TurnStartParams{
		ThreadID: threadID,
		Prompt:   "!" + command,
		Input: []turn.TurnUserInput{{
			Type: "text",
			Text: "!" + command,
		}},
	}
	response, err := r.requireTurns().Start(start)
	if err != nil {
		return nil, err
	}
	startedAt := time.Unix(response.Turn.StartedAt, 0).UTC()
	if response.Turn.StartedAt == 0 {
		startedAt = time.Now().UTC()
	}
	rootTurnID := firstNonEmpty(response.Turn.RootTurnID, response.Turn.ID)
	// Rust #44611 centralizes TurnStarted emission for regular turns, shell
	// commands and manual compaction. A standalone shell command has no
	// inherited root, so the turn's own ID is its root attribution.
	_ = r.appendRuntimeTurnStarted(threadID, response.Turn.ID, rootTurnID, startedAt)
	appTurn := appTurnFromTurnRecord(&response.Turn, nil, TurnStatusInProgress, nil, nil)
	r.notify(NotificationTurnStarted, &TurnStartedNotification{ThreadID: threadID, Turn: appTurn})
	r.beginGuardianTurn(threadID, response.Turn.ID)
	return &threadShellCommandRun{
		ThreadID:   threadID,
		TurnID:     response.Turn.ID,
		Command:    command,
		CWD:        cwd,
		Standalone: true,
		StartedAt:  response.Turn.StartedAt,
		TimeoutMs:  cloneInt64(timeoutMs),
	}, nil
}

func (r *RuntimeRouter) activeRuntimeTurnForShellCommand(threadID string) *activeRuntimeTurn {
	if r == nil {
		return nil
	}
	active := r.threads.ActiveTurn(strings.TrimSpace(threadID))
	if active == nil {
		return nil
	}
	return active
}

func (r *RuntimeRouter) runThreadShellCommand(ctx context.Context, run *threadShellCommandRun) {
	if r == nil || run == nil {
		return
	}
	itemID := "user-shell-" + safeIdentifier(run.TurnID) + "-" + safeIdentifier(fmt.Sprintf("%d", time.Now().UTC().UnixNano()))
	processID := "process-" + safeIdentifier(itemID)
	// Rust #41384: configurable thread shell-command timeout, defaulting to one
	// hour; zero requests an immediate timeout.
	timeout := time.Hour
	if run.TimeoutMs != nil {
		timeout = time.Duration(*run.TimeoutMs) * time.Millisecond
	}
	runCtx, cancel := context.WithDeadline(ctx, time.Now().Add(timeout))
	defer cancel()
	r.registerThreadShellCommandTerminal(run, itemID, processID, cancel)
	defer r.requireThreadExtras().RemoveBackgroundTerminal(run.ThreadID, processID)
	startedAtMS := time.Now().UTC().UnixMilli()
	started := threadShellCommandItem(run, itemID, processID, CommandExecutionInProgress, "", nil, nil, startedAtMS, nil)
	r.notify(NotificationItemStarted, &ItemStartedNotification{
		Item:        threadItemPayload(started),
		ThreadID:    run.ThreadID,
		TurnID:      run.TurnID,
		StartedAtMS: startedAtMS,
	})

	output := &threadShellCommandOutput{
		router:   r,
		threadID: run.ThreadID,
		turnID:   run.TurnID,
		itemID:   itemID,
	}
	startedAt := time.Now()
	exitCode, status, sandboxBackend := r.runThreadShellCommandProcess(runCtx, run, processID, output)
	durationMS := time.Since(startedAt).Milliseconds()
	outputText := output.String()
	record := threadShellCommandRecord(run, exitCode, time.Duration(durationMS)*time.Millisecond, outputText)
	if !run.Standalone {
		r.enqueueThreadShellCommandRecord(run, record)
	}
	r.persistThreadShellCommandRecord(run, record)
	completedAtMS := time.Now().UTC().UnixMilli()
	completed := threadShellCommandItem(run, itemID, processID, status, outputText, &exitCode, &durationMS, startedAtMS, sandboxBackend)
	r.notify(NotificationItemCompleted, &ItemCompletedNotification{
		Item:          threadItemPayload(completed),
		ThreadID:      run.ThreadID,
		TurnID:        run.TurnID,
		CompletedAtMS: completedAtMS,
	})
	analyticsConfig := run.RunConfig
	if analyticsConfig == nil {
		analyticsConfig = &appTurnRunConfig{}
	}
	r.emitCommandExecutionAnalyticsEvent(context.Background(), run.ConnectionID, run.ThreadID, run.TurnID, &completed, analyticsConfig)
	if run.Standalone {
		_ = r.requireTurns().Complete(&turn.TurnCompleteParams{ThreadID: run.ThreadID, TurnID: run.TurnID, Status: string(TurnStatusCompleted)})
		duration := completedAtMS - startedAtMS
		turnStartedAt := time.Unix(run.StartedAt, 0).UTC()
		if run.StartedAt == 0 {
			turnStartedAt = time.Now().UTC()
		}
		turnDurationMS := completedAtMS - turnStartedAt.UnixMilli()
		if turnDurationMS < 0 {
			turnDurationMS = 0
		}
		// The persisted turn must close for replay/history reconstruction, like
		// Rust's shell-command task (Rust #44611).
		_ = r.appendRuntimeTurnComplete(run.ThreadID, run.TurnID, run.TurnID, time.UnixMilli(completedAtMS).UTC(), turnDurationMS)
		r.notifyThreadStatusForTurn(r.requireThreadStatus().NoteTurnCompletedForTurn(run.ThreadID, run.TurnID), run.ThreadID, run.TurnID)
		r.notifyTurnCompletedOnce(&TurnCompletedNotification{
			ThreadID: run.ThreadID,
			Turn:     completedTurnNotificationTurn(run.TurnID, run.TurnID, TurnStatusCompleted, nil, &run.StartedAt, &completedAtMS, &duration),
		})
	}
}

func (r *RuntimeRouter) registerThreadShellCommandTerminal(run *threadShellCommandRun, itemID string, processID string, cancel context.CancelFunc) {
	if r == nil || run == nil {
		return
	}
	r.requireThreadExtras().AddBackgroundTerminalWithCancel(run.ThreadID, &BackgroundTerminal{
		ItemID:    itemID,
		ProcessID: processID,
		Command:   run.Command,
		CWD:       run.CWD,
	}, cancel)
}

func threadShellCommandRecord(run *threadShellCommandRun, exitCode int64, duration time.Duration, outputText string) *usershell.CommandRecord {
	if run == nil {
		return nil
	}
	return usershell.NewCommandRecord(run.Command, usershell.ExecOutput{
		ExitCode: int(exitCode),
		Duration: duration,
		Stdout:   outputText,
	}, 20_000)
}

func (r *RuntimeRouter) enqueueThreadShellCommandRecord(run *threadShellCommandRun, record *usershell.CommandRecord) {
	if r == nil || run == nil || record == nil || strings.TrimSpace(run.ThreadID) == "" || strings.TrimSpace(run.TurnID) == "" {
		return
	}
	item := model.UserMessageInputItem(record.Render())
	if item == nil {
		return
	}
	_ = r.requireSteerMailbox().Enqueue(&turn.SteerEnqueueParams{
		ThreadID:   run.ThreadID,
		TurnID:     run.TurnID,
		InputItems: []any{item},
	})
}

func (r *RuntimeRouter) persistThreadShellCommandRecord(run *threadShellCommandRun, record *usershell.CommandRecord) {
	if r == nil || run == nil || record == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return
	}
	now := time.Now().UTC()
	item := session.Item{
		ID:        "user-shell-record-" + safeIdentifier(run.TurnID) + "-" + safeIdentifier(fmt.Sprintf("%d", now.UnixNano())),
		Type:      "message",
		Role:      "user",
		Text:      record.Render(),
		CreatedAt: now,
		Metadata: map[string]any{
			"kind":    "user_shell_command",
			"turnId":  run.TurnID,
			"command": run.Command,
		},
	}
	if _, err := r.services.ThreadRouter.store.AppendItem(session.ThreadID(run.ThreadID), item); err != nil {
		return
	}
	_ = r.appendRuntimeRollout(run.ThreadID, []session.Item{item}, now)
}

func (r *RuntimeRouter) runThreadShellCommandProcess(ctx context.Context, run *threadShellCommandRun, processID string, output *threadShellCommandOutput) (int64, CommandExecutionStatus, *string) {
	argv, commandEnv := r.threadShellCommandLaunch(ctx, run)
	cmd := osexec.CommandContext(ctx, argv[0], argv[1:]...)
	if strings.TrimSpace(run.CWD) != "" {
		cmd.Dir = run.CWD
	}
	cmd.Env = commandEnv
	// Rust #48483: the shell tool is piped, so a shared app-server daemon (which
	// owns no console) must not make Windows allocate one per command.
	envutil.SuppressConsoleWindow(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		output.WriteString("failed to capture stdout: " + err.Error())
		return 1, CommandExecutionFailed, nil
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		output.WriteString("failed to capture stderr: " + err.Error())
		return 1, CommandExecutionFailed, nil
	}
	if err := cmd.Start(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			output.WriteString("Timeout")
			return -1, CommandExecutionFailed, nil
		}
		output.WriteString("failed to start shell command: " + err.Error())
		return 1, CommandExecutionFailed, nil
	}
	// The command left the launch gate, so its process backend is known:
	// `/shell` is the explicit full-access escape hatch (Rust #47568).
	sandboxBackend := sandboxBackendTagValue(sandbox.SandboxTypeNone.MetricTag())
	r.updateThreadShellCommandTerminalOSPID(run, processID, cmd)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(output, stdout)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(output, stderr)
	}()
	err = cmd.Wait()
	wg.Wait()
	if ctx.Err() == context.Canceled {
		// Rust's cancelled user-shell path reports the item without an observed
		// backend, unlike a command that ran to completion or timed out.
		sandboxBackend = nil
	}
	if err != nil && ctx.Err() == context.DeadlineExceeded {
		// Rust's user-shell task surfaces an expired deadline as the command's
		// own failure (status failed, exit code -1, "Timeout" in the output)
		// rather than command/exec's historical 124 code.
		if strings.TrimSpace(output.String()) != "" {
			output.WriteString("\n")
		}
		output.WriteString("Timeout")
		return -1, CommandExecutionFailed, sandboxBackend
	}
	exitCode, waitErr := commandExecExitCode(ctx, err)
	if waitErr != nil {
		if strings.TrimSpace(output.String()) != "" {
			output.WriteString("\n")
		}
		output.WriteString(waitErr.Error())
		return 1, CommandExecutionFailed, nil
	}
	if exitCode != 0 {
		return int64(exitCode), CommandExecutionFailed, sandboxBackend
	}
	return int64(exitCode), CommandExecutionCompleted, sandboxBackend
}

func (r *RuntimeRouter) updateThreadShellCommandTerminalOSPID(run *threadShellCommandRun, processID string, cmd *osexec.Cmd) {
	if r == nil || run == nil || cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	osPID := uint32(cmd.Process.Pid)
	_, _ = r.requireThreadExtras().UpdateBackgroundTerminal(&BackgroundTerminalUpdateParams{
		ThreadID:  run.ThreadID,
		ProcessID: processID,
		OSPID:     &osPID,
	})
}

func threadShellCommandArgv(command string) []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd.exe", "/c", command}
	}
	return []string{"/bin/sh", "-lc", command}
}

// localUserShellCommandArgv prefers the environment's login shell so the
// embedded TUI runs the command the way the session shell would, falling back
// to the platform default when the environment reports none.
func localUserShellCommandArgv(command string) []string {
	shellPath := strings.TrimSpace(os.Getenv("SHELL"))
	if runtime.GOOS == "windows" {
		shellPath = strings.TrimSpace(os.Getenv("COMSPEC"))
	}
	if shellPath != "" {
		sessionShell := &tool.Shell{Type: tool.DetectShellType(shellPath), Path: shellPath}
		return sessionShell.DeriveExecArgs(command, true)
	}
	return threadShellCommandArgv(command)
}

func threadShellCommandItem(run *threadShellCommandRun, itemID string, processID string, status CommandExecutionStatus, aggregatedOutput string, exitCode *int64, durationMS *int64, createdAtMS int64, sandboxBackend *string) ThreadItem {
	data := map[string]any{
		"command":   run.Command,
		"cwd":       run.CWD,
		"processId": processID,
		"source":    string(CommandExecutionSourceUserShell),
		"status":    string(status),
	}
	if aggregatedOutput != "" {
		data["aggregatedOutput"] = aggregatedOutput
	}
	if exitCode != nil {
		data["exitCode"] = *exitCode
	}
	if createdAtMS > 0 {
		data["startedAtMs"] = createdAtMS
		data["started_at_ms"] = createdAtMS
	}
	if durationMS != nil {
		data["durationMs"] = *durationMS
		data["duration_ms"] = *durationMS
		if status != CommandExecutionInProgress {
			completedAtMS := createdAtMS + *durationMS
			data["completedAtMs"] = completedAtMS
			data["completed_at_ms"] = completedAtMS
		}
	}
	return ThreadItem{
		ID:             itemID,
		Type:           "commandExecution",
		TurnID:         run.TurnID,
		CreatedAt:      createdAtMS,
		Data:           data,
		sandboxBackend: cloneStringPtrAppserver(sandboxBackend),
	}
}

type threadShellCommandOutput struct {
	mu       sync.Mutex
	buffer   bytes.Buffer
	router   *RuntimeRouter
	threadID string
	turnID   string
	itemID   string
}

func (w *threadShellCommandOutput) Write(data []byte) (int, error) {
	if w == nil || len(data) == 0 {
		return len(data), nil
	}
	text := string(data)
	w.mu.Lock()
	_, _ = w.buffer.WriteString(text)
	w.mu.Unlock()
	if w.router != nil {
		w.router.notify(NotificationCommandExecutionOutputDelta, &CommandExecutionOutputDeltaNotification{
			ThreadID: w.threadID,
			TurnID:   w.turnID,
			ItemID:   w.itemID,
			Delta:    text,
		})
	}
	return len(data), nil
}

func (w *threadShellCommandOutput) WriteString(text string) {
	if text == "" {
		return
	}
	_, _ = w.Write([]byte(text))
}

func (w *threadShellCommandOutput) String() string {
	if w == nil {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buffer.String()
}
