package app

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"codex_go/agent"
	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/auth"
	"codex_go/chatgptapi"
	"codex_go/cli"
	"codex_go/codexapi"
	"codex_go/config"
	"codex_go/doctor"
	"codex_go/envutil"
	codexexec "codex_go/exec"
	"codex_go/execpolicy"
	"codex_go/execserver"
	"codex_go/execserver/hostconfig"
	"codex_go/features"
	"codex_go/gitutils"
	"codex_go/install"
	"codex_go/internal/pprofserver"
	"codex_go/memories"
	"codex_go/model"
	codexnetwork "codex_go/network"
	"codex_go/plugin"
	"codex_go/rollout"
	"codex_go/sandbox"
	"codex_go/sandbox/integrity"
	"codex_go/sandbox/windowssandbox"
	"codex_go/skillprovider"
	"codex_go/state"
	"codex_go/statsig"
)

const (
	chatGPTLoginDisabledMessage     = "ChatGPT login is disabled. Use API key login instead."
	apiKeyLoginDisabledMessage      = "API key login is disabled. Use ChatGPT login instead."
	accessTokenLoginDisabledMessage = "Access token login is disabled. Use API key login instead."
	loginCredentialSourceConflict   = "Choose one login credential source: --with-api-key or --with-access-token."
	apiKeyFlagUnsupportedMessage    = "The --api-key flag is no longer supported. Pipe the key instead, e.g. `printenv OPENAI_API_KEY | codex login --with-api-key`."
	apiKeyStdinTerminalMessage      = "--with-api-key expects the API key on stdin. Try piping it, e.g. `printenv OPENAI_API_KEY | codex login --with-api-key`."
	apiKeyStdinReadingMessage       = "Reading API key from stdin..."
	apiKeyStdinEmptyMessage         = "No API key provided via stdin."
	apiKeyAuthenticationNotice      = "Authentication is checked when you send a request."
	accessTokenStdinTerminalMessage = "--with-access-token expects the access token on stdin. Try piping it, e.g. `printenv CODEX_ACCESS_TOKEN | codex login --with-access-token`."
	accessTokenStdinReadingMessage  = "Reading access token from stdin..."
	accessTokenStdinEmptyMessage    = "No access token provided via stdin."
)

var (
	runWindowsSandboxProvisioningSetup = windowssandbox.RunElevatedProvisioningSetup
	createWindowsSandboxCommandArgs    = windowssandbox.CreateWindowsSandboxCommandArgsForPermissionProfile
	runWindowsSandboxWrapperExitCode   = windowssandbox.RunWindowsSandboxWrapperExitCode
	newCodexExecRunner                 = codexexec.NewRunner
)

type RunOptions struct {
	DispatchPaths *cli.DispatchPaths
}

func Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	return RunWithOptions(ctx, args, stdin, stdout, stderr, nil)
}

// startProfilingFromEnv starts the opt-in runtime profile listener configured by
// CODEX_PPROF_ADDR. It never fails startup: a mistyped address only produces a
// warning on stderr.
func startProfilingFromEnv(stderr io.Writer) func() {
	addr := pprofserver.AddrFromEnv(os.Getenv)
	if addr == "" {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	bound, err := pprofserver.Start(ctx, addr)
	if err != nil {
		cancel()
		if stderr != nil {
			fmt.Fprintf(stderr, "warning: %v\n", err)
		}
		return func() {}
	}
	if stderr != nil {
		fmt.Fprintf(stderr, "pprof listening on http://%s/debug/pprof/\n", bound)
	}
	return cancel
}

func RunWithOptions(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, runOpts *RunOptions) error {
	stopProfiling := startProfilingFromEnv(stderr)
	defer stopProfiling()
	if handled, err := runRootMeta(args, stdout); handled || err != nil {
		return err
	}
	parsed, err := cli.Parse(args)
	if err != nil {
		var usage *cli.UsageError
		if errors.As(err, &usage) {
			return writeClapDiagnostic(stderr, usage)
		}
		return err
	}
	if parsed.RootVersion {
		if stdout != nil {
			fmt.Fprintf(stdout, "codex-cli %s\n", doctor.Version())
		}
		return nil
	}
	if parsed.GroupHelp != nil {
		return runGroupHelp(parsed.GroupHelp, stdout, stderr)
	}
	if parsed.SubcommandHelp != nil {
		if stdout != nil {
			fmt.Fprint(stdout, cli.SubcommandHelpText(parsed.SubcommandHelp))
		}
		return nil
	}
	if err := validateFeatureToggles(parsed.Root.EnableFeatures, parsed.Root.DisableFeatures); err != nil {
		return err
	}
	if err := validateSandboxStateJSONBeforeConfig(parsed); err != nil {
		return err
	}
	if err := validateCommandOverrides(parsed); err != nil {
		return err
	}
	// Rust #65578 replaces the dispatch-time legacy-key check with an override
	// capture: the launch's explicit `-c`/`--config` entries are resolved against
	// the frozen schema before dedicated flags expand into configuration
	// entries, so the keys the launch reports are the caller's own and an
	// unknown key fails the launch. `app-server` validates its overrides during
	// its own startup instead.
	if parsed.Command != cli.CommandAppServer {
		if _, err := config.CaptureOverrideUsage(parsed.Root.ConfigOverrides); err != nil {
			return fmt.Errorf("%s", err)
		}
	}
	// The bounded command tag rides along with the root for the TUI's launch
	// telemetry.
	parsed.Root.LaunchCommand = launchCommandTag(parsed)
	switch parsed.Command {
	case cli.CommandLogin:
		login := parsed.Login
		login.ConfigOverrides = append(append([]string(nil), parsed.Root.ConfigOverrides...), login.ConfigOverrides...)
		return runLogin(ctx, login, stdin, stdout, stderr)
	case cli.CommandLogout:
		logout := parsed.Login
		logout.ConfigOverrides = append(append([]string(nil), parsed.Root.ConfigOverrides...), logout.ConfigOverrides...)
		return runLogout(ctx, logout, stderr)
	case cli.CommandGitCredential:
		credential := parsed.GitCredential
		credential.ConfigOverrides = append(append([]string(nil), parsed.Root.ConfigOverrides...), credential.ConfigOverrides...)
		return runGitCredential(ctx, credential, stdin, stdout, stderr)
	case cli.CommandFeatures:
		return runFeatures(parsed.Features, parsed.Root, stdout, stderr)
	case cli.CommandMCP:
		return runMCP(ctx, &parsed.MCP, parsed.Root.Shared.Profile, stdin, stdout)
	case cli.CommandPlugin:
		return runPlugin(&parsed.Plugin, stdout)
	case cli.CommandInteractive:
		return runInteractiveEntry(ctx, &parsed.Root, stdin, stdout, stderr)
	case cli.CommandExec:
		if handled, err := runExecMeta(parsed, stdout); handled || err != nil {
			return err
		}
		if handled, err := runCloudExecRequest(ctx, parsed, stdin, stdout, stderr); handled || err != nil {
			return err
		}
		if handled, err := runRemoteExecRequest(ctx, parsed, stdin, stdout, stderr); handled || err != nil {
			return err
		}
		return runLocalRunnerRequest(ctx, parsed, stdin, stdout, stderr)
	case cli.CommandReview:
		return runLocalRunnerRequest(ctx, parsed, stdin, stdout, stderr)
	case cli.CommandCompletion:
		return runCompletion(parsed.Completion, stdout)
	case cli.CommandDebug:
		return runDebug(parsed.Debug, &parsed.Root, stdout)
	case cli.CommandDoctor:
		if path := strings.TrimSpace(parsed.Doctor.ProbeFilesystemPath); path != "" {
			// Hidden isolated probe (Rust #46543): exit with the probe's status
			// before loading configuration or rendering a report.
			return &ExitError{Code: doctor.ProbeFilesystemPathExitCode(path), Silent: true}
		}
		report, err := doctor.Run(&doctor.Options{
			JSON:        parsed.Doctor.JSON,
			Summary:     parsed.Doctor.Summary,
			All:         parsed.Doctor.All,
			NoColor:     parsed.Doctor.NoColor,
			ASCII:       parsed.Doctor.ASCII,
			Feedback:    parsed.Doctor.Feedback,
			NetworkOnly: parsed.Doctor.NetworkOnly,
			ManagedConfigLoader: func(ctx context.Context, codexHome string, bootstrap *config.Config) (*config.CloudConfigLoader, error) {
				return configServerCloudConfigBundleLoaderForRun(ctx, codexHome, bootstrap, bootstrap.Requirements.ConfigServer)
			},
			Root: parsed.Root,
			DispatchPaths: func() *cli.DispatchPaths {
				if runOpts == nil || runOpts.DispatchPaths == nil {
					return nil
				}
				paths := *runOpts.DispatchPaths
				return &paths
			}(),
		}, stdout)
		if err != nil {
			return err
		}
		if report != nil && report.OverallStatus == doctor.CheckStatusFail {
			return &ExitError{Code: 1, Message: "codex doctor found failing checks", Silent: true}
		}
		return nil
	case cli.CommandApply:
		return runApply(ctx, parsed.Apply, parsed.Root, stdout)
	case cli.CommandMigrateRollouts:
		return runMigrateRollouts(parsed.MigrateRollouts, parsed.Root, stdout, stderr)
	case cli.CommandMigrateNFSDB:
		return runMigrateNFSDB(ctx, parsed.MigrateNFSDB, parsed.Root, stdin, stdout, stderr)
	case cli.CommandRemoteControl:
		// Rust cli_main merges the interactive CLI into the subcommand:
		// `remote_control_cli.no_daemon |= interactive.no_daemon` (#50803).
		remoteControl := parsed.RemoteControl
		remoteControl.NoDaemon = remoteControl.NoDaemon || parsed.Root.Shared.NoDaemon
		return runRemoteControl(ctx, remoteControl, &parsed.Root, stdout)
	case cli.CommandAppServer:
		return runAppServer(ctx, parsed.AppServer, &parsed.Root, stdout, stderr, stdin)
	case cli.CommandApp:
		return runDesktopApp(&parsed.App, stdout)
	case cli.CommandCloud:
		return runCloud(ctx, &parsed.Cloud, stdin, stdout, stderr)
	case cli.CommandResponsesAPIProxy:
		return runResponsesAPIProxy(ctx, &parsed.ResponsesAPIProxy, stdin, stdout, stderr)
	case cli.CommandExecServer:
		return runExecServer(ctx, &parsed.ExecServer, &parsed.Root, stdin, stdout, runOpts)
	case cli.CommandSandbox:
		sandboxOpts := sandboxOptionsForRun(parsed)
		var dispatchPaths *cli.DispatchPaths
		if runOpts != nil && runOpts.DispatchPaths != nil {
			paths := *runOpts.DispatchPaths
			dispatchPaths = &paths
		}
		return runSandbox(ctx, &sandboxOpts, dispatchPaths, stdin, stdout, stderr)
	case cli.CommandExecpolicy:
		return runExecpolicy(&parsed.Execpolicy, stdout)
	case cli.CommandResume:
		return runSessionResume(&parsed.Session, &parsed.Root, stdin, stdout, stderr)
	case cli.CommandArchive:
		return runSessionArchive(&parsed.Session, &parsed.Root, stdout)
	case cli.CommandDelete:
		return runSessionDelete(&parsed.Session, &parsed.Root, stdin, stdout, stderr)
	case cli.CommandUnarchive:
		return runSessionUnarchive(&parsed.Session, &parsed.Root, stdout)
	case cli.CommandFork:
		return runSessionFork(&parsed.Session, &parsed.Root, stdin, stdout, stderr)
	case cli.CommandQueue:
		return runSessionQueue(&parsed.Queue, &parsed.Root, stdout, stderr)
	case cli.CommandTcpTunnel:
		return runTcpTunnel(ctx, parsed, stdin, stdout, stderr)
	case cli.CommandAgents:
		return runAgentsCommandWithIO(ctx, &parsed.Agents, &parsed.Root, stdin, stdout, stderr)
	case cli.CommandUpdate:
		return runUpdate(ctx, &parsed.Update, stdout, stderr)
	default:
		return notImplemented(string(parsed.Command))
	}
}

// runExecMeta mirrors clap's help/version actions for the exec command family.
// Rust prints the page from the parsed command line and exits before any
// configuration, auth or model work, so the Go CLI does the same.
func runExecMeta(parsed *cli.Parsed, stdout io.Writer) (bool, error) {
	if parsed == nil || parsed.Exec.Help == nil {
		return false, nil
	}
	request := parsed.Exec.Help
	if request.Version {
		_, err := fmt.Fprintf(stdout, "codex-cli-exec %s\n", doctor.Version())
		return true, err
	}
	_, err := fmt.Fprint(stdout, cli.ExecHelpText(request.Kind, request.Short))
	return true, err
}

// runGroupHelp mirrors clap's help action for the group commands Rust declares
// with `arg_required_else_help`: a bare invocation writes the short page to
// stderr and exits 2, while `-h` writes the short page and `--help` / `help`
// write the long page to stdout. Like the exec family, Rust answers before any
// configuration, auth or model work.
func runGroupHelp(request *cli.GroupHelpRequest, stdout, stderr io.Writer) error {
	if request == nil {
		return nil
	}
	if request.Required {
		if stderr != nil {
			fmt.Fprint(stderr, cli.GroupHelpText(request.Kind, true))
		}
		return &ExitError{Code: 2, Silent: true}
	}
	if stdout != nil {
		fmt.Fprint(stdout, cli.GroupHelpText(request.Kind, request.Short))
	}
	return nil
}

// writeClapDiagnostic renders clap's argument diagnostics (option conflicts,
// unexpected arguments, unrecognized subcommands and invalid values) and exits
// with status 2, matching the Rust CLI.
func writeClapDiagnostic(stderr io.Writer, diagnostic *cli.UsageError) error {
	if stderr != nil && diagnostic != nil {
		if diagnostic.Raw {
			fmt.Fprintf(stderr, "error: %s\n", diagnostic.Message)
		} else if diagnostic.Usage != "" {
			fmt.Fprintf(stderr, "error: %s\n\n%s\n\nFor more information, try '--help'.\n", diagnostic.Message, diagnostic.Usage)
		} else {
			fmt.Fprintf(stderr, "error: %s\n\nFor more information, try '--help'.\n", diagnostic.Message)
		}
	}
	return &ExitError{Code: 2, Silent: true}
}

func runRootMeta(args []string, stdout io.Writer) (bool, error) {
	if len(args) != 1 {
		return false, nil
	}
	switch args[0] {
	case "-h":
		_, err := fmt.Fprint(stdout, cli.RootHelpText(true))
		return true, err
	case "--help", "help":
		_, err := fmt.Fprint(stdout, cli.RootHelpText(false))
		return true, err
	case "-V", "--version":
		_, err := fmt.Fprintf(stdout, "codex-cli %s\n", doctor.Version())
		return true, err
	default:
		return false, nil
	}
}

func runSandbox(ctx context.Context, opts *cli.SandboxOptions, dispatchPaths *cli.DispatchPaths, stdin io.Reader, stdout, stderr io.Writer) error {
	if opts.Setup {
		cmd := &sandbox.SetupCommand{
			Elevated:    opts.Elevated,
			User:        opts.User,
			CurrentUser: opts.CurrentUser,
			CodexHome:   opts.CodexHome,
			UserSet:     opts.SetupUserProvided(),
		}
		if err := cmd.Validate(); err != nil {
			return err
		}
		if runtime.GOOS != "windows" {
			return errors.New("elevated Windows sandbox setup is only supported on Windows")
		}
		identity, err := sandbox.ResolveSetupIdentity(cmd, auth.DefaultCodexHome())
		if err != nil {
			return err
		}
		if err := runWindowsSandboxProvisioningSetup(&windowssandbox.SandboxSetupRequest{
			RealUser:  identity.RealUser,
			CodexHome: identity.CodexHome,
		}); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Windows elevated sandbox setup completed for %s at %s.\n", identity.RealUser, identity.CodexHome)
		return nil
	}
	if opts.Uninstall {
		if opts.UninstallHelp {
			_, err := fmt.Fprint(stdout, sandboxUninstallHelpText())
			return err
		}
		// Rust #50437 runs the uninstall subcommand before configuration is
		// loaded, so the cleanup neither reads nor changes Codex home.
		if runtime.GOOS != "windows" {
			return errors.New("`codex sandbox uninstall` is only supported on Windows")
		}
		return windowssandbox.CleanUpLegacyWindowsSandbox(func(message string) {
			fmt.Fprintln(stderr, message)
		})
	}
	if len(opts.Command) == 0 {
		return errors.New("sandbox requires COMMAND")
	}
	runReq := &sandbox.CommandRunRequest{
		PermissionProfile:     opts.PermissionProfile,
		ConfigProfile:         opts.ConfigProfile,
		CWD:                   opts.CWD,
		IncludeManagedConfig:  opts.IncludeManagedConfig,
		SandboxStateJSON:      opts.SandboxStateJSON,
		SandboxReadableRoots:  opts.SandboxReadableRoots,
		SandboxDisableNetwork: opts.SandboxDisableNetwork,
		AllowUnixSockets:      opts.AllowUnixSockets,
		LogDenials:            opts.LogDenials,
		CodexLinuxSandboxExe:  cli.LinuxSandboxExePath(dispatchPaths, ""),
		ConfigOverrides:       opts.ConfigOverrides,
		Command:               opts.Command,
	}
	runConfig, err := loadSandboxRunConfigForRunContext(ctx, opts)
	if err != nil {
		return err
	}
	var statsigRuntime *statsig.Runtime
	if strings.TrimSpace(opts.SandboxStateJSON) == "" && sandboxIncludesManagedRequirements(opts) {
		statsigRuntime = startStatsigLaunch(ctx, runConfig.Config, auth.DefaultCodexHome(), statsigLaunchSandbox)
	}
	defer finishStatsigHost(context.Background(), statsigRuntime)
	runReq.UseLegacyLandlock = runConfig.UseLegacyLandlock
	runReq.AllowedSymlinkedCodexHome = runConfig.AllowedSymlinkedCodexHome
	resolved := runConfig.PermissionProfile
	if resolved != nil {
		runReq.PermissionProfile = ""
		runReq.ConfigProfile = ""
		runReq.ConfigOverrides = nil
		runReq.IncludeManagedConfig = false
		runReq.ResolvedPermissionProfile = resolved.Profile
		runReq.ResolvedPermissionProfileID = resolved.ID
		runReq.ResolvedPermissionProfileJSON = resolved.ProfileJSON
		runReq.WorkspaceRoots = resolved.WorkspaceRoots
	}
	plan, err := sandbox.BuildCommandRunPlan(runReq)
	if err != nil {
		return err
	}
	if err := plan.UnsupportedError(); err != nil {
		return err
	}
	// The macOS inherited-terminal policy is applied by the shared planner
	// (Rust #60517), so every launch path inherits it.
	if plan.PermissionProfile != nil && !plan.PermissionProfile.Disabled {
		integrityCWD := plan.CWD
		if integrityCWD == "" {
			integrityCWD = opts.CWD
		}
		integrity.RunIntegrityChecks(ctx, &integrity.RunnerRequest{
			SandboxType: plan.SandboxType,
			Entries:     plan.PermissionProfile.RuntimeFileSystemEntries(),
			CWD:         integrityCWD,
			Command:     plan.Command,
		})
	}
	env := codexexec.CreateEnv(runConfig.EnvPolicy, nil, environmentMapFromEnviron(os.Environ()))
	if plan.PermissionProfileID != "" {
		codexexec.InjectPermissionProfile(env, &plan.PermissionProfileID)
	}
	if shouldUseWindowsSandbox(plan) {
		return runWindowsSandboxPlan(ctx, plan, env, stdin, stdout, stderr)
	}
	wrapped, err := plan.WrappedCommand()
	if err != nil {
		return err
	}
	command := wrapped.ProcessCommand(ctx)
	if command == nil {
		return errors.New("sandbox command is empty")
	}
	command.Stdin = stdin
	command.Stdout = stdout
	command.Stderr = stderr
	command.Env = envSlice(env)
	// Rust #48483: the sandboxed command is piped, so it must not allocate a
	// console window when the CLI itself has no console.
	envutil.SuppressConsoleWindow(command)
	return processExitError(command.Run())
}

func windowsPlanWorkspaceRoots(roots []string, fallbackCWD string) []string {
	if roots == nil {
		return []string{fallbackCWD}
	}
	return append([]string{}, roots...)
}

func shouldUseWindowsSandbox(plan *sandbox.CommandRunPlan) bool {
	return runtime.GOOS == "windows" &&
		plan != nil &&
		plan.PermissionProfile != nil &&
		!plan.PermissionProfile.Disabled
}

func runWindowsSandboxPlan(ctx context.Context, plan *sandbox.CommandRunPlan, env map[string]string, stdin io.Reader, stdout, stderr io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	commandCWD, err := resolveWindowsSandboxCommandCWD(plan.CWD)
	if err != nil {
		return err
	}
	codexHome, err := absoluteWindowsSandboxPath(auth.DefaultCodexHome())
	if err != nil {
		return err
	}
	env = cloneStringMapLocal(env)
	args, err := createWindowsSandboxCommandArgs(windowssandbox.WindowsSandboxCommandArgsRequest{
		Command:             append([]string(nil), plan.Command...),
		CommandCWD:          commandCWD,
		WorkspaceRoots:      windowsPlanWorkspaceRoots(plan.WorkspaceRoots, commandCWD),
		Env:                 env,
		PermissionProfile:   plan.PermissionProfile,
		WindowsSandboxLevel: windowssandbox.WindowsSandboxLevelElevated,
		CodexHome:           codexHome,
		// Rust #44658: the long-lived caller owns the private desktop cache and
		// passes its name to the wrapper.
		PreparePrivateDesktop: true,
	})
	if err != nil {
		return err
	}
	exitCode, err := runWindowsSandboxWrapperExitCode(args, stdin, stdout, stderr)
	if err != nil {
		return err
	}
	if exitCode != 0 {
		return silentExitCode(exitCode)
	}
	return nil
}

func initializeMigrateRolloutsState(codexHome string) error {
	config, err := state.SqliteConfigForCodexHome(codexHome)
	if err != nil {
		return err
	}
	runtime, err := state.InitStateRuntime(context.Background(), config, "openai")
	if err != nil {
		return err
	}
	defer func() {
		_ = runtime.Close()
	}()
	return state.WaitForRolloutBackfill(context.Background(), runtime, codexHome, state.RolloutBackfillOptions{})
}

// openMigratedRolloutProjection opens the thread-history database used for the
// paginated projection, or returns nil when no outcome needs projecting. The
// caller owns the handle: Rust's thread store keeps its connection, and with it
// the uncheckpointed write-ahead log, alive until the command finishes, so the
// human report's storage measurement has to run before this handle is closed.
func openMigratedRolloutProjection(codexHome string, report *rollout.MigrationReport) (*sql.DB, error) {
	if report == nil {
		return nil, nil
	}
	needsProjection := false
	for _, outcome := range report.Outcomes {
		if outcome.Status == rollout.MigrationStatusMigrated {
			needsProjection = true
			break
		}
	}
	if !needsProjection {
		return nil, nil
	}
	config, err := state.SqliteConfigForCodexHome(codexHome)
	if err != nil {
		return nil, err
	}
	db, err := config.OpenThreadHistoryDB(context.Background())
	if err != nil {
		return nil, fmt.Errorf("open thread history database: %w", err)
	}
	return db, nil
}

// projectMigratedRollouts opens the projection database for one run and closes
// it when the run finishes.
func projectMigratedRollouts(codexHome string, report *rollout.MigrationReport) error {
	db, err := openMigratedRolloutProjection(codexHome, report)
	if err != nil || db == nil {
		return err
	}
	defer func() {
		_ = db.Close()
	}()
	return projectMigratedRolloutsIn(db, report)
}

func projectMigratedRolloutsIn(db *sql.DB, report *rollout.MigrationReport) error {
	if report == nil || db == nil {
		return nil
	}
	for _, outcome := range report.Outcomes {
		if outcome.Status != rollout.MigrationStatusMigrated {
			continue
		}
		threadID := strings.TrimSpace(outcome.RolloutPath)
		meta, err := rollout.FirstSessionMeta(outcome.RolloutPath)
		if err != nil {
			return fmt.Errorf("read migrated rollout metadata %s: %w", outcome.RolloutPath, err)
		}
		threadID = strings.TrimSpace(meta.ID)
		if threadID == "" {
			continue
		}
		err = state.MaterializeThreadHistory(context.Background(), db, threadID, outcome.RolloutPath, 0, meta.SubagentHistoryStartOrdinal)
		if err != nil {
			return fmt.Errorf("project thread history for %s: %w", threadID, err)
		}
	}
	return nil
}

func processExitError(err error) error {
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return silentExitCode(exitCodeFromExitError(exitErr))
	}
	return err
}

func silentExitCode(code int) error {
	if code <= 0 {
		code = 1
	}
	return &ExitError{Code: code, Silent: true}
}

func exitMessagef(format string, args ...any) error {
	return &ExitError{Code: 1, Message: fmt.Sprintf(format, args...)}
}

func resolveWindowsSandboxCommandCWD(cwd string) (string, error) {
	if strings.TrimSpace(cwd) == "" {
		resolved, err := os.Getwd()
		if err != nil {
			return "", err
		}
		return filepath.Clean(resolved), nil
	}
	return absoluteWindowsSandboxPath(cwd)
}

func absoluteWindowsSandboxPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("windows sandbox path is required")
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path), nil
	}
	resolved, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.Clean(resolved), nil
}

func sandboxOptionsForRun(parsed *cli.Parsed) cli.SandboxOptions {
	if parsed == nil {
		return cli.SandboxOptions{}
	}
	opts := parsed.Sandbox
	if opts.ConfigProfile == "" {
		opts.ConfigProfile = parsed.Root.Shared.Profile
	}
	rootOverrides := rootConfigOverridesWithFeatureToggles(parsed.Root)
	opts.ConfigOverrides = append(append([]string(nil), rootOverrides...), opts.ConfigOverrides...)
	return opts
}

func rootConfigOverridesWithFeatureToggles(root cli.RootOptions) []string {
	overrides := append([]string(nil), root.ConfigOverrides...)
	for _, feature := range root.EnableFeatures {
		overrides = append(overrides, "features."+feature+"=true")
	}
	for _, feature := range root.DisableFeatures {
		overrides = append(overrides, "features."+feature+"=false")
	}
	return overrides
}

// featureEnablementFromRoot converts the merged config layers plus the CLI
// --enable/--disable feature toggles (and features.* config overrides) into the
// enablement map seeded into the app-server ConfigService so protocol-level
// feature gates apply at startup. Config-layer values come first so an explicit
// opt-out in config.toml survives; keys absent from the map still resolve to
// their registered default through features.Enabled.
func featureEnablementFromRoot(root *cli.RootOptions, cfg *config.Config) map[string]bool {
	enablement := map[string]bool{}
	if cfg != nil {
		for key, value := range cfg.FeatureSettings() {
			enablement[strings.TrimSpace(key)] = value
		}
	}
	if root == nil {
		if len(enablement) == 0 {
			return nil
		}
		return enablement
	}
	for _, feature := range root.EnableFeatures {
		enablement[strings.TrimSpace(feature)] = true
	}
	for _, feature := range root.DisableFeatures {
		enablement[strings.TrimSpace(feature)] = false
	}
	for _, override := range root.ConfigOverrides {
		key, value, ok := strings.Cut(strings.TrimSpace(override), "=")
		if !ok || !strings.HasPrefix(key, "features.") {
			continue
		}
		parsed, err := strconv.ParseBool(strings.TrimSpace(value))
		if err != nil {
			continue
		}
		enablement[strings.TrimPrefix(key, "features.")] = parsed
	}
	if len(enablement) == 0 {
		return nil
	}
	return enablement
}

type sandboxRunConfig struct {
	Config            *config.Config
	PermissionProfile *config.SandboxPermissionProfileResolution
	EnvPolicy         *codexexec.EnvPolicy
	UseLegacyLandlock bool
	// AllowedSymlinkedCodexHome is the macOS Seatbelt opt-out resolved from
	// the execution host's top-level user config (Rust #42716).
	AllowedSymlinkedCodexHome string
}

func resolveSandboxPermissionProfileForRun(opts *cli.SandboxOptions) (*config.SandboxPermissionProfileResolution, error) {
	runConfig, err := loadSandboxRunConfigForRun(opts)
	if err != nil {
		return nil, err
	}
	return runConfig.PermissionProfile, nil
}

func loadSandboxRunConfigForRun(opts *cli.SandboxOptions) (*sandboxRunConfig, error) {
	return loadSandboxRunConfigForRunContext(context.Background(), opts)
}

func loadSandboxRunConfigForRunContext(ctx context.Context, opts *cli.SandboxOptions) (*sandboxRunConfig, error) {
	if opts == nil {
		opts = &cli.SandboxOptions{}
	}
	codexHome := auth.DefaultCodexHome()
	cloudConfigBundle, err := sandboxCloudConfigBundleForRun(ctx, codexHome, opts)
	if err != nil {
		return nil, err
	}
	includeManagedConfig := sandboxIncludesManagedRequirements(opts)
	managedConfigPath := ""
	if includeManagedConfig {
		managedConfigPath = filepath.Join(codexHome, "managed_config.toml")
	}
	loaded, err := loadEffectiveWithAppliedConfigServer(codexHome, &config.EffectiveOptions{
		Profile:              opts.ConfigProfile,
		CWD:                  opts.CWD,
		RawOverrides:         append([]string(nil), opts.ConfigOverrides...),
		IncludeManagedConfig: includeManagedConfig,
		ManagedConfigPath:    managedConfigPath,
		CloudConfigBundle:    cloudConfigBundle,
	}, cloudConfigBundle)
	if err != nil {
		return nil, err
	}
	usesLegacySandboxModeOverride, err := sandboxConfigOverridesUseLegacySandboxMode(opts.ConfigOverrides)
	if err != nil {
		return nil, err
	}
	if !sandboxConfigUsesPermissionProfiles(loaded) && !usesLegacySandboxModeOverride {
		if loaded.Values == nil {
			loaded.Values = map[string]any{}
		}
		loaded.Values["sandbox_mode"] = "read-only"
	}
	resolved, err := loaded.ResolveSandboxPermissionProfile(opts.PermissionProfile, opts.CWD)
	if err != nil {
		return nil, err
	}
	return &sandboxRunConfig{
		Config:                    loaded,
		PermissionProfile:         resolved,
		EnvPolicy:                 sandboxEnvPolicyFromConfig(loaded, opts.CWD),
		UseLegacyLandlock:         loaded.FeatureSettings()["use_legacy_landlock"],
		AllowedSymlinkedCodexHome: loaded.AllowedSymlinkedCodexHome(),
	}, nil
}

// sandboxIncludesManagedRequirements mirrors Rust's
// ManagedRequirementsMode::for_profile_invocation: omitting an explicit
// permission profile includes managed requirements, while a profile invocation
// only includes them when --include-managed-config is set.
func sandboxIncludesManagedRequirements(opts *cli.SandboxOptions) bool {
	if opts == nil || strings.TrimSpace(opts.PermissionProfile) == "" {
		return true
	}
	return opts.IncludeManagedConfig
}

func sandboxCloudConfigBundleForRun(ctx context.Context, codexHome string, opts *cli.SandboxOptions) (*config.CloudConfigLoader, error) {
	if opts == nil || strings.TrimSpace(opts.SandboxStateJSON) != "" || !sandboxIncludesManagedRequirements(opts) {
		return nil, nil
	}
	bootstrap, err := config.LoadEffectiveWithOptions(codexHome, &config.EffectiveOptions{
		Profile:              opts.ConfigProfile,
		CWD:                  opts.CWD,
		RawOverrides:         append([]string(nil), opts.ConfigOverrides...),
		IncludeManagedConfig: true,
		ManagedConfigPath:    filepath.Join(codexHome, "managed_config.toml"),
	})
	if err != nil {
		return nil, err
	}
	if bootstrap.RequiresRemoteConfig() {
		return cloudConfigBundleLoaderForRun(ctx, codexHome, bootstrap, nil)
	}
	snapshot, err := auth.NewStoreWithOptions(codexHome, authStoreOptionsFromLoadedConfig(bootstrap)).Load()
	if err != nil {
		return nil, err
	}
	return cloudConfigBundleLoaderForRun(ctx, codexHome, bootstrap, snapshot)
}

// loadEffectiveWithAppliedConfigServer loads the effective configuration with
// an optional managed bundle loader and rejects the run when that bundle was
// fetched from a configuration server other than the one the effective
// requirements select (Rust #56055). A ChatGPT-backed loader carries no
// configuration server, so it only satisfies requirements without one.
func loadEffectiveWithAppliedConfigServer(codexHome string, opts *config.EffectiveOptions, loader *config.CloudConfigLoader) (*config.Config, error) {
	loaded, err := config.LoadEffectiveWithOptions(codexHome, opts)
	if err != nil {
		return nil, err
	}
	var applied *config.ConfigServer
	if loader != nil {
		applied = loader.ConfigServer()
	}
	var required *config.ConfigServer
	if loaded.Requirements != nil {
		required = loaded.Requirements.ConfigServer
	}
	if err := config.ValidateAppliedConfigServer(applied, required); err != nil {
		return nil, err
	}
	return loaded, nil
}

// cloudConfigBundleLoaderForRun builds the ChatGPT-backed cloud config loader
// for a configuration whose managed requirements are already included. It
// leaves the loader unset for non-enterprise identities and limits bootstrap
// requests with the configuration's application network policy.
// anonymousCloudConfigBundleLoaderForRun is the Git-credential path: a
// configured config server resolves without OAuth so workspace policy can be
// applied without opening the OS keyring (Rust #62824), while any other remote
// configuration keeps the shared loader.
func anonymousCloudConfigBundleLoaderForRun(ctx context.Context, codexHome string, bootstrap *config.Config, snapshot *auth.AuthDotJSON) (*config.CloudConfigLoader, error) {
	if bootstrap != nil && bootstrap.RequiresRemoteConfig() {
		return anonymousConfigServerBundleLoader(ctx, codexHome, bootstrap, bootstrap.Requirements.ConfigServer)
	}
	return cloudConfigBundleLoaderForRun(ctx, codexHome, bootstrap, snapshot)
}

func cloudConfigBundleLoaderForRun(ctx context.Context, codexHome string, bootstrap *config.Config, snapshot *auth.AuthDotJSON) (*config.CloudConfigLoader, error) {
	if bootstrap == nil {
		return nil, nil
	}
	// Rust bundle_loader.rs selects a configured customer-hosted config server
	// before consulting ChatGPT plan eligibility.
	if bootstrap.RequiresRemoteConfig() {
		return configServerCloudConfigBundleLoaderForRun(ctx, codexHome, bootstrap, bootstrap.Requirements.ConfigServer)
	}
	if !sandboxCloudConfigEligibleAuth(snapshot) {
		return nil, nil
	}
	authHeaders, err := model.AuthHeadersFromAuth(*snapshot)
	if err != nil {
		return nil, err
	}
	return config.NewCloudConfigLoader(func() (*config.CloudConfigBundle, error) {
		loadCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		// Rust's config manager limits cloud bootstrap with the host's
		// application network policy (the endpoint itself is scoped inside the
		// loader).
		policy := publishApplicationNetworkPolicy(bootstrap)
		return config.LoadCloudConfigBundle(loadCtx, config.CloudConfigFetchOptions{
			CodexHome:          codexHome,
			BaseURL:            bootstrap.ChatGPTBaseURL(),
			ChatGPTUserID:      auth.ChatGPTUserIDFromAuth(snapshot),
			AccountID:          auth.AccountIDFromAuthForRestrictions(snapshot),
			HTTPClient:         codexnetwork.NewHTTPClient(bootstrap.RespectSystemProxyEnabled(), 0),
			FallbackHTTPClient: bootstrapFallbackHTTPClient(bootstrap, 0),
			NetworkPolicy:      &policy,
			Authorize: func(requestCtx context.Context, request *http.Request) error {
				return authHeaders.Apply(requestCtx, request, nil)
			},
		})
	}), nil
}

// bootstrapFallbackHTTPClient returns the system-proxy client used to retry a
// bootstrap GET after the primary route fails to connect. It is nil when the
// primary already respects the system proxy or the fallback feature is off
// (Rust Feature::SystemProxyFallback, #46562).
func bootstrapFallbackHTTPClient(cfg *config.Config, timeout time.Duration) *http.Client {
	if cfg == nil || cfg.RespectSystemProxyEnabled() || !cfg.SystemProxyFallbackEnabled() {
		return nil
	}
	return codexnetwork.NewSystemProxyHTTPClient(timeout)
}

func sandboxCloudConfigEligibleAuth(snapshot *auth.AuthDotJSON) bool {
	if snapshot == nil {
		return false
	}
	switch snapshot.Mode() {
	case "chatgpt", "chatgptAuthTokens", "personal-access-token", "agent-identity":
	default:
		return false
	}
	account := auth.AccountFromAuth(snapshot)
	if account == nil || account.Type != auth.AccountChatGPT {
		return false
	}
	return account.PlanType.IsBusinessLike() ||
		account.PlanType.IsEducationLike() ||
		account.PlanType == auth.PlanEnterprise ||
		account.PlanType == auth.PlanSci ||
		account.PlanType == auth.PlanSciPlus
}

func sandboxEnvPolicyFromConfig(cfg *config.Config, cwd string) *codexexec.EnvPolicy {
	if cfg == nil || cfg.Values == nil {
		return codexexec.EnvPolicyFromShellEnvironmentPolicy(nil, cwd)
	}
	table, _ := cfg.Values["shell_environment_policy"].(map[string]any)
	return codexexec.EnvPolicyFromShellEnvironmentPolicy(table, cwd)
}

func sandboxConfigUsesPermissionProfiles(cfg *config.Config) bool {
	if cfg == nil || cfg.Values == nil {
		return false
	}
	_, ok := cfg.Values["default_permissions"]
	return ok
}

func sandboxConfigOverridesUseLegacySandboxMode(raw []string) (bool, error) {
	overrides, err := config.ParseOverrides(raw)
	if err != nil {
		return false, err
	}
	for _, override := range overrides {
		if override.Path == "sandbox_mode" {
			return true, nil
		}
	}
	return false, nil
}

func environmentMapFromEnviron(environ []string) map[string]string {
	env := make(map[string]string, len(environ))
	for _, entry := range environ {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			continue
		}
		env[name] = value
	}
	return env
}

func envSlice(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for key, value := range env {
		out = append(out, key+"="+value)
	}
	return out
}

func cloneStringMapLocal(values map[string]string) map[string]string {
	out := make(map[string]string, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func runExecpolicy(opts *cli.ExecpolicyOptions, stdout io.Writer) error {
	switch opts.Action {
	case "check":
		output, err := execpolicy.Check(&execpolicy.CheckOptions{
			Rules:                  append([]string(nil), opts.Rules...),
			Command:                append([]string(nil), opts.Command...),
			Pretty:                 opts.Pretty,
			ResolveHostExecutables: opts.ResolveHostExecutables,
		})
		if err != nil {
			return err
		}
		rendered, err := execpolicy.Render(output, opts.Pretty)
		if err != nil {
			return err
		}
		_, err = io.WriteString(stdout, rendered+"\n")
		return err
	default:
		return fmt.Errorf("unknown execpolicy subcommand %s", opts.Action)
	}
}

// runStdioToUDSBridge relays stdio to the app-server control socket. Rust
// #62163 moved this relay out of the standalone `codex-stdio-to-uds` crate and
// dropped the hidden `codex stdio-to-uds` subcommand; `codex app-server proxy`
// is now its only caller.
func runStdioToUDSBridge(socketPath string, stdin io.Reader, stdout io.Writer) error {
	if strings.TrimSpace(socketPath) == "" {
		return errors.New("app-server proxy requires a control socket path")
	}
	return bridgeStdioToUDS(socketPath, stdin, stdout)
}

func isWindowsNamedPipePath(path string) bool {
	path = strings.TrimSpace(path)
	return strings.HasPrefix(strings.ToLower(path), `\\.\pipe\`)
}

func runExecServer(ctx context.Context, opts *cli.ExecServerOptions, root *cli.RootOptions, stdin io.Reader, stdout io.Writer, runOpts *RunOptions) error {
	strictConfig := opts.StrictConfig
	var rootConfigOverrides []string
	if root != nil {
		strictConfig = strictConfig || root.StrictConfig
		rootConfigOverrides = append(rootConfigOverrides, root.ConfigOverrides...)
	}
	// Rust exec_server_command.rs retains exactly one startup value for
	// executor-local config reads: an explicit `features.prefer_mxc`. Parse
	// failures are ignored because config loading below owns error handling
	// (non-strict stdio can proceed without config).
	preferMXC := execServerPreferMXCFromOverrides(rootConfigOverrides)
	environmentConfigReader := execserver.EnvironmentConfigReader(hostconfig.NewReader())
	if strings.TrimSpace(opts.Remote) != "" {
		return runExecServerRemote(ctx, opts, rootConfigOverrides, strictConfig, preferMXC, environmentConfigReader, stdin)
	}
	if forward := strings.TrimSpace(opts.Forward); forward != "" && forward != "forward" {
		// Rust #39249: register an existing WebSocket exec-server as a
		// remote environment and forward complete payloads unchanged.
		environmentID := strings.TrimSpace(opts.EnvironmentID)
		if environmentID == "" {
			environmentID = "forward"
		}
		codexHome := auth.DefaultCodexHome()
		loadedConfig, err := config.LoadEffectiveWithOptions(codexHome, &config.EffectiveOptions{
			RawOverrides:         rootConfigOverrides,
			StrictConfig:         strictConfig,
			IncludeManagedConfig: true,
			ManagedConfigPath:    filepath.Join(codexHome, "managed_config.toml"),
		})
		if err != nil {
			return err
		}
		publishApplicationNetworkPolicy(loadedConfig)
		return execserver.ForwardServer(ctx, &execserver.ForwardOptions{
			ConnectURL:    forward,
			EnvironmentID: environmentID,
			Name:          strings.TrimSpace(opts.Name),
			HTTPClient:    policyHTTPClient(loadedConfig, codexnetwork.NewHTTPClient(loadedConfig.RespectSystemProxyEnabled(), 0)),
		})
	}
	codexHome := auth.DefaultCodexHome()
	loadedConfig, err := config.LoadEffectiveWithOptions(codexHome, &config.EffectiveOptions{
		RawOverrides:         rootConfigOverrides,
		StrictConfig:         strictConfig,
		IncludeManagedConfig: true,
		ManagedConfigPath:    filepath.Join(codexHome, "managed_config.toml"),
	})
	if err != nil {
		return err
	}
	publishApplicationNetworkPolicy(loadedConfig)
	statsigRuntime := startStatsigLaunch(ctx, loadedConfig, codexHome, statsigLaunchExecServer)
	defer finishStatsigHost(context.Background(), statsigRuntime)
	listenURL := opts.Listen
	if !opts.ListenSet {
		listenURL = execserver.DefaultListenURL
	}
	httpClient := policyHTTPClient(loadedConfig, codexnetwork.NewHTTPClient(loadedConfig.RespectSystemProxyEnabled(), 0))
	server := execserver.NewServerWithHTTPClient(httpClient)
	server.SetPreferMXC(preferMXC)
	server.SetAllowedSymlinkedCodexHome(loadedConfig.AllowedSymlinkedCodexHome())
	if executable, err := os.Executable(); err == nil {
		// Rust #61138: the executor's filesystem helper must be able to read the
		// Linux sandbox launcher without granting its parent directory.
		var dispatchPaths *cli.DispatchPaths
		if runOpts != nil && runOpts.DispatchPaths != nil {
			paths := *runOpts.DispatchPaths
			dispatchPaths = &paths
		}
		server.SetCodexLinuxSandboxExe(cli.LinuxSandboxExePath(dispatchPaths, executable))
	}
	// Rust #48568: carry the trusted startup routing flag into the executor's
	// managed network proxy launch (exec-server/src/process_sandbox.rs).
	server.SetProxyPrivateIPsViaUpstream(opts.ProxyPrivateIPsViaUpstream)
	server.SetLinuxSandboxTransparentTCP(opts.LinuxSandboxTransparentTCP)
	server.SetLinuxSandboxPIDNamespace(opts.LinuxSandboxPIDNamespace)
	server.SetTcpUpstreamProxy(opts.TcpUpstreamProxy)
	server.SetEnvironmentConfigReader(environmentConfigReader)
	// Rust #47601: listener authentication gates WebSocket upgrades; the flag
	// combination was already validated against stdio/--remote/forward.
	if opts.WebSocketAuthOptions.Configured() {
		policy, err := appserver.NewWebSocketAuthPolicy(webSocketAuthSettingsFromOptions(opts.WebSocketAuthOptions))
		if err != nil {
			return err
		}
		server.SetWebSocketAuthPolicy(policy)
	}
	return server.ServeTransport(ctx, listenURL, stdin, stdout)
}

// execServerInboundNoiseListen resolves Rust #62325's `--listen ws://IP:PORT`
// with a Noise `--remote`: the executor accepts inbound harness connections
// instead of dialing a rendezvous relay. Without --remote the listener stays
// the plaintext exec-server transport.
func execServerInboundNoiseListen(opts *cli.ExecServerOptions) (string, error) {
	if opts == nil || !opts.ListenSet || strings.TrimSpace(opts.Listen) == "" {
		return "", nil
	}
	if strings.EqualFold(strings.TrimSpace(opts.RemoteTransport), "direct") {
		return "", errors.New("remote --listen requires Noise transport")
	}
	if opts.ForwardBound {
		return "", errors.New("remote --listen cannot be used with forward")
	}
	return execserver.ParseInboundNoiseListenURL(opts.Listen)
}

// execServerForwardURL reports the `exec-server forward --connect` destination.
// Rust's forward mode requires --remote, so the destination rides on the remote
// environment config: every accepted Noise relay stream is bridged to that
// exec-server WebSocket instead of executing locally.
func execServerForwardURL(opts *cli.ExecServerOptions) string {
	if opts == nil || !opts.ForwardBound {
		return ""
	}
	value := strings.TrimSpace(opts.Forward)
	if value == "" || value == "forward" {
		return ""
	}
	return value
}

func runExecServerRemote(ctx context.Context, opts *cli.ExecServerOptions, rootConfigOverrides []string, strictConfig bool, preferMXC *bool, environmentConfigReader execserver.EnvironmentConfigReader, stdin io.Reader) error {
	baseURL := strings.TrimRight(strings.TrimSpace(opts.Remote), "/")
	if baseURL == "" {
		return errors.New("environment registry base URL is required")
	}
	environmentID := strings.TrimSpace(opts.EnvironmentID)
	if environmentID == "" {
		return errors.New("environment id is required for remote exec-server registration")
	}
	inboundListen, err := execServerInboundNoiseListen(opts)
	if err != nil {
		return err
	}
	var registrationBearerHeaders http.Header
	if opts.RegistrationBearerStdin {
		// Rust #59254 reads the fixed bearer before configuration and account
		// resolution, so registration works independently of Codex login.
		headers, err := execserver.RegistrationBearerFromReader(stdin)
		if err != nil {
			return err
		}
		registrationBearerHeaders = headers
	}
	var chatGPTTokenAuth *auth.AuthDotJSON
	stdinAfterToken := stdin
	if opts.ChatGPTTokenStdin {
		if err := validateExecServerCredentialHTTPSURL(baseURL, "ChatGPT token registry"); err != nil {
			return err
		}
		tokenFrame, remaining, err := execserver.ReadChatGPTTokenFromReader(stdin)
		if err != nil {
			return err
		}
		snapshot, err := execServerChatGPTAuthFromToken(tokenFrame, opts.ChatGPTAccountID, opts.ChatGPTAccountIDSet)
		if err != nil {
			return err
		}
		chatGPTTokenAuth = snapshot
		stdinAfterToken = remaining
	}
	var stdinClosed <-chan struct{}
	configContext := ctx
	configCancel := func() {}
	if opts.ExitOnStdinClose && chatGPTTokenAuth != nil {
		stdinClosed = monitorExecServerStdinClose(stdinAfterToken)
		configContext, configCancel = execServerContextWithStdinClose(ctx, stdinClosed)
	}
	defer configCancel()
	codexHome := auth.DefaultCodexHome()
	bootstrapConfig, err := config.LoadEffectiveWithOptions(codexHome, &config.EffectiveOptions{
		RawOverrides:         rootConfigOverrides,
		StrictConfig:         strictConfig,
		IncludeManagedConfig: true,
		ManagedConfigPath:    filepath.Join(codexHome, "managed_config.toml"),
	})
	if err != nil {
		if execServerStdinClosed(stdinClosed) {
			return nil
		}
		return err
	}
	if chatGPTTokenAuth != nil && !execServerChatGPTAuthAllowed(bootstrapConfig, chatGPTTokenAuth) {
		return errors.New("ChatGPT authentication is not permitted for this account")
	}
	var cloudConfigBundle *config.CloudConfigLoader
	var resolved *auth.ResolvedAuth
	if chatGPTTokenAuth != nil {
		cloudConfigBundle, err = managedConfigBundleLoaderForSuppliedAuth(configContext, codexHome, bootstrapConfig, chatGPTTokenAuth)
		if err != nil {
			if execServerStdinClosed(stdinClosed) {
				return nil
			}
			return err
		}
	} else if !opts.ExecutorCredentialStdin && !opts.UseAgentIdentityAuth && !opts.AWSSigV4 && !opts.RegistrationBearerStdin {
		if bootstrapConfig.RequiresRemoteConfig() {
			cloudConfigBundle, err = cloudConfigBundleLoaderForRun(configContext, codexHome, bootstrapConfig, nil)
			if err != nil {
				return err
			}
		} else {
			storeOptions := authStoreOptionsFromLoadedConfig(bootstrapConfig)
			resolved, err = auth.NewStoreWithOptions(codexHome, storeOptions).Resolve()
			if err != nil {
				return err
			}
			if resolved != nil {
				cloudConfigBundle, err = cloudConfigBundleLoaderForRun(configContext, codexHome, bootstrapConfig, &resolved.Auth)
				if err != nil {
					return err
				}
			}
		}
	}
	loadedConfig, err := loadEffectiveWithAppliedConfigServer(codexHome, &config.EffectiveOptions{
		RawOverrides:         rootConfigOverrides,
		StrictConfig:         strictConfig,
		IncludeManagedConfig: true,
		ManagedConfigPath:    filepath.Join(codexHome, "managed_config.toml"),
		CloudConfigBundle:    cloudConfigBundle,
	}, cloudConfigBundle)
	if err != nil {
		if execServerStdinClosed(stdinClosed) {
			return nil
		}
		return err
	}
	publishApplicationNetworkPolicy(loadedConfig)
	var statsigRuntime *statsig.Runtime
	if !opts.ForwardBound {
		statsigRuntime = startStatsigLaunch(ctx, loadedConfig, codexHome, statsigLaunchRemoteExecutor)
	}
	defer finishStatsigHost(context.Background(), statsigRuntime)
	if chatGPTTokenAuth != nil {
		headers, err := execServerRemoteAuthHeaders(chatGPTTokenAuth)
		if err != nil {
			return err
		}
		cfg := (execserver.RemoteEnvironmentConfig{
			BaseURL:                    baseURL,
			EnvironmentID:              environmentID,
			ForwardURL:                 execServerForwardURL(opts),
			Name:                       strings.TrimSpace(opts.Name),
			AuthHeaders:                headers,
			HTTPClient:                 policyHTTPClient(loadedConfig, codexnetwork.NewHTTPClient(loadedConfig.RespectSystemProxyEnabled(), 0)),
			PreferMXC:                  preferMXC,
			ProxyPrivateIPsViaUpstream: opts.ProxyPrivateIPsViaUpstream,
			LinuxSandboxTransparentTCP: opts.LinuxSandboxTransparentTCP,
			LinuxSandboxPIDNamespace:   opts.LinuxSandboxPIDNamespace,
			TcpUpstreamProxy:           opts.TcpUpstreamProxy,
			EnvironmentConfigReader:    environmentConfigReader,
			AllowedSymlinkedCodexHome:  loadedConfig.AllowedSymlinkedCodexHome(),
			InboundListen:              inboundListen,
		}).WithRegistryBearerRedaction()
		runErr := execserver.RunRemoteEnvironment(configContext, cfg)
		if execServerStdinClosed(stdinClosed) {
			return nil
		}
		return runErr
	}
	if opts.RegistrationBearerStdin {
		// Rust #59254: a supplied registration bearer uses scoped executor
		// credential mode while keeping the usual local configuration and
		// plugins. WithExecutorCredentialAuth enforces HTTPS-or-loopback and
		// rejects the direct transport.
		scoped, err := (execserver.RemoteEnvironmentConfig{
			BaseURL:                    baseURL,
			EnvironmentID:              environmentID,
			ForwardURL:                 execServerForwardURL(opts),
			Name:                       strings.TrimSpace(opts.Name),
			AuthHeaders:                registrationBearerHeaders,
			HTTPClient:                 policyHTTPClient(loadedConfig, codexnetwork.NewHTTPClient(loadedConfig.RespectSystemProxyEnabled(), 0)),
			PreferMXC:                  preferMXC,
			ProxyPrivateIPsViaUpstream: opts.ProxyPrivateIPsViaUpstream,
			LinuxSandboxTransparentTCP: opts.LinuxSandboxTransparentTCP,
			LinuxSandboxPIDNamespace:   opts.LinuxSandboxPIDNamespace,
			TcpUpstreamProxy:           opts.TcpUpstreamProxy,
			EnvironmentConfigReader:    environmentConfigReader,
			AllowedSymlinkedCodexHome:  loadedConfig.AllowedSymlinkedCodexHome(),
			InboundListen:              inboundListen,
		}).WithExecutorCredentialAuth()
		if err != nil {
			return err
		}
		return runExecServerRemoteWithParentLifetime(ctx, stdin, opts.ExitOnStdinClose, scoped)
	}
	if strings.EqualFold(strings.TrimSpace(opts.RemoteTransport), "direct") {
		if opts.ForwardBound {
			// Rust rejects forwarding on the Direct transport before startup.
			return errors.New("direct exec-server transport does not support forwarding")
		}
		// Rust #42781: the direct transport registers `direct_jsonrpc_v1` and
		// signs both the registry request and the WebSocket handshake instead of
		// using the registry's account credential.
		return runExecServerRemoteWithDirectTransport(ctx, opts, loadedConfig, baseURL, environmentID, preferMXC, environmentConfigReader, stdin)
	}
	if opts.ExecutorCredentialStdin {
		// Rust #54434: the scoped credential pipe replaces account
		// authentication and workload identity, and it owns the parent
		// lifetime, so this branch returns before the account store is read.
		return runExecServerRemoteWithExecutorCredential(ctx, opts, loadedConfig, baseURL, environmentID, preferMXC, environmentConfigReader, inboundListen, stdin)
	}
	if opts.UseAgentIdentityAuth {
		accessToken := strings.TrimSpace(os.Getenv(auth.CodexAccessTokenEnv))
		if accessToken == "" {
			return errors.New("CODEX_ACCESS_TOKEN is required when --use-agent-identity-auth is set")
		}
		headers := http.Header{}
		headers.Set("Authorization", "Bearer "+accessToken)
		return runExecServerRemoteWithParentLifetime(ctx, stdin, opts.ExitOnStdinClose, execserver.RemoteEnvironmentConfig{
			BaseURL:                    baseURL,
			EnvironmentID:              environmentID,
			ForwardURL:                 execServerForwardURL(opts),
			Name:                       strings.TrimSpace(opts.Name),
			AuthHeaders:                headers,
			HTTPClient:                 policyHTTPClient(loadedConfig, codexnetwork.NewHTTPClient(loadedConfig.RespectSystemProxyEnabled(), 0)),
			PreferMXC:                  preferMXC,
			ProxyPrivateIPsViaUpstream: opts.ProxyPrivateIPsViaUpstream,
			LinuxSandboxTransparentTCP: opts.LinuxSandboxTransparentTCP,
			LinuxSandboxPIDNamespace:   opts.LinuxSandboxPIDNamespace,
			TcpUpstreamProxy:           opts.TcpUpstreamProxy,
			EnvironmentConfigReader:    environmentConfigReader,
			AllowedSymlinkedCodexHome:  loadedConfig.AllowedSymlinkedCodexHome(),
			InboundListen:              inboundListen,
		})
	}
	storeOptions := authStoreOptionsFromLoadedConfig(loadedConfig)
	if resolved == nil {
		resolved, err = auth.NewStoreWithOptions(codexHome, storeOptions).Resolve()
		if err != nil {
			return err
		}
	}
	if resolved == nil {
		return errors.New("remote exec-server registration requires ChatGPT authentication or API key authentication; run `codex login` or set CODEX_API_KEY")
	}
	mode := resolved.Auth.BackendMode()
	// Rust #58251 restricts remote executor auth to the modes
	// load_exec_server_remote_auth_provider supports.
	if mode != "chatgpt" && mode != "api-key" && mode != "personal-access-token" {
		return errors.New("remote exec-server registration requires ChatGPT authentication or API key authentication; Agent Identity auth requires --use-agent-identity-auth")
	}
	if mode == "api-key" {
		if err := validateExecServerAPIKeyRemoteHost(baseURL); err != nil {
			return err
		}
	}
	headers, err := execServerRemoteAuthHeaders(&resolved.Auth)
	if err != nil {
		return err
	}
	registryHTTPClient := policyHTTPClient(loadedConfig, codexnetwork.NewHTTPClient(loadedConfig.RespectSystemProxyEnabled(), 0))
	var resolveHeaders func(context.Context) (http.Header, error)
	var refreshAfterUnauthorized func(context.Context, http.Header) bool
	if mode == "chatgpt" || mode == "personal-access-token" || resolved.Source == auth.WorkloadIdentitySource {
		// Rust #55987: ChatGPT and workload identity auth use the live
		// auth-provider path rather than one-time static headers, so registry
		// requests (Rust #38610) resolve managed credentials asynchronously,
		// refresh proactively, and recover once from a rejected credential.
		var expected *auth.AuthDotJSON
		if mode != "api-key" && resolved.Source != auth.WorkloadIdentitySource {
			// Pin the executor's credential owner; later rotations must keep it
			// (Rust #58251 chatgpt_auth_provider).
			expected = &resolved.Auth
		}
		liveAuth := newExecServerRegistryAuth(codexHome, storeOptions, registryHTTPClient, expected)
		resolveHeaders = liveAuth.ResolveAuthHeaders
		refreshAfterUnauthorized = liveAuth.RefreshAfterUnauthorized
	}
	return runExecServerRemoteWithParentLifetime(ctx, stdin, opts.ExitOnStdinClose, execserver.RemoteEnvironmentConfig{
		BaseURL:                    baseURL,
		EnvironmentID:              environmentID,
		ForwardURL:                 execServerForwardURL(opts),
		Name:                       strings.TrimSpace(opts.Name),
		AuthHeaders:                headers,
		ResolveAuthHeaders:         resolveHeaders,
		RefreshAfterUnauthorized:   refreshAfterUnauthorized,
		HTTPClient:                 registryHTTPClient,
		PreferMXC:                  preferMXC,
		ProxyPrivateIPsViaUpstream: opts.ProxyPrivateIPsViaUpstream,
		LinuxSandboxTransparentTCP: opts.LinuxSandboxTransparentTCP,
		LinuxSandboxPIDNamespace:   opts.LinuxSandboxPIDNamespace,
		TcpUpstreamProxy:           opts.TcpUpstreamProxy,
		EnvironmentConfigReader:    environmentConfigReader,
		AllowedSymlinkedCodexHome:  loadedConfig.AllowedSymlinkedCodexHome(),
		InboundListen:              inboundListen,
	})
}

// runExecServerRemoteWithDirectTransport mirrors Rust #42781's direct remote
// executor: the registry and handshake authenticate with AWS SigV4, so the
// account store is never consulted.
func runExecServerRemoteWithDirectTransport(
	ctx context.Context,
	opts *cli.ExecServerOptions,
	loadedConfig *config.Config,
	baseURL string,
	environmentID string,
	preferMXC *bool,
	environmentConfigReader execserver.EnvironmentConfigReader,
	stdin io.Reader,
) error {
	signer, err := execServerDirectSigner(opts)
	if err != nil {
		return err
	}
	return runExecServerRemoteWithParentLifetime(ctx, stdin, opts.ExitOnStdinClose, execserver.RemoteEnvironmentConfig{
		BaseURL:                    baseURL,
		EnvironmentID:              environmentID,
		ForwardURL:                 execServerForwardURL(opts),
		Name:                       strings.TrimSpace(opts.Name),
		Transport:                  execserver.RemoteTransportDirect,
		DirectSigner:               signer,
		HTTPClient:                 policyHTTPClient(loadedConfig, codexnetwork.NewHTTPClient(loadedConfig.RespectSystemProxyEnabled(), 0)),
		PreferMXC:                  preferMXC,
		ProxyPrivateIPsViaUpstream: opts.ProxyPrivateIPsViaUpstream,
		LinuxSandboxTransparentTCP: opts.LinuxSandboxTransparentTCP,
		LinuxSandboxPIDNamespace:   opts.LinuxSandboxPIDNamespace,
		TcpUpstreamProxy:           opts.TcpUpstreamProxy,
		EnvironmentConfigReader:    environmentConfigReader,
		AllowedSymlinkedCodexHome:  loadedConfig.AllowedSymlinkedCodexHome(),
	})
}

// execServerDirectSigner mirrors Rust cli/src/exec_server_auth.rs
// `aws_sigv4_auth_provider`: an explicit profile wins over the default
// credential chain, blank profile/region values are ignored, and every request
// is signed with the AWS SDK's SigV4 signer.
func execServerDirectSigner(opts *cli.ExecServerOptions) (execserver.DirectHandshakeSigner, error) {
	if opts == nil || !opts.AWSSigV4 {
		return nil, nil
	}
	context, err := auth.LoadAWSAuthContext(&auth.AWSAuthConfig{
		Profile: strings.TrimSpace(opts.AWSProfile),
		Region:  strings.TrimSpace(opts.AWSRegion),
		Service: strings.TrimSpace(opts.AWSService),
	})
	if err != nil {
		return nil, err
	}
	return &execServerSigV4Signer{context: context}, nil
}

type execServerSigV4Signer struct {
	context *auth.AWSAuthContext
}

func (s *execServerSigV4Signer) SignRequest(ctx context.Context, method string, rawURL string, headers http.Header, body []byte) (string, http.Header, error) {
	if s == nil || s.context == nil {
		return "", nil, errors.New("AWS SigV4 signing context is required")
	}
	signed, err := s.context.Sign(&auth.AWSAuthRequestToSign{
		Method:  method,
		URL:     rawURL,
		Headers: headers,
		Body:    body,
	})
	if err != nil {
		// Rust maps retryable credential provider failures to
		// AuthError::Transient and everything else to AuthError::Build.
		if auth.IsAWSAuthRetryable(err) {
			return "", nil, fmt.Errorf("%w: %v", execserver.ErrDirectSigningTransient, err)
		}
		return "", nil, fmt.Errorf("%w: %v", codexapi.ErrAuthBuild, err)
	}
	return signed.URL, signed.Headers, nil
}

// runExecServerRemoteWithExecutorCredential mirrors Rust #54434's scoped mode
// (cli/src/exec_server_command.rs, `--executor-credential-stdin`): the registry
// credential arrives as rotating frames on the parent's stdin, the registry URL
// must be HTTPS or loopback HTTP, and the executor stops as soon as the pipe
// closes.
//
// Rust additionally skips the configured telemetry exporters in this mode
// (`telemetry_config = (!executor_credential_stdin).then_some(&config)`) and
// disables workload identity. The Go `codex exec-server` path never initializes
// OTel exporters from config and never reads the account store here, so both
// hold by construction.
func runExecServerRemoteWithExecutorCredential(
	ctx context.Context,
	opts *cli.ExecServerOptions,
	loadedConfig *config.Config,
	baseURL string,
	environmentID string,
	preferMXC *bool,
	environmentConfigReader execserver.EnvironmentConfigReader,
	inboundListen string,
	stdin io.Reader,
) error {
	pipe := execserver.NewExecutorCredentialPipe(environmentID, stdin)
	if err := pipe.WaitForInitial(ctx); err != nil {
		return err
	}
	cfg := execserver.RemoteEnvironmentConfig{
		BaseURL:                  baseURL,
		EnvironmentID:            environmentID,
		ForwardURL:               execServerForwardURL(opts),
		Name:                     strings.TrimSpace(opts.Name),
		ResolveAuthHeaders:       pipe.ResolveAuthHeaders,
		RefreshAfterUnauthorized: pipe.RefreshAfterUnauthorized,
		HTTPClient:               policyHTTPClient(loadedConfig, codexnetwork.NewHTTPClient(loadedConfig.RespectSystemProxyEnabled(), 0)),
		// Rust's `http_direct` pool is built with the legacy direct proxy rules:
		// a loopback HTTP registry must never receive the credential through a
		// system proxy, so the scoped request uses a proxy-free client.
		DirectHTTPClient:           policyHTTPClient(loadedConfig, codexnetwork.NewHTTPClient(false, 0)),
		PreferMXC:                  preferMXC,
		ProxyPrivateIPsViaUpstream: opts.ProxyPrivateIPsViaUpstream,
		LinuxSandboxTransparentTCP: opts.LinuxSandboxTransparentTCP,
		LinuxSandboxPIDNamespace:   opts.LinuxSandboxPIDNamespace,
		TcpUpstreamProxy:           opts.TcpUpstreamProxy,
		EnvironmentConfigReader:    environmentConfigReader,
		AllowedSymlinkedCodexHome:  loadedConfig.AllowedSymlinkedCodexHome(),
		InboundListen:              inboundListen,
	}
	scoped, err := cfg.WithExecutorCredentialAuth()
	if err != nil {
		return err
	}
	runCtx, cancel := execServerCredentialParentContext(ctx, pipe)
	defer cancel()
	runErr := execserver.RunRemoteEnvironment(runCtx, scoped)
	// Rust reports a failed credential pipe after the run rather than masking it
	// with the shutdown that pipe failure caused.
	if pipeErr := pipe.CheckPipeFailure(); pipeErr != nil {
		return pipeErr
	}
	return runErr
}

// execServerCredentialParentContext is Rust's
// `ParentLifetime::MonitoredStdin(parent_closed)`: the credential pipe closing
// means the parent went away, so the executor stops with it.
func execServerCredentialParentContext(ctx context.Context, pipe *execserver.ExecutorCredentialPipe) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-pipe.ParentClosed():
			cancel()
		case <-runCtx.Done():
		}
	}()
	return runCtx, cancel
}

func runExecServerRemoteWithParentLifetime(ctx context.Context, stdin io.Reader, exitOnStdinClose bool, cfg execserver.RemoteEnvironmentConfig) error {
	if !exitOnStdinClose {
		return execserver.RunRemoteEnvironment(ctx, cfg)
	}
	runCtx, cancel := execServerRemoteParentContext(ctx, stdin)
	defer cancel()
	return execserver.RunRemoteEnvironment(runCtx, cfg)
}

// execServerPreferMXCFromOverrides extracts the explicit CLI sandbox preference
// from `-c features.prefer_mxc=<bool>` startup overrides, mirroring Rust
// exec_server_command.rs. Unparsable overrides or a non-boolean value yield nil
// so the executor reports no startup preference instead of guessing.
func execServerPreferMXCFromOverrides(rawOverrides []string) *bool {
	if len(rawOverrides) == 0 {
		return nil
	}
	overrides, err := config.ParseOverrides(rawOverrides)
	if err != nil {
		return nil
	}
	layer := config.BuildCLIOverridesLayer(overrides)
	features, ok := layer["features"].(map[string]any)
	if !ok {
		return nil
	}
	value, ok := features["prefer_mxc"].(bool)
	if !ok {
		return nil
	}
	retained := value
	return &retained
}

func execServerRemoteParentContext(ctx context.Context, stdin io.Reader) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	go func() {
		if stdin != nil {
			_, _ = io.Copy(io.Discard, stdin)
		}
		cancel()
	}()
	return runCtx, cancel
}

func execServerRemoteAuthHeaders(snapshot *auth.AuthDotJSON) (http.Header, error) {
	headers := http.Header{}
	if snapshot == nil {
		return headers, errors.New("remote exec-server registration requires ChatGPT authentication or API key authentication; run `codex login` or set CODEX_API_KEY")
	}
	switch snapshot.BackendMode() {
	case "api-key":
		apiKey := strings.TrimSpace(snapshot.OpenAIAPIKey)
		if apiKey == "" {
			return headers, errors.New("remote exec-server registration requires ChatGPT authentication or API key authentication; run `codex login` or set CODEX_API_KEY")
		}
		headers.Set("Authorization", "Bearer "+apiKey)
	case "chatgpt":
		accessToken := remoteAuthTokenString(snapshot, "access_token")
		if accessToken == "" {
			return headers, errors.New("remote exec-server registration requires ChatGPT authentication or API key authentication; run `codex login` or set CODEX_API_KEY")
		}
		headers.Set("Authorization", "Bearer "+accessToken)
		if accountID := auth.AccountIDFromAuthForRestrictions(snapshot); accountID != "" {
			headers.Set("ChatGPT-Account-ID", accountID)
		}
	case "personal-access-token":
		token := strings.TrimSpace(snapshot.PersonalAccessToken)
		if token == "" {
			return headers, errors.New("remote exec-server registration requires ChatGPT authentication or API key authentication; run `codex login` or set CODEX_API_KEY")
		}
		headers.Set("Authorization", "Bearer "+token)
		if accountID := auth.AccountIDFromAuthForRestrictions(snapshot); accountID != "" {
			headers.Set("ChatGPT-Account-ID", accountID)
		}
	default:
		return headers, errors.New("remote exec-server registration requires ChatGPT authentication or API key authentication; Agent Identity auth requires --use-agent-identity-auth")
	}
	return headers, nil
}

func validateExecServerAPIKeyRemoteHost(baseURL string) error {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return fmt.Errorf("invalid remote exec-server registration URL: %w", err)
	}
	host := parsed.Hostname()
	if strings.TrimSpace(host) == "" {
		return errors.New("remote exec-server registration URL must include a host")
	}
	isLoopback := strings.EqualFold(host, "localhost")
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		isLoopback = true
	}
	lowerHost := strings.ToLower(host)
	isOpenAIHost := lowerHost == "openai.com" || lowerHost == "openai.org" ||
		strings.HasSuffix(lowerHost, ".openai.com") || strings.HasSuffix(lowerHost, ".openai.org")
	isAllowed := false
	switch parsed.Scheme {
	case "https":
		isAllowed = isLoopback || isOpenAIHost
	case "http":
		isAllowed = isLoopback
	}
	if !isAllowed {
		return errors.New("remote exec-server API-key authentication is restricted to HTTPS openai.com and openai.org hosts and subdomains or loopback hosts")
	}
	return nil
}

func writeFileCreatingParent(path string, data []byte) error {
	dir := filepath.Dir(path)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	return os.WriteFile(path, data, 0o600)
}

// defaultChatGPTBackendBaseURL is Rust's production chatgpt_base_url.
const defaultChatGPTBackendBaseURL = "https://chatgpt.com/backend-api"

// runApply mirrors Rust run_apply_command: load the effective config, resolve
// ChatGPT auth, fetch the task turn from the backend and apply its PR diff with
// `git apply --3way`.
func runApply(ctx context.Context, opts cli.ApplyOptions, root cli.RootOptions, stdout io.Writer) error {
	codexHome := auth.DefaultCodexHome()
	overrides := append(append([]string(nil), root.ConfigOverrides...), opts.ConfigOverrides...)
	loaded, err := config.LoadEffectiveWithOptions(codexHome, &config.EffectiveOptions{
		RawOverrides:         overrides,
		IncludeManagedConfig: true,
	})
	if err != nil {
		return err
	}
	storeOptions := auth.StoreOptionsFromConfig(loaded.CLIAuthCredentialsStoreMode(), loaded.SecretAuthStorageEnabled())
	resolved, err := auth.NewStoreWithOptions(codexHome, storeOptions).Resolve()
	if err != nil {
		return err
	}
	if resolved == nil {
		return errors.New("ChatGPT auth not available")
	}
	authHeaders, err := model.AuthHeadersFromAuth(resolved.Auth)
	if err != nil {
		return err
	}
	switch resolved.Auth.Mode() {
	case "chatgpt", "chatgptAuthTokens":
	default:
		return errors.New("ChatGPT backend requests require Codex backend auth")
	}
	if strings.TrimSpace(authHeaders.Headers.Get("ChatGPT-Account-ID")) == "" {
		return errors.New("ChatGPT account ID not available, please re-run `codex login`")
	}
	baseURL := firstNonEmptyLocal(
		cloudConfigStringValue(loaded.Values, "chatgpt_base_url"),
		defaultChatGPTBackendBaseURL,
	)
	baseURL, err = chatgptapi.ValidateChatGPTBaseURL(baseURL)
	if err != nil {
		return err
	}
	client := chatgptapi.NewCloudClientWithoutRedirects(&chatgptapi.CloudClientOptions{
		BaseURL:     baseURL,
		Headers:     authHeaders.Headers,
		RuntimeAuth: runtimeAuthProviderForCloud(codexHome, loaded, baseURL),
	})
	task, err := chatgptapi.GetTask(ctx, client, opts.TaskID)
	if err != nil {
		return err
	}
	if err := applyTaskDiff(ctx, task, root.Shared.CWD); err != nil {
		return err
	}
	_, err = io.WriteString(stdout, "Successfully applied diff\n")
	return err
}

// applyTaskDiff applies Rust apply_diff_from_task: the current diff turn must
// carry a `pr` output item, and a non-zero `git apply` exit reports the
// applied/skipped/conflicted counts with the command output.
func applyTaskDiff(ctx context.Context, task *chatgptapi.GetTaskResponse, cwd string) error {
	if task == nil || task.CurrentDiffTaskTurn == nil {
		return errors.New("No diff turn found")
	}
	diff := ""
	for _, item := range task.CurrentDiffTaskTurn.OutputItems {
		if item.Kind != "pr" || item.OutputDiff == nil || item.OutputDiff.Diff == nil {
			continue
		}
		diff = *item.OutputDiff.Diff
		break
	}
	if diff == "" {
		return errors.New("No PR output item found")
	}
	if strings.TrimSpace(cwd) == "" {
		cwd = "."
	}
	result, err := gitutils.ApplyPatch(&gitutils.ApplyRequest{CWD: cwd, Diff: diff})
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("Git apply failed (applied=%d, skipped=%d, conflicts=%d)\nstdout:\n%s\nstderr:\n%s",
			len(result.AppliedPaths), len(result.SkippedPaths), len(result.ConflictedPaths), result.Stdout, result.Stderr)
	}
	_ = ctx
	return nil
}

// indexedRolloutPathsForMigration reads the state database's thread index so a
// selected-thread migration can skip unrelated rollout headers (Rust #57483).
// The read is best effort: an unavailable or busy database leaves the index
// empty, and then every candidate rollout header is inspected.
func indexedRolloutPathsForMigration(codexHome string) []rollout.MigrationIndexedRollout {
	rows, err := state.ReadThreadRolloutPaths(context.Background(), codexHome)
	if err != nil || len(rows) == 0 {
		return nil
	}
	indexed := make([]rollout.MigrationIndexedRollout, 0, len(rows))
	for _, row := range rows {
		indexed = append(indexed, rollout.MigrationIndexedRollout{
			ThreadID:    row.ThreadID,
			RolloutPath: row.RolloutPath,
		})
	}
	return indexed
}

func runMigrateRollouts(opts cli.MigrateRolloutsOptions, root cli.RootOptions, stdout io.Writer, stderr io.Writer) error {
	codexHome := auth.DefaultCodexHome()
	progress := newMigrationProgress(opts.Apply, opts.JSON, stderr)
	progress.begin()
	// Mirrors Rust: an apply run measures thread storage before migrating so the
	// human report can show how much the paginated history freed or added.
	var threadStorageBefore *uint64
	threadHistoryDBPath := ""
	if opts.Apply && !opts.JSON {
		if path, pathErr := migrationThreadHistoryDBPath(codexHome); pathErr == nil {
			threadHistoryDBPath = path
			if bytes, bytesErr := migrationThreadStorageBytes(codexHome, path); bytesErr == nil {
				threadStorageBefore = &bytes
			}
		}
	}
	if opts.Apply {
		// Mirrors Rust: an apply run initializes local thread metadata (including
		// its rollout index) before scanning, so the state index can prune
		// rollouts that provably belong to unselected threads.
		if err := initializeMigrateRolloutsState(codexHome); err != nil {
			return fmt.Errorf("failed to initialize local thread metadata: %w", err)
		}
	}
	report, err := rollout.MigrateRollouts(codexHome, rollout.MigrationOptions{
		Apply:           opts.Apply,
		ThreadIDs:       opts.Threads,
		MaxMibPerSecond: opts.MaxMibPerSecond,
		IndexedRollouts: indexedRolloutPathsForMigration(codexHome),
		Progress:        progress.update,
	})
	progress.finish()
	if err != nil {
		return err
	}
	var projectionDB *sql.DB
	if opts.Apply {
		// Mirrors Rust migrate_one_rollout: after publishing the paginated
		// rollout, materialize its SQLite thread-history projection so the
		// app-server reads it from the durable projection rather than
		// re-projecting on demand. The rollout package stays storage-only;
		// the projection lives here to avoid an import cycle. The handle stays
		// open across the storage measurement below, like Rust's thread store,
		// so an uncheckpointed write-ahead log still counts toward the report.
		projectionDB, err = openMigratedRolloutProjection(codexHome, report)
		if err != nil {
			return err
		}
		if err := projectMigratedRolloutsIn(projectionDB, report); err != nil {
			if projectionDB != nil {
				_ = projectionDB.Close()
			}
			return err
		}
	}
	var threadStorage *[2]uint64
	if threadStorageBefore != nil {
		if after, bytesErr := migrationThreadStorageBytes(codexHome, threadHistoryDBPath); bytesErr == nil {
			threadStorage = &[2]uint64{*threadStorageBefore, after}
		}
	}
	if projectionDB != nil {
		_ = projectionDB.Close()
	}
	if opts.JSON {
		data, marshalErr := rollout.RenderJSONReport(report)
		if marshalErr != nil {
			return marshalErr
		}
		_, err = stdout.Write(append(data, '\n'))
		if err != nil {
			return err
		}
	} else {
		printMigrateRolloutsHumanReport(report, opts, progress.elapsed(), threadStorage, stdout)
	}
	for _, outcome := range report.Outcomes {
		if outcome.Status == rollout.MigrationStatusFailed {
			return &ExitError{Code: 1, Message: "one or more rollout migrations failed", Silent: true}
		}
	}
	return nil
}
func printMigrateRolloutsHumanReport(report *rollout.MigrationReport, opts cli.MigrateRolloutsOptions, elapsed time.Duration, threadStorage *[2]uint64, stdout io.Writer) {
	counts := migrationCounts{}
	for _, outcome := range report.Outcomes {
		counts.observe(outcome.Status)
	}
	completion := "Scan complete"
	label := "eligible"
	counted := counts.eligible
	if opts.Apply {
		completion = "Migration complete"
		label = "migrated"
		counted = counts.migrated
	}
	fmt.Fprintf(stdout, "%s in %s.\n", completion, formatMigrationElapsed(elapsed))
	fmt.Fprintf(stdout, "Scanned %d rollout(s): %d %s, %d already paginated, %d skipped (%d empty, %d busy), %d failed.\n",
		len(report.Outcomes),
		counted,
		label,
		counts.alreadyPaginated,
		counts.skipped(),
		counts.skippedEmpty,
		counts.skippedBusy,
		counts.failed,
	)
	if threadStorage != nil {
		fmt.Fprintf(stdout, "Disk used for thread storage: %s -> %s\n", formatMigrationBytes(threadStorage[0]), formatMigrationBytes(threadStorage[1]))
	}
	if !opts.Apply && counts.eligible > 0 {
		fmt.Fprintln(stdout, "Run `codex migrate-rollouts --apply` to migrate eligible sessions.")
	}
	if opts.Verbose {
		for _, outcome := range report.Outcomes {
			printMigrateRolloutsOutcome(outcome, stdout)
		}
		return
	}
	exceptions := make([]rollout.MigrationOutcome, 0, len(report.Outcomes))
	for _, outcome := range report.Outcomes {
		if outcome.Status == rollout.MigrationStatusSkippedBusy || outcome.Status == rollout.MigrationStatusFailed {
			exceptions = append(exceptions, outcome)
		}
	}
	if len(exceptions) == 0 {
		return
	}
	fmt.Fprintln(stdout)
	shown := len(exceptions)
	if shown > migrationMaxExceptionDetails {
		shown = migrationMaxExceptionDetails
	}
	for _, outcome := range exceptions[:shown] {
		printMigrateRolloutsOutcome(outcome, stdout)
	}
	if len(exceptions) > migrationMaxExceptionDetails {
		fmt.Fprintf(stdout, "... and %d more; rerun with --json for the complete report.\n", len(exceptions)-migrationMaxExceptionDetails)
	}
}

func printMigrateRolloutsOutcome(outcome rollout.MigrationOutcome, stdout io.Writer) {
	threadID := "unknown"
	if outcome.ThreadID != nil && strings.TrimSpace(*outcome.ThreadID) != "" {
		threadID = strings.TrimSpace(*outcome.ThreadID)
	}
	if outcome.Message != nil {
		fmt.Fprintf(stdout, "%s\t%s\t%s\n", rollout.FormatOutcomeStatus(outcome.Status), threadID, *outcome.Message)
	} else {
		fmt.Fprintf(stdout, "%s\t%s\n", rollout.FormatOutcomeStatus(outcome.Status), threadID)
	}
}

func runAppServer(ctx context.Context, opts cli.AppServerOptions, root *cli.RootOptions, stdout io.Writer, stderr io.Writer, stdin io.Reader) error {
	if opts.PrintStartupConfig || opts.StartupOAuth {
		if len(opts.Subcommand) > 0 {
			// clap parses the subcommand, so the flag reaches Rust's runtime
			// check instead of an argument diagnostic.
			return errors.New("startup configuration modes cannot run a subcommand")
		}
		if opts.StartupOAuth {
			return serveAppServerStartupOAuth(ctx, opts, root, stdin, stdout)
		}
		return printAppServerStartupConfig(opts, root, stdout)
	}
	if len(opts.Subcommand) > 0 {
		switch opts.Subcommand[0] {
		case "daemon":
			return runAppServerDaemon(ctx, opts.Daemon, opts.AnalyticsDefaultEnabled, root, stdout, stderr, stdin)
		case "proxy":
			socketPath := opts.Proxy.SocketPath
			if socketPath == "" {
				socketPath = appserver.AppServerControlSocketPath(auth.DefaultCodexHome())
			}
			return runStdioToUDSBridge(socketPath, stdin, stdout)
		case "generate-ts":
			if err := appserver.GenerateTypeScript(&appserver.SchemaGenerateOptions{
				OutDir:       opts.Generate.OutDir,
				Prettier:     opts.Generate.Prettier,
				Experimental: opts.Generate.Experimental,
			}); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "Wrote app-server TypeScript protocol bindings to %s\n", opts.Generate.OutDir)
			return nil
		case "generate-json-schema":
			if err := appserver.GenerateJSONSchema(&appserver.SchemaGenerateOptions{
				OutDir:       opts.Generate.OutDir,
				Experimental: opts.Generate.Experimental,
			}); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "Wrote app-server JSON Schema bundle to %s\n", opts.Generate.OutDir)
			return nil
		case "generate-internal-json-schema":
			if err := appserver.GenerateJSONSchema(&appserver.SchemaGenerateOptions{
				OutDir:   opts.Generate.OutDir,
				Internal: true,
			}); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "Wrote internal app-server JSON Schema artifacts to %s\n", opts.Generate.OutDir)
			return nil
		default:
			return fmt.Errorf("unknown app-server subcommand %s", opts.Subcommand[0])
		}
	}
	if err := validateAppServerOverrides(opts, root); err != nil {
		return err
	}
	serverCtx, cancelServer := context.WithCancel(ctx)
	defer cancelServer()
	codexHome := auth.DefaultCodexHome()
	loadedConfig, err := loadAppServerConfig(codexHome, opts, root)
	if err != nil {
		return err
	}
	requirements, err := appServerRequirements(codexHome, loadedConfig)
	if err != nil {
		return err
	}
	remoteControlDisabledByRequirements := appServerRemoteControlDisabledByRequirements(requirements)
	runtimeOptions, err := appServerRuntimeOptionsFromCLI(opts, loadedConfig)
	if err != nil {
		return err
	}
	// The app-server owns one policy pair for its lifetime (Rust
	// ConfigManager::with_embedded_network_policy). Caller-provided transports
	// and the router publish into the same controllers, so a requirements
	// reload or failure reaches clients that already exist.
	networkOwner := config.NewEmbeddedNetworkPolicy()
	if err := networkOwner.LoadLocal(codexHome); err != nil {
		slog.Warn("failed to load local application network requirements", "error", err)
	}
	networkOwner.Activate(loadedConfig)
	runtimeOptions.EmbeddedNetworkPolicy = networkOwner
	statsigRuntime := startStatsigLaunch(ctx, loadedConfig, codexHome, statsigLaunchAppServer)
	defer finishStatsigHost(context.Background(), statsigRuntime)
	// Rust Config.cwd is the app-server startup directory: the `--cd` override
	// when present, otherwise the process working directory.
	if root != nil {
		if cwd := strings.TrimSpace(root.Shared.CWD); cwd != "" {
			if abs, absErr := filepath.Abs(cwd); absErr == nil {
				cwd = abs
			}
			runtimeOptions.StartupCWD = cwd
		}
	}
	// Rust #47620/#47648 host wiring: environments.toml (or the
	// CODEX_EXEC_SERVER_URL fallback) pre-registers the configured executors and
	// a malformed file fails app-server startup.
	environmentProvider, err := execserver.PrepareEnvironmentProviderFromCodexHome(codexHome)
	if err != nil {
		return err
	}
	runtimeOptions.EnvironmentProviderSnapshot = &environmentProvider
	// Rust #57175: keep the config server's managed-configuration loader so
	// later config/read calls observe refreshed enterprise policies.
	runtimeOptions.CloudConfigLoader = loadedConfig.CloudConfigLoader()
	runtimeOptions.FeatureEnablement = featureEnablementFromRoot(root, loadedConfig)
	runtimeOptions.Requirements = requirements
	runtimeOptions.EnableLogDB = true
	runtimeOptions.RemoteControlDisabledByRequirements = remoteControlDisabledByRequirements
	runtimeOptions.RemoteControlBackendEnabled = true
	runtimeOptions.RemoteControlURL = loadedConfig.ChatGPTBaseURL()
	if installationID, err := install.ResolveInstallationID(codexHome); err == nil {
		runtimeOptions.RemoteControlInstallationID = installationID
	}
	if runtimeOptions.RemoteControlStartupMode == appserver.RemoteControlStartupEnabledEphemeral && remoteControlDisabledByRequirements {
		return errors.New("remote control is disabled by managed requirements")
	}
	listen := strings.TrimSpace(opts.Listen)
	if listen == "" || listen == "stdio://" || opts.Stdio {
		server := appserver.NewDefaultStdioServer(&appserver.StdioOptions{
			CodexHome:      codexHome,
			RuntimeOptions: runtimeOptions,
		})
		return server.ServeWithShutdown(stdin, stdout)
	}
	if strings.HasPrefix(listen, "unix://") {
		// A pid-managed app-server accepts the control socket's shutdown
		// request only when its owner set CODEX_DAEMON_SHUTDOWN_SOCKET
		// (Rust app-server-transport::start_control_socket_acceptor).
		shutdownAccess := appserver.DaemonShutdownDisabled
		if strings.TrimSpace(os.Getenv(appserverdaemon.DaemonShutdownSocketEnv)) != "" {
			shutdownAccess = appserver.DaemonShutdownManaged
		}
		// A pid-managed app-server (Rust `managed_daemon`) bounds its stderr log
		// with a nonblocking worker and live pruning (#55856). The daemon passes
		// its pid file to every managed child.
		if strings.TrimSpace(os.Getenv(appserverdaemon.UpdaterPIDFileEnv)) != "" {
			if err := appserverdaemon.MaintainStderrLog(); err == nil {
				appserverdaemon.InstallStderrLogging()
			} else {
				slog.Warn("failed to maintain managed stderr log", "error", err)
			}
		}
		return appserver.ServeUnixSocket(serverCtx, &appserver.UnixSocketOptions{
			CodexHome:        codexHome,
			Listen:           listen,
			RuntimeOptions:   runtimeOptions,
			ShutdownAccess:   shutdownAccess,
			OnDaemonShutdown: cancelServer,
		})
	}
	if strings.HasPrefix(listen, "ws://") {
		return appserver.ServeWebSocket(serverCtx, &appserver.WebSocketOptions{
			CodexHome:      codexHome,
			Listen:         listen,
			Auth:           webSocketAuthSettingsFromCLI(opts),
			Ready:          stderr,
			RuntimeOptions: runtimeOptions,
		})
	}
	if listen == "off" {
		if remoteControlDisabledByRequirements {
			return errors.New("no transport configured; remote control disabled by managed requirements")
		}
		if runtimeOptions.RemoteControlStartupMode == appserver.RemoteControlStartupEnabledEphemeral {
			if appServerStateDBAvailable(codexHome) {
				return runAppServerRemoteControlOnly(serverCtx, codexHome, runtimeOptions)
			}
			return errors.New("no transport configured; remote control disabled because sqlite state db is unavailable")
		}
		if runtimeOptions.RemoteControlStartupMode == appserver.RemoteControlStartupResolvePersisted {
			enabled, err := appServerPersistedRemoteControlEnabled(serverCtx, codexHome, loadedConfig)
			if err == nil && enabled {
				return runAppServerRemoteControlOnly(serverCtx, codexHome, runtimeOptions)
			}
		}
		return errors.New("no transport configured; use --listen or enable remote control")
	}
	return fmt.Errorf("unsupported app-server listen address %s", opts.Listen)
}

// appServerStartupLoadOptions builds the effective-configuration options shared
// by startup discovery and the startup OAuth pipe (Rust #62867).
func appServerStartupLoadOptions(opts cli.AppServerOptions, root *cli.RootOptions) *config.EffectiveOptions {
	loadOpts := &config.EffectiveOptions{StrictConfig: opts.StrictConfig}
	loadOpts.RawOverrides = append(loadOpts.RawOverrides, opts.ConfigOverrides...)
	if root != nil {
		loadOpts.RawOverrides = append(loadOpts.RawOverrides, root.ConfigOverrides...)
		loadOpts.EnableFeatures = append(loadOpts.EnableFeatures, root.EnableFeatures...)
		loadOpts.DisableFeatures = append(loadOpts.DisableFeatures, root.DisableFeatures...)
		loadOpts.Profile = root.Shared.Profile
		loadOpts.CWD = root.Shared.CWD
		loadOpts.StrictConfig = loadOpts.StrictConfig || root.StrictConfig
	}
	return loadOpts
}

func loadAppServerConfig(codexHome string, opts cli.AppServerOptions, root *cli.RootOptions) (*config.Config, error) {
	loadOpts := appServerStartupLoadOptions(opts, root)
	bootstrap, err := config.LoadEffectiveWithOptions(codexHome, loadOpts)
	if err != nil || !bootstrap.RequiresRemoteConfig() {
		return bootstrap, err
	}
	// Rust #56314: a locally required configuration server supplies the managed
	// bundle applied at startup, independent of ChatGPT sign-in.
	loader, err := configServerCloudConfigBundleLoaderForRun(context.Background(), codexHome, bootstrap, bootstrap.Requirements.ConfigServer)
	if err != nil {
		return nil, err
	}
	loadOpts.IncludeManagedConfig = true
	loadOpts.ManagedConfigPath = filepath.Join(codexHome, "managed_config.toml")
	loadOpts.CloudConfigBundle = loader
	return loadEffectiveWithAppliedConfigServer(codexHome, loadOpts, loader)
}

func appServerRequirements(codexHome string, loadedConfig *config.Config) (*config.ConfigRequirements, error) {
	if loadedConfig != nil && loadedConfig.RequiresRemoteConfig() {
		// The remotely delivered bundle owns managed policy for a config server;
		// re-reading the local file would drop its requirements.
		return loadedConfig.Requirements, nil
	}
	var requirements *config.ConfigRequirements
	if allow, ok, err := appServerAllowRemoteControlFromEffectiveConfig(loadedConfig); err != nil {
		return nil, err
	} else if ok {
		requirements = &config.ConfigRequirements{AllowRemoteControl: &allow}
	}
	managed, err := appServerRequirementsFromFile(filepath.Join(codexHome, "requirements.toml"))
	if err != nil {
		return nil, err
	}
	if managed != nil {
		if requirements != nil && managed.AllowRemoteControl == nil && requirements.AllowRemoteControl != nil {
			allow := *requirements.AllowRemoteControl
			managed.AllowRemoteControl = &allow
		}
		requirements = managed
	}
	return requirements, nil
}

func appServerRequirementsFromFile(path string) (*config.ConfigRequirements, error) {
	return config.LoadRequirementsFile(path)
}

func appServerAllowRemoteControlFromEffectiveConfig(loadedConfig *config.Config) (bool, bool, error) {
	if loadedConfig == nil || loadedConfig.Values == nil {
		return false, false, nil
	}
	requirements, ok := loadedConfig.Values["requirements"].(map[string]any)
	if !ok {
		return false, false, nil
	}
	return appServerAllowRemoteControlFromMap(requirements, false)
}

func appServerAllowRemoteControlFromMap(values map[string]any, topLevel bool) (bool, bool, error) {
	if values == nil {
		return false, false, nil
	}
	keys := []string{"allow_remote_control", "allowRemoteControl"}
	if !topLevel {
		keys = []string{"allow_remote_control", "allowRemoteControl"}
	}
	for _, key := range keys {
		value, ok := values[key]
		if !ok {
			continue
		}
		allow, ok := value.(bool)
		if !ok {
			return false, false, fmt.Errorf("requirements.allow_remote_control must be a boolean")
		}
		return allow, true, nil
	}
	return false, false, nil
}

func appServerRemoteControlDisabledByRequirements(requirements *config.ConfigRequirements) bool {
	return requirements != nil && requirements.AllowRemoteControl != nil && !*requirements.AllowRemoteControl
}

func appServerRuntimeOptionsFromCLI(opts cli.AppServerOptions, loadedConfig *config.Config) (*appserver.RuntimeRouterOptions, error) {
	disabledByEnv := appserver.TakeRemoteControlDisabledEnv()
	mode := appserver.RemoteControlStartupResolvePersisted
	switch {
	case opts.RemoteControl:
		mode = appserver.RemoteControlStartupEnabledEphemeral
	case disabledByEnv:
		mode = appserver.RemoteControlStartupDisabledEphemeral
	}
	options := &appserver.RuntimeRouterOptions{
		RemoteControlStartupMode: mode,
		AnalyticsDefaultEnabled:  opts.AnalyticsDefaultEnabled,
	}
	launchCwds, err := appServerMCPLaunchCwds(opts)
	if err != nil {
		return nil, err
	}
	options.MCPLaunchCwds = launchCwds
	if loadedConfig != nil {
		options.CodeModeHostEnabled = features.Enabled(loadedConfig.FeatureSettings(), "code_mode_host")
	}
	hostURL := strings.TrimSpace(opts.CodeModeHostURL)
	if hostURL != "" {
		if loadedConfig == nil || !features.Enabled(loadedConfig.FeatureSettings(), "code_mode_host") {
			return nil, errors.New("remote code-mode host requires the code_mode_host feature to be enabled")
		}
		options.CodeModeHostURL = hostURL
		options.CodeModeHostHTTPClient = policyHTTPClient(loadedConfig, codexnetwork.NewHTTPClient(loadedConfig.RespectSystemProxyEnabled(), 0))
		// Rust's explicitly selected WebSocket provider never falls back to the local host.
		options.DisableCodeModeInProcessFallback = true
	} else if loadedConfig != nil {
		options.DisableCodeModeInProcessFallback = loadedConfig.DisableCodeModeInProcessFallback()
	}
	// Rust #55631: a host-owned frozen snapshot replaces cloud skill discovery.
	// Loading happens before serving so a missing or invalid file fails startup.
	if snapshot := strings.TrimSpace(opts.CloudSkillsSnapshot); snapshot != "" {
		provider, err := skillprovider.LoadFrozenCloudProvider(snapshot)
		if err != nil {
			return nil, err
		}
		options.CloudSkillProvider = provider
	}
	return options, nil
}

// appServerMCPLaunchCwds validates the hidden host-supplied launch directories
// before they reach Core. They are process-local and never persisted (Rust
// #61444).
func appServerMCPLaunchCwds(opts cli.AppServerOptions) (*config.MCPLaunchCwds, error) {
	if len(opts.PluginMCPLaunchCwds) == 0 && len(opts.MCPLaunchCwds) == 0 {
		return nil, nil
	}
	out := &config.MCPLaunchCwds{
		Plugins:    map[string]map[string]string{},
		Configured: map[string]config.MCPLaunchCwd{},
	}
	for _, entry := range opts.PluginMCPLaunchCwds {
		pluginID := entry.PluginID
		if _, err := plugin.ParsePluginId(pluginID); err != nil {
			return nil, err
		}
		server, err := launchServerName(entry.Server)
		if err != nil {
			return nil, err
		}
		directory, err := absoluteLaunchDirectory(entry.Directory)
		if err != nil {
			return nil, err
		}
		servers := out.Plugins[pluginID]
		if servers == nil {
			servers = map[string]string{}
			out.Plugins[pluginID] = servers
		}
		servers[server] = directory
	}
	for _, entry := range opts.MCPLaunchCwds {
		server, err := launchServerName(entry.Server)
		if err != nil {
			return nil, err
		}
		// Rust validates the executable as an absolute path but compares the
		// configured command against the caller's original string, so the
		// executable is deliberately kept verbatim.
		if !utf8.ValidString(entry.Executable) {
			return nil, errors.New("executable must be UTF-8")
		}
		if !filepath.IsAbs(entry.Executable) {
			return nil, fmt.Errorf("launch executable must be an absolute path: %q", entry.Executable)
		}
		directory, err := absoluteLaunchDirectory(entry.Directory)
		if err != nil {
			return nil, err
		}
		out.Configured[server] = config.MCPLaunchCwd{Executable: entry.Executable, Directory: directory}
	}
	return out, nil
}

func launchServerName(value string) (string, error) {
	if value == "" || !utf8.ValidString(value) {
		return "", errors.New("server name must be nonempty UTF-8")
	}
	return value, nil
}

func absoluteLaunchDirectory(value string) (string, error) {
	if value == "" || !utf8.ValidString(value) || !filepath.IsAbs(value) {
		return "", fmt.Errorf("launch directory must be an absolute path: %q", value)
	}
	return filepath.Clean(value), nil
}

func webSocketAuthSettingsFromCLI(opts cli.AppServerOptions) *appserver.WebSocketAuthSettings {
	return webSocketAuthSettingsFromOptions(opts.WebSocketAuthOptions)
}

// webSocketAuthSettingsFromOptions maps the shared `--ws-*` family onto the
// listener policy settings (Rust's shared WebsocketAuthArgs, #47447).
func webSocketAuthSettingsFromOptions(options cli.WebSocketAuthOptions) *appserver.WebSocketAuthSettings {
	return &appserver.WebSocketAuthSettings{
		Mode:                appserver.WebSocketAuthMode(strings.TrimSpace(options.WSAuth)),
		TokenFile:           options.WSTokenFile,
		TokenSHA256:         options.WSTokenSHA256,
		SharedSecretFile:    options.WSSharedSecretFile,
		Issuer:              options.WSIssuer,
		Audience:            options.WSAudience,
		MaxClockSkewSeconds: uint64Value(options.WSMaxClockSkewSeconds),
	}
}

func uint64Value(value *uint64) uint64 {
	if value == nil {
		return 0
	}
	return *value
}

// sandboxUninstallHelpText mirrors the clap help of `codex sandbox uninstall`
// (Rust cli/src/sandbox_uninstall.rs about/after_help, #50437).
func sandboxUninstallHelpText() string {
	return strings.Join([]string{
		"Usage: codex sandbox uninstall",
		"",
		"Remove the legacy Windows sandbox's machine-wide accounts and network rules",
		"",
		"Run as administrator after stopping apps using the legacy sandbox and its provisioning service, if installed.",
		"Preserves Codex home, including sandbox directories and filesystem permissions.",
		"",
		"Options:",
		"  -h, --help  Print help",
	}, "\n") + "\n"
}

// appServerDaemonHelpText mirrors the clap help of `codex app-server daemon`
// (Rust AppServerDaemonSubcommand doc comments).
func appServerDaemonHelpText() string {
	return strings.Join([]string{
		"Usage: codex app-server daemon <COMMAND>",
		"",
		"Commands:",
		"  bootstrap               Install durable local app-server management for SSH-driven use",
		"  start                   Start the local app server daemon if it is not already running",
		"  restart                 Restart the local app server daemon",
		"  update                  Update the daemon package (may interrupt running work)",
		"  enable-remote-control   Enable remote control for future starts and a currently running managed daemon",
		"  disable-remote-control  Disable remote control for future starts and a currently running managed daemon",
		"  stop                    Stop the local app server daemon",
		"  version                 Print local CLI and running app-server versions as JSON",
		"  pid-update-loop         [internal] Run the detached pid-backed standalone updater loop",
		"  help                    Print this message or the help of the given subcommand(s)",
		"",
		"Options:",
		"  -h, --help  Print help",
	}, "\n") + "\n"
}

// confirmDaemonInstall describes the package a daemon installation would replace
// and asks for consent (Rust cli::daemon_install).
func confirmDaemonInstall(request *appserverdaemon.DaemonInstallRequest, yes bool, stdin io.Reader, stderr io.Writer) (bool, error) {
	if request == nil {
		return false, errors.New("daemon installation request is missing")
	}
	fmt.Fprintln(stderr, describeDaemonInstall(request))
	if yes {
		return true, nil
	}
	if !isRealTerminal(stdin) || !isRealTerminal(stderr) {
		return false, errors.New("daemon installation requires confirmation; rerun with --yes to copy this CLI package")
	}
	fmt.Fprint(stderr, "Copy this package? [y/N]: ")
	confirmed, err := readConfirmation(stdin)
	if err != nil {
		return false, err
	}
	if !confirmed {
		fmt.Fprintln(stderr, "Daemon installation cancelled.")
	}
	return confirmed, nil
}

// describeDaemonInstall mirrors Rust daemon_install::describe_install.
func describeDaemonInstall(request *appserverdaemon.DaemonInstallRequest) string {
	installed := "unknown"
	if request.InstalledVersion != nil && strings.TrimSpace(*request.InstalledVersion) != "" {
		installed = strings.TrimSpace(*request.InstalledVersion)
	}
	message := fmt.Sprintf(
		"Replace installed daemon version %s with CLI version %s from %s.\nThe daemon package will be installed in %s.\nThe selected package will be pinned. Run `codex app-server daemon update` to return to production updates.",
		installed, request.Version, request.Source, request.Destination)
	if request.RestartRequired {
		message += "\nThe running daemon will restart; active or queued work may be interrupted."
	}
	return message
}

// readConfirmation accepts "y" or "yes" case-insensitively (Rust cli::confirm).
func readConfirmation(stdin io.Reader) (bool, error) {
	scanner := bufio.NewScanner(stdin)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return false, err
		}
		return false, nil
	}
	answer := strings.TrimSpace(scanner.Text())
	return strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes"), nil
}

func runAppServerDaemon(ctx context.Context, opts cli.AppServerDaemonOptions, analyticsDefaultEnabled bool, root *cli.RootOptions, stdout io.Writer, stderr io.Writer, stdin io.Reader) error {
	if opts.Help {
		_, err := fmt.Fprint(stdout, appServerDaemonHelpText())
		return err
	}
	if err := validateAppServerDaemonOverrides(opts, root); err != nil {
		return err
	}
	runner := appserverdaemon.NewLifecycleRunnerForCodexHome(auth.DefaultCodexHome(), "")
	var output any
	var err error
	switch opts.Action {
	case "bootstrap":
		output, err = runner.Bootstrap(&appserverdaemon.BootstrapOptions{RemoteControlEnabled: opts.RemoteControl})
	case "start":
		featureOverrides, overrideErr := daemonStartFeatureOverrides(root)
		if overrideErr != nil {
			return overrideErr
		}
		if len(featureOverrides) == 0 {
			output, err = runner.Run(appserverdaemon.LifecycleStart)
		} else {
			output, err = runner.StartApplyingFeatures(featureOverrides)
		}
	case "restart":
		featureOverrides, overrideErr := daemonRestartFeatureOverrides(root)
		if overrideErr != nil {
			return overrideErr
		}
		if len(featureOverrides) == 0 {
			output, err = runner.Run(appserverdaemon.LifecycleRestart)
		} else {
			output, err = runner.RestartApplyingFeatures(featureOverrides)
		}
	case "enable-remote-control":
		output, err = runner.SetRemoteControl(appserverdaemon.RemoteControlEnabled)
	case "disable-remote-control":
		output, err = runner.SetRemoteControl(appserverdaemon.RemoteControlDisabled)
	case "stop":
		output, err = runner.Run(appserverdaemon.LifecycleStop)
	case "version":
		output, err = runner.Run(appserverdaemon.LifecycleVersion)
	case "update":
		var updated *appserverdaemon.UpdateOutput
		target := daemonUpdateTargetPublicStable
		if opts.FromCLI {
			target = daemonUpdateTargetThisCLI
			updated, err = appserverdaemon.UpdateFromCLI(auth.DefaultCodexHome(), func(request *appserverdaemon.DaemonInstallRequest) (bool, error) {
				return confirmDaemonInstall(request, opts.Yes, stdin, stderr)
			})
		} else {
			// Without --from-cli this forwards the request to the managed updater,
			// which installs the latest published release (Rust manual_update).
			updated, err = appserverdaemon.RequestManualUpdate(ctx, auth.DefaultCodexHome(), nil)
		}
		// The foreground CLI reports the daemon update outcome with the bounded
		// settings tags (Rust daemon_telemetry::record_command).
		recordDaemonUpdateTelemetry(root, analyticsDefaultEnabled, target, updated, err)
		if err != nil {
			return err
		}
		if updated == nil {
			// A cancelled installation reports nothing, like Rust's `Ok(None)`.
			return nil
		}
		output = updated
	case "pid-update-loop":
		if opts.CheckPackageOwnership {
			// Rust: report daemon-owned package support without starting the loop.
			return nil
		}
		if err := appserverdaemon.ClaimManagedUpdaterPID(); err != nil {
			return err
		}
		loopOptions := appserverdaemon.DefaultUpdateLoopOptions()
		if err := appserverdaemon.ConfigureUpdaterNetworkPolicy(loopOptions, auth.DefaultCodexHome()); err != nil {
			return err
		}
		loopOptions.RestoreRelease = opts.RestoreRelease
		return appserverdaemon.RunPIDUpdateLoop(ctx, runner, loopOptions)
	default:
		return fmt.Errorf("unknown app-server daemon subcommand %s", opts.Action)
	}
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(stdout)
	return encoder.Encode(output)
}

func runDesktopApp(opts *cli.AppOptions, stdout io.Writer) error {
	workspace := "."
	if opts != nil && strings.TrimSpace(opts.Path) != "" {
		workspace = opts.Path
	}
	abs, err := filepath.Abs(workspace)
	if err == nil {
		workspace = abs
	}
	payload := map[string]any{
		"workspace": workspace,
		"status":    "ready",
	}
	if opts != nil && strings.TrimSpace(opts.DownloadURL) != "" {
		payload["downloadUrl"] = opts.DownloadURL
	}
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(payload)
}

func runUpdate(ctx context.Context, opts *cli.UpdateOptions, stdout, stderr io.Writer) error {
	context := install.Current()
	if opts != nil && opts.JSON {
		payload := install.OfflineUpdateStatus(context, doctor.Version())
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(payload)
	}
	result, err := install.RunUpdate(ctx, &install.RunUpdateOptions{
		Context: context,
		Stdout:  stdout,
		Stderr:  stderr,
	})
	if err != nil {
		return err
	}
	if result != nil && result.Message != "" {
		fmt.Fprintln(stdout, result.Message)
	}
	return nil
}

func runDebug(opts cli.DebugOptions, root *cli.RootOptions, stdout io.Writer) error {
	switch opts.Subcommand {
	case "models":
		_ = opts.BundledModels
		// Rust prints `bundled_models_response()` straight to stdout, so the
		// bundled catalog snapshot goes out byte for byte.
		if raw := model.BundledModelsCatalogJSON(); len(raw) > 0 {
			_, err := stdout.Write(raw)
			return err
		}
		encoder := json.NewEncoder(stdout)
		return encoder.Encode(model.BundledModelsResponse())
	case "app-server":
		return runDebugAppServer(&opts, stdout)
	case "prompt-input":
		codexHome := auth.DefaultCodexHome()
		cwd := ""
		var rawOverrides, enableFeatures, disableFeatures []string
		images := append([]string(nil), opts.Images...)
		rawOverrides = append(rawOverrides, opts.ConfigOverrides...)
		if root != nil {
			cwd = strings.TrimSpace(root.Shared.CWD)
			rawOverrides = append(rawOverrides, root.ConfigOverrides...)
			enableFeatures = append(enableFeatures, root.EnableFeatures...)
			disableFeatures = append(disableFeatures, root.DisableFeatures...)
			images = append(append([]string(nil), root.Shared.Images...), images...)
		}
		if cwd == "" {
			cwd, _ = os.Getwd()
		}
		cfg, err := config.LoadEffective(codexHome, rawOverrides, enableFeatures, disableFeatures, cwd)
		if err != nil {
			return err
		}
		skills, err := appserver.BuildHostSkillsPromptContext(&appserver.HostSkillsPromptOptions{
			CodexHome: codexHome,
			CWD:       cwd,
			Config:    cfg,
			Prompt:    opts.Prompt,
		})
		if err != nil {
			return err
		}
		items := make([]any, 0, len(skills.InputItems)+2)
		if strings.TrimSpace(skills.Instructions) != "" {
			items = append(items, debugPromptMessage("developer", []map[string]any{{"type": "input_text", "text": skills.Instructions}}))
		}
		items = append(items, skills.InputItems...)
		content := make([]map[string]any, 0, len(images)+1)
		for _, image := range images {
			if image = strings.TrimSpace(image); image != "" {
				content = append(content, map[string]any{"type": "input_image", "image_url": image})
			}
		}
		if opts.Prompt != "" {
			content = append(content, map[string]any{"type": "input_text", "text": opts.Prompt})
		}
		if len(content) > 0 {
			items = append(items, debugPromptMessage("user", content))
		}
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(items)
	case "trace-reduce":
		output, _, err := rollout.ReduceTraceBundle(&rollout.TraceReduceOptions{
			BundleDir: opts.TraceBundle,
			Output:    opts.TraceOutput,
		})
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, output)
		return nil
	case "clear-memories":
		return runDebugClearMemories(&opts, root, stdout)
	default:
		return fmt.Errorf("unknown debug subcommand %s", opts.Subcommand)
	}
}

func debugPromptMessage(role string, content []map[string]any) map[string]any {
	return map[string]any{
		"type":    "message",
		"role":    role,
		"content": content,
	}
}

func runDebugAppServer(opts *cli.DebugOptions, stdout io.Writer) error {
	switch opts.AppServerAction {
	case "send-message-v2":
		params := map[string]any{
			"prompt": opts.AppServerMessage,
		}
		data, err := json.Marshal(params)
		if err != nil {
			return err
		}
		request := &appserver.Request{
			JSONRPC: "2.0",
			ID:      appserver.IntID(1),
			Method:  appserver.MethodThreadStart,
			Params:  data,
		}
		encoder := json.NewEncoder(stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(request)
	default:
		return fmt.Errorf("unknown debug app-server subcommand %s", opts.AppServerAction)
	}
}

// runDebugClearMemories mirrors Rust run_debug_clear_memories_command: clear
// the memory rows of every memories database that exists, then the memory
// roots, and report the v1 database path in the status line.
func runDebugClearMemories(opts *cli.DebugOptions, root *cli.RootOptions, stdout io.Writer) error {
	codexHome := auth.DefaultCodexHome()
	var rawOverrides []string
	if root != nil {
		rawOverrides = append(rawOverrides, root.ConfigOverrides...)
	}
	if opts != nil {
		rawOverrides = append(rawOverrides, opts.ConfigOverrides...)
	}
	effective, err := config.LoadEffectiveWithOptions(codexHome, &config.EffectiveOptions{
		RawOverrides:         rawOverrides,
		IncludeManagedConfig: true,
	})
	if err != nil {
		return err
	}
	sqliteConfig, err := state.SqliteConfigForCodexHomeWithOverride(codexHome, effective.SQLiteHome())
	if err != nil {
		return err
	}
	cleared, err := state.ClearMemoryDataInSqliteHome(context.Background(), sqliteConfig)
	if err != nil {
		return err
	}
	if err := memories.ClearRootsContents(codexHome); err != nil {
		return err
	}
	if cleared {
		fmt.Fprintf(stdout, "Cleared memory state from %s.", sqliteConfig.MemoriesDBPath())
	} else {
		fmt.Fprintf(stdout, "No memories db found at %s.", sqliteConfig.MemoriesDBPath())
	}
	fmt.Fprintf(stdout, " Cleared memory directories under %s.\n", codexHome)
	return nil
}

func clearDirectoryContents(path string) (bool, error) {
	entries, err := os.ReadDir(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		target := filepath.Join(path, entry.Name())
		if err := os.RemoveAll(target); err != nil {
			return false, err
		}
	}
	return true, nil
}

func validateFeatureToggles(enable, disable []string) error {
	for _, feature := range enable {
		if err := features.Validate(feature); err != nil {
			return err
		}
	}
	for _, feature := range disable {
		if err := features.Validate(feature); err != nil {
			return err
		}
	}
	return nil
}

// chatGPTLoginOAuthOptions builds the options the CLI's ChatGPT login flows use.
//
// Rust binds the local application policy to these clients
// (`EmbeddedNetworkPolicy::bind_bootstrap_auth`): login and cloud bootstrap run
// before the effective policy exists - it can depend on a cloud fetch that has
// not happened yet - so the rules administrators set locally are the ones that
// authorize them. An unrestricted local policy leaves the plain clients shared,
// exactly like the other bootstrap transports.
func chatGPTLoginOAuthOptions(
	codexHome string,
	cfg *config.Config,
	opts cli.LoginOptions,
	storeOptions *auth.StoreOptions,
) *auth.OAuthOptions {
	options := &auth.OAuthOptions{
		CodexHome:        codexHome,
		Issuer:           opts.IssuerBaseURL,
		ClientID:         opts.ClientID,
		ForcedWorkspaces: cfg.EffectiveChatGPTWorkspaces(),
		StoreOptions:     storeOptions,
	}
	// The auth package's own default is a 30 second client, so the policy-bound
	// client keeps the same request budget.
	options.HTTPClient = policyHTTPClient(cfg, codexnetwork.NewHTTPClient(cfg.RespectSystemProxyEnabled(), 30*time.Second))
	if fallback := bootstrapFallbackHTTPClient(cfg, 0); fallback != nil {
		options.FallbackHTTPClient = policyHTTPClient(cfg, fallback)
	}
	return options
}

func runLogin(ctx context.Context, opts cli.LoginOptions, stdin io.Reader, stdout, stderr io.Writer) error {
	codexHome := auth.DefaultCodexHome()
	loadedConfig, err := config.LoadEffective(codexHome, opts.ConfigOverrides, nil, nil)
	if err != nil {
		return exitMessagef("Error loading configuration: %v", err)
	}
	authStoreOptions := authStoreOptionsFromLoadedConfig(loadedConfig)
	store := auth.NewStoreWithOptions(codexHome, authStoreOptions)
	if opts.WithAPIKey && opts.WithAccessToken {
		return exitMessagef(loginCredentialSourceConflict)
	}
	// Rust rejects the retired `--api-key` flag before any login flow starts, so
	// the per-flow file logger never runs and no `codex-login.log` appears.
	if opts.APIKey != nil {
		return exitMessagef(apiKeyFlagUnsupportedMessage)
	}
	// Rust installs a small file-backed tracing layer for direct `codex login`
	// flows so sanitized credential-storage fallback warnings stay visible
	// (#49384). The handler is restored when the command returns.
	// `login status` only reads the credential store; Rust leaves no log file
	// behind for it, so the tracing layer is installed for real sign-ins only.
	restoreLoginLogging := func() {}
	if opts.Action != "status" {
		restoreLoginLogging = installLoginFileLogging(codexHome, loadedConfig)
	}
	defer restoreLoginLogging()
	// Rust #57175: when local administration requires a customer-hosted
	// configuration server, login signs in there instead of ChatGPT (browser and
	// device-code flows) or signs in first and then stores the API key or access
	// token. `login status` never signs in.
	if opts.Action != "status" && loadedConfig.RequiresRemoteConfig() {
		configServerLogin := ConfigServerLoginMethod{OnURL: func(url string) {
			fmt.Fprintf(stderr, "Sign in to the configuration server. If your browser did not open, navigate to this URL:\n\n%s\n\n", url)
		}}
		if opts.DeviceAuth {
			// Rust #62079: the selected device-code flow also signs in to a
			// required config server, instead of opening a browser there.
			configServerLogin = ConfigServerLoginMethod{
				DeviceCode: true,
				Present: func(prompt auth.GatewayDeviceCodePrompt) {
					fmt.Fprintln(stderr, configServerDeviceCodeMessage(prompt))
				},
			}
		}
		if err := ensureConfigServerLogin(ctx, codexHome, loadedConfig.Requirements, configServerLogin); err != nil {
			return exitMessagef("Error logging in: %v", err)
		}
		reloaded, err := loadManagedLoginConfig(ctx, codexHome, opts.ConfigOverrides)
		if err != nil {
			return exitMessagef("Error loading configuration: %v", err)
		}
		loadedConfig = reloaded
		authStoreOptions = authStoreOptionsFromLoadedConfig(loadedConfig)
		if opts.DeviceAuth || (!opts.WithAPIKey && !opts.WithAccessToken) {
			fmt.Fprintln(stderr, auth.LoginFlowSuccessMessage)
			return nil
		}
	}

	switch {
	case opts.Action == "status":
		current, err := store.Resolve()
		if err != nil {
			return exitMessagef("Error checking login status: %v", err)
		}
		if current == nil {
			fmt.Fprintln(stderr, "Not logged in")
			return &ExitError{Code: 1, Silent: true}
		}
		switch (&current.Auth).Mode() {
		case "api-key":
			fmt.Fprintf(stderr, "API key configured - %s\n", auth.SafeFormatLoginKey(current.Auth.OpenAIAPIKey))
			fmt.Fprintln(stderr, apiKeyAuthenticationNotice)
		case "personal-access-token":
			fmt.Fprintln(stderr, "Logged in using personal access token")
		case "agent-identity":
			fmt.Fprintln(stderr, "Logged in using access token")
		case "chatgpt":
			fmt.Fprintln(stderr, "Logged in using ChatGPT")
		case "bedrock-api-key":
			fmt.Fprintln(stderr, "Logged in using Amazon Bedrock API key")
		default:
			fmt.Fprintf(stderr, "Logged in using %s\n", (&current.Auth).Mode())
		}
		return nil
	case opts.WithAPIKey:
		// Rust 2994f545a7 (#37132): requirements.toml allowlists plus the
		// forced login method jointly decide whether a login method is usable.
		if !loadedConfig.IsLoginMethodAllowed(config.ForcedLoginMethodAPI) {
			return exitMessagef(apiKeyLoginDisabledMessage)
		}
		secret, err := readLoginSecret(stdin, stderr, apiKeyStdinTerminalMessage, apiKeyStdinReadingMessage, apiKeyStdinEmptyMessage)
		if err != nil {
			return err
		}
		if err := store.Save(auth.FromAPIKey(secret)); err != nil {
			return exitMessagef("Error logging in: %v", err)
		}
		fmt.Fprintf(stderr, "API key saved. %s\n", apiKeyAuthenticationNotice)
		return nil
	case opts.WithAccessToken:
		if !loadedConfig.IsLoginMethodAllowed(config.ForcedLoginMethodChatGPT) {
			return exitMessagef(accessTokenLoginDisabledMessage)
		}
		secret, err := readLoginSecret(stdin, stderr, accessTokenStdinTerminalMessage, accessTokenStdinReadingMessage, accessTokenStdinEmptyMessage)
		if err != nil {
			return err
		}
		snapshot, err := authFromCodexAccessToken(ctx, secret, loadedConfig)
		if err != nil {
			return exitMessagef("Error logging in with access token: %v", err)
		}
		if err := store.Save(snapshot); err != nil {
			return exitMessagef("Error logging in with access token: %v", err)
		}
		fmt.Fprintln(stderr, auth.LoginFlowSuccessMessage)
		return nil
	case opts.DeviceAuth:
		if !loadedConfig.IsLoginMethodAllowed(config.ForcedLoginMethodChatGPT) {
			return exitMessagef(chatGPTLoginDisabledMessage)
		}
		clearExistingAuthBeforeLogin(ctx, codexHome, authStoreOptions)
		loginOptions := chatGPTLoginOAuthOptions(codexHome, loadedConfig, opts, authStoreOptions)
		loginOptions.DevicePrompt = stderr
		if err := auth.RunDeviceCodeLogin(ctx, loginOptions); err != nil {
			return exitMessagef("Error logging in with device code: %v", err)
		}
		fmt.Fprintln(stderr, auth.LoginFlowSuccessMessage)
		return nil
	default:
		if !loadedConfig.IsLoginMethodAllowed(config.ForcedLoginMethodChatGPT) {
			return exitMessagef(chatGPTLoginDisabledMessage)
		}
		clearExistingAuthBeforeLogin(ctx, codexHome, authStoreOptions)
		loginOptions := chatGPTLoginOAuthOptions(codexHome, loadedConfig, opts, authStoreOptions)
		loginOptions.OpenBrowser = true
		server, err := auth.StartBrowserLogin(ctx, loginOptions)
		if err != nil {
			return exitMessagef("Error logging in: %v", err)
		}
		fmt.Fprintln(stderr, auth.LoginFlowServerStartMessage(server.Port, server.AuthURL))
		err = <-server.Done
		if err == nil {
			fmt.Fprintln(stderr, auth.LoginFlowSuccessMessage)
		}
		if err != nil {
			return exitMessagef("Error logging in: %v", err)
		}
		return nil
	}
}

func clearExistingAuthBeforeLogin(ctx context.Context, codexHome string, storeOptions *auth.StoreOptions) {
	_, _ = auth.LogoutWithRevoke(ctx, codexHome, storeOptions)
}

// installLoginFileLogging appends login diagnostics to codex-login.log under
// the configured log_dir (default `<codexHome>/log`) and returns a restore
// function. A missing or unwritable log file never fails the login flow.
func installLoginFileLogging(codexHome string, cfg *config.Config) func() {
	logDir := filepath.Join(codexHome, "log")
	if cfg != nil {
		if configured, ok := cfg.ConfiguredLogDir(); ok && strings.TrimSpace(configured) != "" {
			logDir = configured
		}
	}
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		return func() {}
	}
	file, err := os.OpenFile(filepath.Join(logDir, "codex-login.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return func() {}
	}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(file, &slog.HandlerOptions{Level: slog.LevelInfo})))
	return func() {
		slog.SetDefault(previous)
		_ = file.Close()
	}
}

func authFromCodexAccessToken(ctx context.Context, accessToken string, cfg *config.Config) (auth.AuthDotJSON, error) {
	token := strings.TrimSpace(accessToken)
	if strings.HasPrefix(token, "at-") {
		metadata, err := auth.LoadPersonalAccessTokenMetadata(ctx, token)
		if err != nil {
			return auth.AuthDotJSON{}, err
		}
		if err := auth.EnsureWorkspaceAccountAllowed(cfg.ForcedChatGPTWorkspaceIDs(), metadata.ChatGPTAccountID); err != nil {
			return auth.AuthDotJSON{}, err
		}
		return auth.FromAccessToken(token), nil
	}
	// Rust (login_with_access_token) classifies a non-PAT token as an agent
	// identity JWT and decodes its payload before anything is stored, so a
	// malformed token fails with `invalid agent identity JWT format` instead of
	// writing a bogus credential.
	claims, err := agent.DecodeJWTPayload(token)
	if err != nil {
		return auth.AuthDotJSON{}, err
	}
	if err := auth.EnsureWorkspaceAccountAllowed(cfg.ForcedChatGPTWorkspaceIDs(), claims.AccountID); err != nil {
		return auth.AuthDotJSON{}, err
	}
	// Rust (verified_record_from_jwt) downloads the agent identity JWKS and
	// verifies the signature before anything is persisted, so an unsigned or
	// foreign-signed token never becomes a credential.
	if err := verifyAgentIdentityAccessToken(ctx, token, cfg); err != nil {
		return auth.AuthDotJSON{}, err
	}
	return auth.FromAgentIdentityToken(token), nil
}

// agentIdentityJWKSBaseURLEnvVar lets operators point JWKS discovery at a
// custom base (Rust's CODEX_AGENT_IDENTITY_JWKS_BASE_URL).
const agentIdentityJWKSBaseURLEnvVar = "CODEX_AGENT_IDENTITY_JWKS_BASE_URL"

func verifyAgentIdentityAccessToken(ctx context.Context, token string, cfg *config.Config) error {
	if cfg == nil {
		return fmt.Errorf("configuration is required to verify agent identity JWTs")
	}
	baseURL := strings.TrimSpace(os.Getenv(agentIdentityJWKSBaseURLEnvVar))
	if baseURL == "" {
		baseURL = strings.TrimSpace(cfg.ChatGPTBaseURL())
	}
	client := policyHTTPClient(cfg, codexnetwork.NewHTTPClient(cfg.RespectSystemProxyEnabled(), 30*time.Second))
	jwks, err := agent.FetchAgentIdentityJWKS(ctx, client, baseURL)
	if err != nil {
		return err
	}
	_, err = agent.DecodeAgentIdentityJWT(token, jwks)
	return err
}

func authStoreOptionsFromLoadedConfig(loaded *config.Config) *auth.StoreOptions {
	options := auth.StoreOptionsFromConfig(loaded.CLIAuthCredentialsStoreMode(), loaded.SecretAuthStorageEnabled())
	chatGPTLoginAllowed := loaded.IsLoginMethodAllowed(config.ForcedLoginMethodChatGPT)
	apiLoginAllowed := loaded.IsLoginMethodAllowed(config.ForcedLoginMethodAPI)
	options.WorkloadIdentity = &auth.WorkloadIdentityAuthOptions{
		ChatGPTBaseURL:          loaded.ChatGPTBaseURL(),
		ChatGPTLoginAllowed:     &chatGPTLoginAllowed,
		APILoginAllowed:         &apiLoginAllowed,
		ForcedChatGPTWorkspaces: loaded.ForcedChatGPTWorkspaceIDs(),
	}
	return options
}

func authStoreOptionsFromConfig(codexHome string, overrides []string) (*auth.StoreOptions, error) {
	loaded, err := config.LoadEffective(codexHome, overrides, nil, nil)
	if err != nil {
		return nil, exitMessagef("Error loading configuration: %v", err)
	}
	return authStoreOptionsFromLoadedConfig(loaded), nil
}

func runLogout(ctx context.Context, opts cli.LoginOptions, stderr io.Writer) error {
	codexHome := auth.DefaultCodexHome()
	loadedConfig, err := config.LoadEffective(codexHome, opts.ConfigOverrides, nil, nil)
	if err != nil {
		return exitMessagef("Error loading configuration: %v", err)
	}
	removed, err := auth.LogoutWithRevoke(ctx, codexHome, authStoreOptionsFromLoadedConfig(loadedConfig))
	if err != nil {
		return exitMessagef("Error logging out: %v", err)
	}
	// Rust #57175: a config-server grant belongs to this machine, so logout
	// clears it alongside the OpenAI credentials.
	configServerRemoved := false
	if loadedConfig.RequiresRemoteConfig() {
		configServerRemoved, err = logoutConfigServer(ctx, codexHome, loadedConfig)
		if err != nil {
			return exitMessagef("Error logging out: %v", err)
		}
	}
	if removed || configServerRemoved {
		fmt.Fprintln(stderr, "Successfully logged out")
	} else {
		fmt.Fprintln(stderr, "Not logged in")
	}
	return nil
}

func runFeatures(opts cli.FeatureOptions, root cli.RootOptions, stdout io.Writer, stderr io.Writer) error {
	switch opts.Action {
	case "list":
		values := features.Defaults()
		// Rust #38581: load through the shared cloud-aware loader so managed
		// feature requirements are reflected in the reported state without
		// rewriting the user's config.toml.
		effective, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), &config.EffectiveOptions{
			RawOverrides:         joinOverrideScopes(root.ConfigOverrides, opts.ConfigOverrides),
			EnableFeatures:       root.EnableFeatures,
			DisableFeatures:      root.DisableFeatures,
			IncludeManagedConfig: true,
		})
		if err != nil {
			return err
		}
		for key, enabled := range effective.FeatureSettings() {
			values[key] = enabled
		}
		sorted := features.Sorted()
		// Mirrors Rust cli/src/main.rs FeaturesSubcommand::List: both columns
		// are sized from the longest entry instead of fixed widths.
		nameWidth := 0
		stageWidth := 0
		for _, spec := range sorted {
			nameWidth = max(nameWidth, len(spec.Key))
			stageWidth = max(stageWidth, len(spec.Stage))
		}
		for _, spec := range sorted {
			fmt.Fprintf(stdout, "%-*s  %-*s  %t\n", nameWidth, spec.Key, stageWidth, spec.Stage, values[spec.Key])
		}
		return nil
	case "enable", "disable":
		if err := features.Validate(opts.Feature); err != nil {
			return err
		}
		enabled := opts.Action == "enable"
		if err := config.SetFeature(auth.DefaultCodexHome(), opts.Feature, enabled); err != nil {
			return err
		}
		// Rust prints the confirmation first and only then the
		// under-development suppression hint (maybe_print_under_development_feature_warning).
		if enabled {
			fmt.Fprintf(stdout, "Enabled feature `%s` in config.toml.\n", opts.Feature)
		} else {
			fmt.Fprintf(stdout, "Disabled feature `%s` in config.toml.\n", opts.Feature)
		}
		if enabled && features.StageFor(opts.Feature) == features.StageUnderDevelopment && !underDevelopmentWarningSuppressed(root) {
			fmt.Fprintf(stderr, "Under-development features enabled: %s. Under-development features are incomplete and may behave unpredictably. To suppress this warning, set `suppress_unstable_features_warning = true` in %s.\n",
				opts.Feature, config.ConfigPath(auth.DefaultCodexHome()))
		}
		return nil
	default:
		return fmt.Errorf("unknown features subcommand %s", opts.Action)
	}
}

func underDevelopmentWarningSuppressed(root cli.RootOptions) bool {
	effective, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), &config.EffectiveOptions{
		RawOverrides:    root.ConfigOverrides,
		EnableFeatures:  root.EnableFeatures,
		DisableFeatures: root.DisableFeatures,
	})
	if err != nil {
		return false
	}
	return effective.SuppressUnstableFeaturesWarning()
}

func runCompletion(opts cli.CompletionOptions, stdout io.Writer) error {
	script, err := cli.GenerateCompletion(opts.Shell, "codex")
	if err != nil {
		return err
	}
	_, err = io.WriteString(stdout, script)
	return err
}

func readSecret(stdin io.Reader) (string, error) {
	var builder strings.Builder
	scanner := bufio.NewScanner(stdin)
	for scanner.Scan() {
		builder.WriteString(scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return strings.TrimSpace(builder.String()), nil
}

func readLoginSecret(stdin io.Reader, stderr io.Writer, terminalMessage, readingMessage, emptyMessage string) (string, error) {
	if isTerminalReader(stdin) {
		fmt.Fprintln(stderr, terminalMessage)
		return "", silentExitCode(1)
	}
	fmt.Fprintln(stderr, readingMessage)
	secret, err := readSecret(stdin)
	if err != nil {
		return "", exitMessagef("Failed to read stdin: %v", err)
	}
	if secret == "" {
		fmt.Fprintln(stderr, emptyMessage)
		return "", silentExitCode(1)
	}
	return secret, nil
}

func isTerminalReader(reader io.Reader) bool {
	terminal, ok := reader.(interface{ IsTerminal() bool })
	return ok && terminal.IsTerminal()
}

func notImplemented(name string) error {
	return fmt.Errorf("unknown command %s", name)
}

func title(value string) string {
	if value == "" {
		return value
	}
	return strings.ToUpper(value[:1]) + value[1:]
}
