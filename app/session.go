package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/auth"
	"codex_go/cli"
	"codex_go/codexuds"
	"codex_go/config"
	"codex_go/execserver"
	"codex_go/prompt"
	"codex_go/rollout"
	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/state"
	codextui "codex_go/tui"

	"github.com/google/uuid"
)

// Local and remote session-command seams are package variables so tests can
// exercise the implicit-daemon fallback and daemon ownership guard without
// depending on a host-wide socket.
var (
	probeSessionLocalDaemonSocket = func(socketPath string) error {
		conn, err := codexuds.ConnectUnixSocket(context.Background(), socketPath)
		if err != nil {
			return err
		}
		_ = conn.Close()
		return nil
	}
	openSessionRemoteClient     = openRemoteSessionClientWithRoot
	openSessionLocalQueueRouter = localSessionRouterRequest
	// sessionOpenLocalDaemonClient is a test seam used by connectSessionLocalDaemon.
	sessionOpenLocalDaemonClient func(context.Context, *appserverdaemon.RemoteAppServerEndpoint, *cli.RootOptions) (*remoteAppServerTUIClient, error)
	// sessionLocalDaemonEndpointOverride replaces default socket discovery in tests.
	sessionLocalDaemonEndpointOverride func(opts *cli.SessionOptions, root *cli.RootOptions) *appserverdaemon.RemoteAppServerEndpoint
	sessionLocalDaemonProbeFunc        func(string) error
	// sessionDefaultEnvironmentIsRemoteFunc replaces the executor-environment
	// probe in daemon client config tests.
	sessionDefaultEnvironmentIsRemoteFunc func() bool
)

// guardSessionTUIStart mirrors Rust run_interactive_tui for the commands that
// launch the interactive picker (resume/fork): the --no-daemon/--remote
// combination and the TERM gate run before the configuration is loaded, the
// remote endpoint is resolved or the session store is touched.
// requireSessionTUIStreams then replays tui::init, which refuses a
// non-terminal stdin and stdout.
func guardSessionTUIStart(opts *cli.SessionOptions, root *cli.RootOptions, stdin io.Reader, stderr io.Writer) error {
	remoteRoot := mergedSessionRemoteOptions(opts, root)
	// Rust keeps the endpoint and the token env var apart here: only an actual
	// --remote endpoint makes --no-daemon fatal.
	if strings.TrimSpace(remoteRoot.Remote) != "" {
		var shared *cli.SharedOptions
		if opts != nil {
			shared = &opts.Shared
		}
		if interactiveRootNoDaemon(root, shared) {
			return interactiveFatalExit(stderr, daemonNoDaemonWithRemote)
		}
	}
	if err := guardInteractiveDumbTerminal(stdin, stderr, os.Getenv("TERM")); err != nil {
		return interactiveFatalExit(stderr, err.Error())
	}
	// resolve_remote_endpoint runs after the TERM gate and reports the usage
	// error through AppExitInfo::fatal (`ERROR: ...`).
	if strings.TrimSpace(remoteRoot.RemoteAuthEnv) != "" && strings.TrimSpace(remoteRoot.Remote) == "" {
		return interactiveFatalExit(stderr, "`--remote-auth-token-env` requires `--remote`.")
	}
	return nil
}

// requireSessionTUIStreams mirrors tui::init: stdin is checked before stdout and
// both failures surface as a plain anyhow error (`Error: ...`, exit 1).
func requireSessionTUIStreams(stdin io.Reader, stdout io.Writer) error {
	if !isSessionTerminal(stdin) {
		return errors.New("stdin is not a terminal")
	}
	if !isSessionTerminal(stdout) {
		return errors.New("stdout is not a terminal")
	}
	return nil
}

const sessionPickerPageSize = 20

func runSessionResume(opts *cli.SessionOptions, root *cli.RootOptions, stdin io.Reader, stdout, stderr io.Writer) error {
	if err := guardSessionTUIStart(opts, root, stdin, stderr); err != nil {
		return err
	}
	if err := validateSessionCloudOptions(opts, root); err != nil {
		return err
	}
	if err := loadSessionRuntimeConfigWithPrefix(opts, root, "Error parsing -c overrides: ", true); err != nil {
		return err
	}
	preferenceRoot := sessionSearchMCPPreferenceRoot(root, opts)
	endpoint, err := resolveSessionRemoteEndpoint(opts, root)
	if err != nil {
		return err
	}
	if err := requireSessionTUIStreams(stdin, stdout); err != nil {
		return err
	}
	// Rust #63589: `--approve-for-me` is a resume preset that must be scoped to
	// one selected conversation. The picker has not selected one yet, and a
	// persistent remote task keeps the permissions saved on its server.
	approveForMe := sessionResumeApproveForMe(opts, root)
	if approveForMe && needsSessionPicker(opts) {
		return errors.New(resumeApproveForMeNoSelectionMessage)
	}
	if endpoint != nil {
		if approveForMe {
			return errors.New(remoteResumePermissionOverrideMessage)
		}
		return runRemoteSessionResume(context.Background(), endpoint, preferenceRoot, opts, stdout)
	}
	store := newSessionStore()
	if needsSessionPicker(opts) {
		return writeSessionPicker(stdout, store, "resume", opts)
	}
	target, err := resolveSessionTarget(store, opts)
	if err != nil {
		return err
	}
	if localSessionHasRollout(store, target, nil) {
		if effectiveSearchMCPPreference(preferenceRoot) {
			resumeParams := applySearchMCPPreference(appserver.ThreadResumeParams{ThreadID: string(target)}).(appserver.ThreadResumeParams)
			if _, closeResume, err := localSessionRouterRequest(store, appserver.MethodThreadResume, resumeParams); err != nil {
				if closeResume != nil {
					closeResume()
				}
				return err
			} else if closeResume != nil {
				closeResume()
			}
		}
		result, closeRuntime, err := localSessionRouterRequest(store, appserver.MethodThreadRead, appserver.ThreadReadParams{ThreadID: string(target), IncludeTurns: false})
		if closeRuntime != nil {
			defer closeRuntime()
		}
		if err != nil {
			return err
		}
		response, ok := result.(*appserver.ThreadReadResponse)
		if !ok || response.Thread == nil {
			return session.ErrThreadNotFound
		}
		// Rust #53816: a Guardian review thread cannot be resumed; point at its
		// parent session instead.
		parentThreadID := ""
		if response.Thread.ParentThreadID != nil {
			parentThreadID = *response.Thread.ParentThreadID
		}
		if err := validateResumeTargetSource(string(response.Thread.Source), parentThreadID); err != nil {
			return err
		}
		if approveForMe {
			if err := applyResumeApproveForMePreset(store, opts, root, target, response.Thread.CWD, nil); err != nil {
				return err
			}
		}
		return writeSessionSummary(stdout, "resumed", sessionRecordFromAppServerThread(response.Thread, false))
	}
	record, err := store.Read(target, true, true)
	if err != nil {
		return err
	}
	if err := validateResumeTargetSource(record.Metadata.Source, string(record.ParentThreadID)); err != nil {
		return err
	}
	if approveForMe {
		if err := applyResumeApproveForMePreset(store, opts, root, target, record.Metadata.CWD, sessionRecordRuntimeWorkspaceRoots(record)); err != nil {
			return err
		}
	}
	return writeSessionSummary(stdout, "resumed", record)
}

func runSessionArchive(opts *cli.SessionOptions, root *cli.RootOptions, stdout io.Writer) error {
	endpoint, err := sessionRemoteEndpointForCommand(opts, root, "failed to parse -c overrides: ", false)
	if err != nil {
		return err
	}
	if endpoint != nil {
		clientRoot := sessionClientPreferenceRoot(root, opts)
		ctx := context.Background()
		client, clientErr := openSessionRemoteClient(ctx, endpoint, clientRoot)
		if clientErr != nil {
			return clientErr
		}
		defer client.close()
		return runRemoteSessionArchiveWithClient(ctx, client, opts, stdout)
	}
	if localEndpoint := resolveSessionLocalDaemonEndpoint(opts, root); localEndpoint != nil {
		ctx := context.Background()
		client, clientErr := connectSessionLocalDaemon(ctx, localEndpoint, opts, root)
		if clientErr != nil {
			return clientErr
		}
		if client != nil {
			defer client.close()
			return runRemoteSessionArchiveWithClient(ctx, client, opts, stdout)
		}
	}
	if err := loadSessionRuntimeConfigWithPrefix(opts, root, "failed to parse -c overrides: ", false); err != nil {
		return err
	}
	store := newSessionStore()
	target, err := resolveSessionMutationTarget(store, opts, sessionArchivedFilter(false))
	if err != nil {
		return err
	}
	if localSessionHasRollout(store, target, sessionArchivedFilter(false)) {
		_, closeRuntime, err := localSessionRouterRequest(store, appserver.MethodThreadArchive, appserver.ThreadArchiveParams{ThreadID: string(target)})
		if closeRuntime != nil {
			defer closeRuntime()
		}
		if err != nil {
			return err
		}
	} else if err := store.Archive(target); err != nil {
		return err
	}
	name := ""
	if opts != nil && !isUUIDLike(strings.TrimSpace(opts.Target)) {
		name = strings.TrimSpace(opts.Target)
	}
	fmt.Fprint(stdout, sessionMutationSuccessMessage("Archived", target, name))
	return nil
}

func runSessionUnarchive(opts *cli.SessionOptions, root *cli.RootOptions, stdout io.Writer) error {
	endpoint, err := sessionRemoteEndpointForCommand(opts, root, "failed to parse -c overrides: ", false)
	if err != nil {
		return err
	}
	if endpoint != nil {
		clientRoot := sessionClientPreferenceRoot(root, opts)
		ctx := context.Background()
		client, clientErr := openSessionRemoteClient(ctx, endpoint, clientRoot)
		if clientErr != nil {
			return clientErr
		}
		defer client.close()
		return runRemoteSessionUnarchiveWithClient(ctx, client, opts, stdout)
	}
	if localEndpoint := resolveSessionLocalDaemonEndpoint(opts, root); localEndpoint != nil {
		ctx := context.Background()
		client, clientErr := connectSessionLocalDaemon(ctx, localEndpoint, opts, root)
		if clientErr != nil {
			return clientErr
		}
		if client != nil {
			defer client.close()
			return runRemoteSessionUnarchiveWithClient(ctx, client, opts, stdout)
		}
	}
	if err := loadSessionRuntimeConfigWithPrefix(opts, root, "failed to parse -c overrides: ", false); err != nil {
		return err
	}
	store := newSessionStore()
	target, err := resolveSessionMutationTarget(store, opts, sessionArchivedFilter(true))
	if err != nil {
		return err
	}
	name := ""
	if localSessionHasRollout(store, target, sessionArchivedFilter(true)) {
		result, closeRuntime, err := localSessionRouterRequest(store, appserver.MethodThreadUnarchive, appserver.ThreadUnarchiveParams{ThreadID: string(target)})
		if closeRuntime != nil {
			defer closeRuntime()
		}
		if err != nil {
			return err
		}
		response, ok := result.(*appserver.ThreadUnarchiveResponse)
		if ok && response.Thread != nil {
			name = remoteThreadDisplayName(response.Thread)
		}
	} else {
		record, err := store.Unarchive(target)
		if err != nil {
			return err
		}
		if record != nil {
			name = record.Title
		}
	}
	fmt.Fprint(stdout, sessionMutationSuccessMessage("Unarchived", target, name))
	return nil
}

func runSessionDelete(opts *cli.SessionOptions, root *cli.RootOptions, stdin io.Reader, stdout, stderr io.Writer) error {
	endpoint, err := sessionRemoteEndpointForCommand(opts, root, "failed to parse -c overrides: ", false)
	if err != nil {
		return err
	}
	if endpoint != nil {
		clientRoot := sessionClientPreferenceRoot(root, opts)
		ctx := context.Background()
		client, clientErr := openSessionRemoteClient(ctx, endpoint, clientRoot)
		if clientErr != nil {
			return clientErr
		}
		defer client.close()
		return runRemoteSessionDeleteWithClient(ctx, client, opts, stdin, stdout, stderr)
	}
	if localEndpoint := resolveSessionLocalDaemonEndpoint(opts, root); localEndpoint != nil {
		ctx := context.Background()
		client, clientErr := connectSessionLocalDaemon(ctx, localEndpoint, opts, root)
		if clientErr != nil {
			return clientErr
		}
		if client != nil {
			defer client.close()
			return runRemoteSessionDeleteWithClient(ctx, client, opts, stdin, stdout, stderr)
		}
	}
	if err := loadSessionRuntimeConfigWithPrefix(opts, root, "failed to parse -c overrides: ", false); err != nil {
		return err
	}
	store := newSessionStore()
	target, err := resolveSessionMutationTarget(store, opts, nil)
	if err != nil {
		return err
	}
	if opts == nil || !opts.Force {
		sessionName, err := sessionNameForDeletePrompt(store, target)
		if err != nil {
			return err
		}
		confirmed, err := confirmSessionDelete(stdin, stderr, target, sessionName)
		if err != nil {
			return err
		}
		if !confirmed {
			fmt.Fprintln(stdout, "Delete cancelled.")
			return nil
		}
	}
	if localSessionHasRollout(store, target, nil) {
		_, closeRuntime, err := localSessionRouterRequest(store, appserver.MethodThreadDelete, appserver.ThreadDeleteParams{ThreadID: string(target)})
		if closeRuntime != nil {
			defer closeRuntime()
		}
		if err != nil {
			return err
		}
	} else {
		threadIDs, err := store.SubtreeThreadIDs(target)
		if err != nil {
			return err
		}
		for _, threadID := range session.DeleteOrderForSubtree(threadIDs) {
			if err := store.Delete(threadID); err != nil && !errors.Is(err, session.ErrThreadNotFound) {
				return err
			}
		}
	}
	fmt.Fprint(stdout, sessionMutationSuccessMessage("Deleted", target, ""))
	return nil
}

func sessionNameForDeletePrompt(store *session.Store, target session.ThreadID) (string, error) {
	record, err := store.Read(target, true, false)
	if err == nil && record != nil {
		return strings.TrimSpace(record.Title), nil
	}
	if !errors.Is(err, session.ErrThreadNotFound) {
		return "", err
	}
	if name, found, nameErr := rollout.FindThreadNameByID(sessionCodexHome(store), string(target)); nameErr != nil {
		return "", nameErr
	} else if found {
		return strings.TrimSpace(name), nil
	}
	for _, archived := range []bool{false, true} {
		path, findErr := rollout.FindThreadPath(sessionCodexHome(store), string(target), archived)
		if findErr != nil {
			continue
		}
		fromRollout, readErr := rollout.RecordFromPath(path, archived)
		if readErr == nil && fromRollout != nil {
			return strings.TrimSpace(fromRollout.Title), nil
		}
	}
	return "", session.ErrThreadNotFound
}

func confirmSessionDelete(stdin io.Reader, stderr io.Writer, target session.ThreadID, sessionName string) (bool, error) {
	if !isSessionTerminal(stdin) || !isSessionTerminal(stderr) {
		return false, errors.New("cannot confirm session deletion without an interactive terminal; rerun with --force and a session UUID")
	}
	if strings.TrimSpace(sessionName) != "" {
		fmt.Fprintf(stderr, "Permanently delete session '%s' (%s)?\n", strings.TrimSpace(sessionName), target)
	} else {
		fmt.Fprintf(stderr, "Permanently delete session %s?\n", target)
	}
	fmt.Fprintln(stderr, "This cannot be undone. Subagent threads will also be deleted.")
	fmt.Fprint(stderr, "Continue? [y/N]: ")
	if flusher, ok := stderr.(interface{ Flush() error }); ok {
		if err := flusher.Flush(); err != nil {
			return false, err
		}
	}
	answer, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	answer = strings.TrimSpace(answer)
	return strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes"), nil
}

func isSessionTerminal(value any) bool {
	if value == nil {
		return false
	}
	if terminal, ok := value.(interface{ IsTerminal() bool }); ok {
		return terminal.IsTerminal()
	}
	file, ok := value.(*os.File)
	if !ok {
		return false
	}
	return prompt.IsTerminalFile(file)
}

func runSessionFork(opts *cli.SessionOptions, root *cli.RootOptions, stdin io.Reader, stdout, stderr io.Writer) error {
	if err := guardSessionTUIStart(opts, root, stdin, stderr); err != nil {
		return err
	}
	if err := validateSessionCloudOptions(opts, root); err != nil {
		return err
	}
	if err := loadSessionRuntimeConfigWithPrefix(opts, root, "Error parsing -c overrides: ", true); err != nil {
		return err
	}
	endpoint, err := resolveSessionRemoteEndpoint(opts, root)
	if err != nil {
		return err
	}
	if err := requireSessionTUIStreams(stdin, stdout); err != nil {
		return err
	}
	if sessionWorktreeRequested(root, opts) {
		if endpoint != nil {
			return errors.New("`--worktree` is only supported for local sessions")
		}
		return interactiveForkWorktreeStarter(context.Background(), interactiveSessionRoot(root, opts), opts, newSessionStore(), stdin, stdout, stderr)
	}
	if endpoint != nil {
		return runRemoteSessionFork(context.Background(), endpoint, sessionSearchMCPPreferenceRoot(root, opts), opts, stdout)
	}
	store := newSessionStore()
	if needsSessionPicker(opts) {
		return writeSessionPicker(stdout, store, "fork", opts)
	}
	target, err := resolveSessionTarget(store, opts)
	if err != nil {
		return err
	}
	if localSessionHasRollout(store, target, sessionArchivedFilter(false)) {
		forkParams := appserver.ThreadForkParams{ThreadID: string(target), HistoryMode: session.ForkAll}
		if effectiveSearchMCPPreference(sessionSearchMCPPreferenceRoot(root, opts)) {
			forkParams = applySearchMCPPreference(forkParams).(appserver.ThreadForkParams)
		}
		result, closeRuntime, err := localSessionRouterRequest(store, appserver.MethodThreadFork, forkParams)
		if closeRuntime != nil {
			defer closeRuntime()
		}
		if err != nil {
			return err
		}
		response, ok := result.(*appserver.ThreadForkResponse)
		if !ok || response.Thread == nil {
			return session.ErrThreadNotFound
		}
		return writeSessionSummary(stdout, "forked", sessionRecordFromAppServerThread(response.Thread, false))
	}
	forked, err := store.Fork(target, session.ForkOptions{Mode: session.ForkAll})
	if err != nil {
		return err
	}
	return writeSessionSummary(stdout, "forked", forked)
}

func newSessionStore() *session.Store {
	return session.NewStore(filepath.Join(auth.DefaultCodexHome(), "sessions"))
}

func localSessionHasRollout(store *session.Store, threadID session.ThreadID, archived *bool) bool {
	if store == nil || strings.TrimSpace(string(threadID)) == "" {
		return false
	}
	for _, archivedValue := range []bool{false, true} {
		if archived != nil && *archived != archivedValue {
			continue
		}
		if _, err := rollout.FindThreadPath(sessionCodexHome(store), string(threadID), archivedValue); err == nil {
			return true
		}
	}
	return false
}

func localSessionRouterRequest(store *session.Store, method appserver.Method, params any) (any, func(), error) {
	router, closeRouter, err := openLocalSessionRouter(store)
	if err != nil {
		return nil, nil, err
	}
	rawParams, err := json.Marshal(params)
	if err != nil {
		closeRouter()
		return nil, nil, err
	}
	response := router.Handle(&appserver.Request{ID: appserver.IntID(1), Method: method, Params: rawParams})
	if response.Error != nil {
		closeRouter()
		return nil, nil, errors.New(response.Error.Message)
	}
	return response.Result, closeRouter, nil
}

// openLocalSessionRouter builds the in-process router the TUI uses for local
// history operations. The state runtime is required for attached-thread
// filters, so saved side chats can be forked and discovered (#61343).
func openLocalSessionRouter(store *session.Store) (*appserver.Router, func(), error) {
	backend, err := openInteractiveLocalSessionBackend(context.Background(), store)
	if err != nil {
		return nil, nil, err
	}
	return backend.router, backend.Close, nil
}

func loadSessionRuntimeConfig(opts *cli.SessionOptions, root *cli.RootOptions) error {
	return loadSessionRuntimeConfigWithPrefix(opts, root, "", false)
}

// loadSessionRuntimeConfigWithPrefix merges every launch-scoped configuration
// input and runs the full local loader. It is only used by embedded session
// startup; explicit remote and local-daemon connections use the client loader
// below and avoid local execution checks.
func loadSessionRuntimeConfigWithPrefix(opts *cli.SessionOptions, root *cli.RootOptions, prefix string, silent bool) error {
	loadOpts := sessionClientConfigOptions(opts, root)
	if prefix != "" && len(loadOpts.RawOverrides) > 0 {
		if err := config.ValidateOverrides(loadOpts.RawOverrides); err != nil {
			message := prefix + err.Error()
			if silent {
				return exitMessagef("%s", message)
			}
			return errors.New(message)
		}
	}
	_, err := config.LoadEffectiveWithOptions(auth.DefaultCodexHome(), loadOpts)
	return err
}

// sessionClientConfigOptions merges root- and subcommand-scoped launch settings
// for client-only validation. The full loader is reserved for embedded startup.
func sessionClientConfigOptions(opts *cli.SessionOptions, root *cli.RootOptions) *config.EffectiveOptions {
	merged := sessionConfigRoot(opts, root)
	loadOpts := &config.EffectiveOptions{}
	if merged != nil {
		loadOpts.Profile = merged.Shared.Profile
		loadOpts.CWD = merged.Shared.CWD
		loadOpts.RawOverrides = append(loadOpts.RawOverrides, merged.ConfigOverrides...)
		loadOpts.EnableFeatures = append(loadOpts.EnableFeatures, merged.EnableFeatures...)
		loadOpts.DisableFeatures = append(loadOpts.DisableFeatures, merged.DisableFeatures...)
		loadOpts.StrictConfig = merged.StrictConfig
	}
	return loadOpts
}

// sessionConfigRoot merges the subcommand and root launch flags for daemon
// eligibility and client bootstrap. It preserves the existing full-loader
// behavior while making --profile and feature flags visible to the route.
func sessionConfigRoot(opts *cli.SessionOptions, root *cli.RootOptions) *cli.RootOptions {
	if root == nil && opts == nil {
		return nil
	}
	merged := interactiveSessionRoot(root, opts)
	if opts == nil {
		return merged
	}
	merged.StrictConfig = merged.StrictConfig || opts.StrictConfig
	return merged
}

// sessionClientPreferenceRoot merges launch options without pinning the search
// MCP preference through the full loader. The client loader supplies that value
// after validating only the client-visible configuration.
func sessionClientPreferenceRoot(root *cli.RootOptions, opts *cli.SessionOptions) *cli.RootOptions {
	merged := interactiveSessionRoot(root, opts)
	if opts != nil {
		if strings.TrimSpace(opts.Remote) != "" {
			merged.Remote = opts.Remote
		}
		if strings.TrimSpace(opts.RemoteAuthEnv) != "" {
			merged.RemoteAuthEnv = opts.RemoteAuthEnv
		}
		merged.Cloud = merged.Cloud || opts.Cloud
		if opts.CloudEnvironmentSet {
			merged.CloudEnvironment = opts.CloudEnvironment
			merged.CloudEnvironmentSet = true
		} else if strings.TrimSpace(opts.CloudEnvironment) != "" {
			merged.CloudEnvironment = opts.CloudEnvironment
		}
	}
	// Explicit remote commands never run a local search-MCP preference probe.
	// The bool is false because server-owned execution decides the preference.
	merged.PreferSearchMCP = searchMCPBoolPtr(false)
	return merged
}

func loadSessionClientConfigWithCWD(opts *cli.SessionOptions, root *cli.RootOptions, prefix string, silent bool, cwd string, replaceCWD bool) (*config.Config, error) {
	loadOpts := sessionClientConfigOptions(opts, root)
	if replaceCWD {
		loadOpts.CWD = canonicalSessionCWD(cwd)
	}
	if prefix != "" && len(loadOpts.RawOverrides) > 0 {
		if err := config.ValidateOverrides(loadOpts.RawOverrides); err != nil {
			message := prefix + err.Error()
			if silent {
				return nil, exitMessagef("%s", message)
			}
			return nil, errors.New(message)
		}
	}
	cfg, err := config.LoadEffectiveClientConfigWithOptions(auth.DefaultCodexHome(), loadOpts)
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

// loadSessionRemoteClientConfig mirrors Rust's explicit-remote bootstrap: the
// remote server owns login, execution, and the requested working directory, so
// the client config uses the caller's current directory only.
func loadSessionRemoteClientConfig(opts *cli.SessionOptions, root *cli.RootOptions, prefix string, silent bool) (*config.Config, error) {
	wd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	cfg, err := loadSessionClientConfigWithCWD(opts, root, prefix, silent, wd, true)
	if err != nil {
		if prefix != "" && strings.HasPrefix(err.Error(), prefix) {
			return nil, err
		}
		return nil, fmt.Errorf("failed to load config.toml: %w", err)
	}
	return cfg, nil
}

// loadSessionLocalDaemonClientConfig mirrors Rust's implicit-local-daemon
// bootstrap. An explicit existing --cd directory is canonicalized. A missing or
// executor-only directory is omitted so the daemon can still own execution.
func loadSessionLocalDaemonClientConfig(opts *cli.SessionOptions, root *cli.RootOptions, prefix string, silent bool) (*config.Config, error) {
	merged := sessionConfigRoot(opts, root)
	cwd := ""
	hasExplicitCWD := false
	if merged != nil {
		cwd = strings.TrimSpace(merged.Shared.CWD)
		hasExplicitCWD = cwd != ""
	}
	defaultEnvironmentRemote := defaultEnvironmentIsRemoteForSessionClient()
	if !hasExplicitCWD {
		wd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("failed to load configuration: %w", err)
		}
		cwd = wd
	} else if resolved := canonicalSessionCWD(cwd); resolved != "" {
		if info, statErr := os.Stat(resolved); statErr == nil && info.IsDir() {
			cwd = resolved
		} else {
			// Rust allows executor-only directories to be absent locally when
			// the default environment is remote; otherwise it is a real error.
			if !defaultEnvironmentRemote {
				if statErr == nil {
					statErr = errors.New("is not a directory")
				}
				return nil, fmt.Errorf("failed to resolve config cwd: %w", statErr)
			}
			cwd = ""
		}
	} else {
		cwd = ""
	}
	// Rust's config_cwd_for_app_server_target omits a remote-workspace cwd
	// when the caller supplied --cd (or a default cwd) but the directory is
	// unavailable locally. It preserves the current directory for an implicit
	// cwd and preserves an existing local directory as a project-config input.
	if defaultEnvironmentRemote && hasExplicitCWD {
		if merged == nil || !merged.Cloud {
			if strings.TrimSpace(cwd) != "" {
				cwd = ""
			}
		}
	}
	cfg, err := loadSessionClientConfigWithCWD(opts, root, prefix, silent, cwd, true)
	if err != nil {
		// Preserve malformed -c diagnostics verbatim; they are not config.toml
		// errors and callers rely on the command-specific prefix.
		if prefix != "" && strings.HasPrefix(err.Error(), prefix) {
			return nil, err
		}
		return nil, fmt.Errorf("failed to load configuration: %w", err)
	}
	return cfg, nil
}

// defaultEnvironmentIsRemoteForSessionClient mirrors Rust's
// PreparedEnvironmentManager::default_environment_is_remote for the daemon
// client bootstrap. An incomplete executor environment is treated like remote
// discovery for the purpose of omitting local project configuration.
func defaultEnvironmentIsRemoteForSessionClient() bool {
	if sessionDefaultEnvironmentIsRemoteFunc != nil {
		return sessionDefaultEnvironmentIsRemoteFunc()
	}
	snapshot, err := execserver.PrepareEnvironmentProviderFromCodexHome(auth.DefaultCodexHome())
	if err != nil {
		return true
	}
	return snapshot.DefaultEnvironmentIsRemote()
}

func canonicalSessionCWD(cwd string) string {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return ""
	}
	absolute, err := filepath.Abs(cwd)
	if err != nil {
		return filepath.Clean(cwd)
	}
	if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(absolute)
}

// resolveSessionLocalDaemonEndpoint returns the default daemon endpoint only
// when the route is eligible and an already-running socket answers. It never
// starts a daemon and never reuses one for workload identity, --no-daemon, or
// an explicit executor selection.
func resolveSessionLocalDaemonEndpoint(opts *cli.SessionOptions, root *cli.RootOptions) *appserverdaemon.RemoteAppServerEndpoint {
	if sessionLocalDaemonEndpointOverride != nil {
		return sessionLocalDaemonEndpointOverride(opts, root)
	}
	if opts == nil {
		return nil
	}
	merged := sessionConfigRoot(opts, root)
	if merged == nil || !optsCanReuseSessionDaemon(merged) {
		return nil
	}
	socketPath := defaultLocalDaemonSocketPath()
	probe := probeSessionLocalDaemonSocket
	if sessionLocalDaemonProbeFunc != nil {
		probe = sessionLocalDaemonProbeFunc
	}
	if strings.TrimSpace(socketPath) == "" || probe(socketPath) != nil {
		return nil
	}
	return appserverdaemon.NewUnixSocketEndpoint(socketPath)
}

// sessionConfigOverrideExclusion mirrors Rust daemon_startup::CONFIG_OVERRIDE_EXCLUSION
// used by the session command path.
const sessionConfigOverrideExclusion = "a command-line configuration override (-c, --enable, or --disable)"

// sessionDaemonConfigExclusion mirrors Rust daemon_startup::config_exclusion for
// session archive/unarchive/delete/queue commands. Unlike the interactive CLI
// eligibility predicate, this rule is independent of --search and accepts the
// replayable boolean features and TUI transcript switches.
func sessionDaemonConfigExclusion(root *cli.RootOptions) string {
	if root == nil {
		return ""
	}
	overrides, err := config.ParseOverrides(daemonRawLaunchOverridesWithoutSearch(root))
	if err != nil {
		return sessionConfigOverrideExclusion
	}
	for _, override := range overrides {
		allowed := false
		switch override.Path {
		case "suppress_unstable_features_warning", "tui.fullscreen_transcript":
			_, allowed = override.Value.(bool)
		case "tui":
			if table, ok := override.Value.(map[string]any); ok && len(table) == 1 {
				if _, present := table["fullscreen_transcript"]; present {
					_, allowed = table["fullscreen_transcript"].(bool)
				}
			}
		case "features":
			if table, ok := override.Value.(map[string]any); ok && len(table) > 0 {
				allowed = true
				for _, value := range table {
					if _, ok := value.(bool); !ok {
						allowed = false
						break
					}
				}
			}
		default:
			if name, ok := strings.CutPrefix(override.Path, "features."); ok && name != "" && !strings.Contains(name, ".") {
				_, allowed = override.Value.(bool)
			}
		}
		if !allowed {
			return sessionConfigOverrideExclusion
		}
	}
	if strings.TrimSpace(root.Shared.Profile) != "" {
		return "custom configuration loader"
	}
	if root.StrictConfig {
		return "--strict-config"
	}
	if root.Shared.DangerouslyBypassHookTrust {
		return "--dangerously-bypass-hook-trust"
	}
	return ""
}

func optsCanReuseSessionDaemon(root *cli.RootOptions) bool {
	if root == nil {
		return false
	}
	if root.Shared.NoDaemon {
		return false
	}
	if auth.IsWorkloadIdentitySelected() {
		return false
	}
	if strings.TrimSpace(os.Getenv(appserver.CodexExecServerURLEnvVar)) != "" {
		return false
	}
	return sessionDaemonConfigExclusion(root) == ""
}

func connectSessionLocalDaemon(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, opts *cli.SessionOptions, root *cli.RootOptions) (*remoteAppServerTUIClient, error) {
	cfg, err := loadSessionLocalDaemonClientConfig(opts, root, "failed to parse -c overrides: ", false)
	if err != nil {
		return nil, err
	}
	clientRoot := sessionClientPreferenceRoot(root, opts)
	clientRoot.PreferSearchMCP = searchMCPBoolPtr(searchMCPPreferenceEnabledFromConfig(cfg))
	if sessionOpenLocalDaemonClient != nil {
		return sessionOpenLocalDaemonClient(ctx, endpoint, clientRoot)
	}
	client, err := openSessionRemoteClient(ctx, endpoint, clientRoot)
	if err != nil {
		return nil, nil
	}
	return client, nil
}

func sessionRemoteEndpointForCommand(opts *cli.SessionOptions, root *cli.RootOptions, prefix string, silent bool) (*appserverdaemon.RemoteAppServerEndpoint, error) {
	endpoint, err := resolveSessionRemoteEndpoint(opts, root)
	if err != nil {
		return nil, err
	}
	if endpoint != nil {
		if _, err := loadSessionRemoteClientConfig(opts, root, prefix, silent); err != nil {
			return nil, err
		}
		return endpoint, nil
	}
	return nil, nil
}

// persistEmbeddedQueueGuard mirrors Rust ensure_no_local_daemon: once the
// embedded route is selected, a daemon that still owns storage must win before
// the embedded router can write a second queue.
func ensureNoLocalDaemonForQueue(codexHome string) error {
	socketPath := appserver.AppServerControlSocketPath(codexHome)
	if strings.TrimSpace(socketPath) == "" {
		return nil
	}
	probe := probeSessionLocalDaemonSocket
	if sessionLocalDaemonProbeFunc != nil {
		probe = sessionLocalDaemonProbeFunc
	}
	if probe(socketPath) == nil {
		return errors.New("cannot queue through an embedded app server while a local app-server daemon is running; remove configuration overrides or use --remote")
	}
	return nil
}

func resolveSessionRemoteEndpoint(opts *cli.SessionOptions, root *cli.RootOptions) (*appserverdaemon.RemoteAppServerEndpoint, error) {
	remoteRoot := mergedSessionRemoteOptions(opts, root)
	explicitRemote := strings.TrimSpace(remoteRoot.Remote) != "" || strings.TrimSpace(remoteRoot.RemoteAuthEnv) != ""
	// Rust #69107: a resume or fork launched with --cloud opens the hosted Cloud
	// backend instead of a local daemon or an explicit remote.
	if cloud, _, _ := mergedSessionCloudOptions(opts, root); cloud {
		if explicitRemote {
			return nil, errors.New("--cloud cannot use a remote app-server endpoint or workload identity")
		}
		return appserverdaemon.NewCloudEndpoint(), nil
	}
	// Rust #46088: --no-daemon cannot be combined with an explicit remote (the
	// session commands share the interactive CLI validation).
	if explicitRemote {
		var shared *cli.SharedOptions
		if opts != nil {
			shared = &opts.Shared
		}
		if interactiveRootNoDaemon(root, shared) {
			return nil, errors.New(daemonNoDaemonWithRemote)
		}
	}
	if !explicitRemote {
		return nil, nil
	}
	// Rust #46494: an explicit remote target rejects client workspace-root
	// overrides for the session commands too (the TUI resume/fork/archive paths
	// share the interactive CLI validation).
	if err := sessionRemoteWorkspaceRootError(opts, root); err != nil {
		return nil, err
	}
	return resolveInteractiveRemoteEndpoint(remoteRoot)
}

// sessionRemoteWorkspaceRootError mirrors the interactive check for the
// `codex resume|fork|archive|unarchive|delete|queue --remote` surface.
func sessionRemoteWorkspaceRootError(opts *cli.SessionOptions, root *cli.RootOptions) error {
	var addDirs []string
	var overrides []string
	remote := ""
	if root != nil {
		addDirs = append(addDirs, root.Shared.AddDirs...)
		overrides = append(overrides, root.ConfigOverrides...)
		remote = root.Remote
	}
	if opts != nil {
		addDirs = append(addDirs, opts.Shared.AddDirs...)
		overrides = append(overrides, opts.ConfigOverrides...)
		if strings.TrimSpace(opts.Remote) != "" {
			remote = opts.Remote
		}
	}
	return interactiveRemoteWorkspaceRootError(&cli.RootOptions{
		Remote:          remote,
		Shared:          cli.SharedOptions{AddDirs: addDirs},
		ConfigOverrides: overrides,
	})
}

func mergedSessionRemoteOptions(opts *cli.SessionOptions, root *cli.RootOptions) *cli.RootOptions {
	remote := ""
	remoteAuthEnv := ""
	if root != nil {
		remote = root.Remote
		remoteAuthEnv = root.RemoteAuthEnv
	}
	if opts != nil {
		if strings.TrimSpace(opts.Remote) != "" {
			remote = opts.Remote
		}
		if strings.TrimSpace(opts.RemoteAuthEnv) != "" {
			remoteAuthEnv = opts.RemoteAuthEnv
		}
	}
	return &cli.RootOptions{Remote: remote, RemoteAuthEnv: remoteAuthEnv}
}

type remoteSessionAction string

const (
	remoteSessionActionResume    remoteSessionAction = "resume"
	remoteSessionActionArchive   remoteSessionAction = "archive"
	remoteSessionActionDelete    remoteSessionAction = "delete"
	remoteSessionActionUnarchive remoteSessionAction = "unarchive"
	remoteSessionActionFork      remoteSessionAction = "fork"
)

type remoteResolvedSessionTarget struct {
	threadID string
	name     string
}

func runRemoteSessionResume(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions, opts *cli.SessionOptions, stdout io.Writer) error {
	client, err := openRemoteSessionClientWithRoot(ctx, endpoint, root)
	if err != nil {
		return err
	}
	defer client.close()
	if needsSessionPicker(opts) {
		return writeRemoteSessionPicker(ctx, client, stdout, "resume", opts)
	}
	target, err := resolveRemoteSessionTargetForResume(ctx, client, opts)
	if err != nil {
		return err
	}
	thread, err := remoteThreadRead(ctx, client, target.threadID, true)
	if err != nil {
		return err
	}
	// Rust #53816: a Guardian review thread cannot be resumed; point at its
	// parent session instead.
	parentThreadID := ""
	if thread.ParentThreadID != nil {
		parentThreadID = *thread.ParentThreadID
	}
	if err := validateResumeTargetSource(string(thread.Source), parentThreadID); err != nil {
		return err
	}
	return writeSessionSummary(stdout, "resumed", sessionRecordFromAppServerThread(thread, false))
}

func runRemoteSessionArchive(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions, opts *cli.SessionOptions, stdout io.Writer) error {
	client, err := openSessionRemoteClient(ctx, endpoint, root)
	if err != nil {
		return err
	}
	defer client.close()
	return runRemoteSessionArchiveWithClient(ctx, client, opts, stdout)
}

func runRemoteSessionArchiveWithClient(ctx context.Context, client *remoteAppServerTUIClient, opts *cli.SessionOptions, stdout io.Writer) error {
	target, err := resolveRemoteSessionMutationTarget(ctx, client, opts, remoteSessionActionArchive)
	if err != nil {
		return err
	}
	var response appserver.ThreadArchiveResponse
	if err := remoteSessionRequest(ctx, client, appserver.MethodThreadArchive, appserver.ThreadArchiveParams{ThreadID: target.threadID}, &response); err != nil {
		return err
	}
	fmt.Fprint(stdout, sessionMutationSuccessMessage("Archived", session.ThreadID(target.threadID), target.name))
	return nil
}

func runRemoteSessionUnarchive(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions, opts *cli.SessionOptions, stdout io.Writer) error {
	client, err := openSessionRemoteClient(ctx, endpoint, root)
	if err != nil {
		return err
	}
	defer client.close()
	return runRemoteSessionUnarchiveWithClient(ctx, client, opts, stdout)
}

func runRemoteSessionUnarchiveWithClient(ctx context.Context, client *remoteAppServerTUIClient, opts *cli.SessionOptions, stdout io.Writer) error {
	target, err := resolveRemoteSessionMutationTarget(ctx, client, opts, remoteSessionActionUnarchive)
	if err != nil {
		return err
	}
	var response appserver.ThreadUnarchiveResponse
	if err := remoteSessionRequest(ctx, client, appserver.MethodThreadUnarchive, appserver.ThreadUnarchiveParams{ThreadID: target.threadID}, &response); err != nil {
		return err
	}
	name := target.name
	if response.Thread != nil {
		name = remoteThreadDisplayName(response.Thread)
	}
	fmt.Fprint(stdout, sessionMutationSuccessMessage("Unarchived", session.ThreadID(target.threadID), name))
	return nil
}

func runRemoteSessionDelete(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions, opts *cli.SessionOptions, stdin io.Reader, stdout, stderr io.Writer) error {
	client, err := openSessionRemoteClient(ctx, endpoint, root)
	if err != nil {
		return err
	}
	defer client.close()
	return runRemoteSessionDeleteWithClient(ctx, client, opts, stdin, stdout, stderr)
}

func runRemoteSessionDeleteWithClient(ctx context.Context, client *remoteAppServerTUIClient, opts *cli.SessionOptions, stdin io.Reader, stdout, stderr io.Writer) error {
	target, err := resolveRemoteSessionMutationTarget(ctx, client, opts, remoteSessionActionDelete)
	if err != nil {
		return err
	}
	if opts == nil || !opts.Force {
		if target.name == "" {
			thread, err := remoteThreadRead(ctx, client, target.threadID, false)
			if err != nil {
				return err
			}
			target.name = remoteThreadDisplayName(thread)
		}
		confirmed, err := confirmSessionDelete(stdin, stderr, session.ThreadID(target.threadID), target.name)
		if err != nil {
			return err
		}
		if !confirmed {
			fmt.Fprintln(stdout, "Delete cancelled.")
			return nil
		}
	}
	var response appserver.ThreadDeleteResponse
	if err := remoteSessionRequest(ctx, client, appserver.MethodThreadDelete, appserver.ThreadDeleteParams{ThreadID: target.threadID}, &response); err != nil {
		return err
	}
	fmt.Fprint(stdout, sessionMutationSuccessMessage("Deleted", session.ThreadID(target.threadID), ""))
	return nil
}

func runRemoteSessionFork(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions, opts *cli.SessionOptions, stdout io.Writer) error {
	// Rust #43330: an explicit remote fork inherits the parent task's saved
	// permissions, so a launch override is refused before any request.
	if interactiveRemoteEndpointIsExplicitRemote(root) && hasExplicitRemotePermissionOverride(root) {
		return errors.New(remoteForkPermissionOverrideMessage)
	}
	client, err := openRemoteSessionClientWithRoot(ctx, endpoint, root)
	if err != nil {
		return err
	}
	defer client.close()
	if needsSessionPicker(opts) {
		return writeRemoteSessionPicker(ctx, client, stdout, "fork", opts)
	}
	target, err := resolveRemoteSessionTargetForResume(ctx, client, opts)
	if err != nil {
		return err
	}
	if threadParamsModeForEndpoint(endpoint) == ThreadParamsModeCloud {
		return runCloudRemoteSessionFork(ctx, client, target.threadID, stdout)
	}
	var response appserver.ThreadForkResponse
	params := appserver.ThreadForkParams{
		ThreadID:    target.threadID,
		HistoryMode: session.ForkAll,
	}
	if err := remoteSessionRequest(ctx, client, appserver.MethodThreadFork, params, &response); err != nil {
		return err
	}
	return writeSessionSummary(stdout, "forked", sessionRecordFromAppServerThread(response.Thread, false))
}

// runCloudRemoteSessionFork allocates a Cloud child conversation and writes its
// summary (Rust #69107). Cloud inherits the source configuration and chooses
// the child's environment, so no local launch settings travel. A child that was
// created but cannot be opened reports the `codex --cloud resume` command that
// opens it, so a retry never forks twice.
func runCloudRemoteSessionFork(ctx context.Context, client *remoteAppServerTUIClient, parentThreadID string, stdout io.Writer) error {
	thread, err := cloudForkOpenedChild(ctx, client, parentThreadID)
	if err != nil {
		return err
	}
	return writeSessionSummary(stdout, "forked", sessionRecordFromAppServerThread(thread, false))
}

func openRemoteSessionClient(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) (*remoteAppServerTUIClient, error) {
	return openRemoteSessionClientWithRoot(ctx, endpoint, nil)
}

func openRemoteSessionClientWithRoot(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions) (*remoteAppServerTUIClient, error) {
	client := &remoteAppServerTUIClient{
		endpoint:                 endpoint,
		root:                     root,
		threadParamsMode:         threadParamsModeForEndpoint(endpoint),
		preferSearchMcpCandidate: isLocalDaemonSearchMCPTarget(root, endpoint),
	}
	if err := client.connect(ctx); err != nil {
		return nil, err
	}
	if err := client.initialize(ctx); err != nil {
		client.close()
		return nil, err
	}
	return client, nil
}

// openRemoteExecClient connects the one-shot `codex exec --remote` client
// (Rust #61707): it identifies as codex_exec and never asks for human
// approval, so the server auto-declines anything the turn requests.
func openRemoteExecClient(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root ...*cli.RootOptions) (*remoteAppServerTUIClient, error) {
	var launchRoot *cli.RootOptions
	if len(root) > 0 {
		launchRoot = root[0]
	}
	client := &remoteAppServerTUIClient{
		endpoint:         endpoint,
		root:             launchRoot,
		threadParamsMode: threadParamsModeForEndpoint(endpoint),
		execClient:       true,
	}
	if err := client.connect(ctx); err != nil {
		return nil, err
	}
	if err := client.initialize(ctx); err != nil {
		client.close()
		return nil, err
	}
	return client, nil
}

func remoteSessionRequest(ctx context.Context, client *remoteAppServerTUIClient, method appserver.Method, params any, target any) error {
	id, err := client.sendRequest(ctx, method, params)
	if err != nil {
		return err
	}
	return client.waitResponse(ctx, id, target)
}

func resolveRemoteSessionTargetForResume(ctx context.Context, client *remoteAppServerTUIClient, opts *cli.SessionOptions) (remoteResolvedSessionTarget, error) {
	if opts != nil {
		if target := strings.TrimSpace(opts.Target); target != "" {
			if isUUIDLike(target) {
				return remoteResolvedSessionTarget{threadID: target}, nil
			}
			return lookupRemoteSessionByExactName(ctx, client, target, sessionCollectionActive, opts)
		}
		if opts.Last {
			thread, err := latestRemoteSession(ctx, client, opts)
			if err != nil {
				return remoteResolvedSessionTarget{}, err
			}
			return remoteSessionTargetFromThread(thread)
		}
	}
	return remoteResolvedSessionTarget{}, errors.New("SESSION_ID or --last is required")
}

func resolveRemoteSessionMutationTarget(ctx context.Context, client *remoteAppServerTUIClient, opts *cli.SessionOptions, action remoteSessionAction) (remoteResolvedSessionTarget, error) {
	if opts == nil {
		return remoteResolvedSessionTarget{}, errors.New("SESSION is required")
	}
	target := strings.TrimSpace(opts.Target)
	if isUUIDLike(target) {
		return remoteResolvedSessionTarget{threadID: target}, nil
	}
	switch action {
	case remoteSessionActionArchive:
		return lookupRemoteSessionByExactName(ctx, client, target, sessionCollectionActive, opts)
	case remoteSessionActionUnarchive:
		return lookupRemoteSessionByExactName(ctx, client, target, sessionCollectionArchived, opts)
	case remoteSessionActionDelete:
		// Rust #43315: delete resolves across both collections in one lookup so a
		// duplicate label in either collection is reported as ambiguous.
		thread, err := lookupRemoteSessionByName(ctx, client, target, []sessionCollection{sessionCollectionActive, sessionCollectionArchived}, opts)
		if err != nil {
			return remoteResolvedSessionTarget{}, err
		}
		if thread == nil {
			return remoteResolvedSessionTarget{}, fmt.Errorf("No active or archived session found matching '%s'.", target)
		}
		return remoteSessionTargetFromThread(thread)
	default:
		return lookupRemoteSessionByExactName(ctx, client, target, sessionCollectionActive, opts)
	}
}

func latestRemoteSession(ctx context.Context, client *remoteAppServerTUIClient, opts *cli.SessionOptions) (*appserver.Thread, error) {
	params := remoteThreadListParams(opts, false, 1)
	if cwd := latestSessionCWD(opts); cwd != "" {
		params.CWD = &appserver.ThreadListCwdFilter{Values: []string{cwd}}
	}
	response, err := client.discoverThreads(ctx, params)
	if err != nil {
		return nil, err
	}
	if len(response.Data) == 0 {
		return nil, session.ErrThreadNotFound
	}
	return &response.Data[0], nil
}

func remoteThreadRead(ctx context.Context, client *remoteAppServerTUIClient, threadID string, includeTurns bool) (*appserver.Thread, error) {
	var response appserver.ThreadReadResponse
	if err := remoteSessionRequest(ctx, client, appserver.MethodThreadRead, appserver.ThreadReadParams{ThreadID: threadID, IncludeTurns: includeTurns}, &response); err != nil {
		return nil, err
	}
	if response.Thread == nil {
		return nil, session.ErrThreadNotFound
	}
	if err := remoteTUIValidateThreadResponse(response.Thread, threadID); err != nil {
		return nil, err
	}
	return response.Thread, nil
}

func writeRemoteSessionPicker(ctx context.Context, client *remoteAppServerTUIClient, stdout io.Writer, action string, opts *cli.SessionOptions) error {
	if stdout == nil {
		return nil
	}
	records, err := listRemoteSessionPickerRecords(ctx, client, opts, sessionPickerPageSize)
	if err != nil {
		return err
	}
	if len(records) == 0 {
		fmt.Fprintf(stdout, "No sessions found to %s.\n", action)
		return nil
	}
	response := &sessionPickerResponse{
		Action:   action,
		Count:    len(records),
		Command:  action,
		Sessions: sessionPickerEntries(records),
		Hint:     fmt.Sprintf("Run `codex %s SESSION_ID` with one of these IDs.", action),
	}
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(response)
}

func listRemoteSessionPickerRecords(ctx context.Context, client *remoteAppServerTUIClient, opts *cli.SessionOptions, limit int) ([]session.Record, error) {
	if limit <= 0 {
		limit = sessionPickerPageSize
	}
	active, err := remoteSessionRecordsByArchived(ctx, client, opts, false, limit)
	if err != nil {
		return nil, err
	}
	records := active
	if opts != nil && opts.All {
		archived, err := remoteSessionRecordsByArchived(ctx, client, opts, true, limit)
		if err != nil {
			return nil, err
		}
		records = append(records, archived...)
	}
	sortSessionRecordsByRecency(records)
	if len(records) > limit {
		records = records[:limit]
	}
	return records, nil
}

func remoteSessionRecordsByArchived(ctx context.Context, client *remoteAppServerTUIClient, opts *cli.SessionOptions, archived bool, limit int) ([]session.Record, error) {
	params := remoteThreadListParams(opts, archived, limit)
	response, err := client.discoverThreads(ctx, params)
	if err != nil {
		return nil, err
	}
	records := make([]session.Record, 0, len(response.Data))
	for i := range response.Data {
		records = append(records, *sessionRecordFromAppServerThread(&response.Data[i], archived))
	}
	return records, nil
}

func remoteThreadListParams(opts *cli.SessionOptions, archived bool, limit int) appserver.ThreadListParams {
	if limit <= 0 {
		limit = sessionPickerPageSize
	}
	params := appserver.ThreadListParams{
		Limit:         &limit,
		SortKey:       appserver.SortRecencyAt,
		SortDirection: appserver.SortDesc,
		Archived:      &archived,
	}
	if opts == nil || !opts.IncludeNonInteractive {
		params.SourceKinds = []appserver.ThreadSourceKind{
			appserver.ThreadSourceKindCli,
			appserver.ThreadSourceKindVsCode,
		}
	}
	return params
}

func remoteSessionTargetFromThread(thread *appserver.Thread) (remoteResolvedSessionTarget, error) {
	if thread == nil || strings.TrimSpace(thread.ID) == "" {
		return remoteResolvedSessionTarget{}, session.ErrThreadNotFound
	}
	return remoteResolvedSessionTarget{
		threadID: strings.TrimSpace(thread.ID),
		name:     remoteThreadDisplayName(thread),
	}, nil
}

func remoteThreadDisplayName(thread *appserver.Thread) string {
	if thread == nil {
		return ""
	}
	if thread.Name != nil && strings.TrimSpace(*thread.Name) != "" {
		return strings.TrimSpace(*thread.Name)
	}
	return strings.TrimSpace(thread.Preview)
}

func remoteSessionSearchScope(archived bool) string {
	if archived {
		return "archived"
	}
	return "active"
}

func sessionRecordFromAppServerThread(thread *appserver.Thread, archived bool) *session.Record {
	if thread == nil {
		return &session.Record{}
	}
	record := &session.Record{
		ID:        session.ThreadID(strings.TrimSpace(thread.ID)),
		Title:     remoteThreadDisplayName(thread),
		Preview:   strings.TrimSpace(thread.Preview),
		Archived:  archived,
		CreatedAt: time.Unix(thread.CreatedAt, 0).UTC(),
		UpdatedAt: time.Unix(thread.UpdatedAt, 0).UTC(),
		Metadata: session.Metadata{
			CWD:           strings.TrimSpace(thread.CWD),
			ModelProvider: strings.TrimSpace(thread.ModelProvider),
			Source:        string(thread.Source),
			Extra:         cloneSessionExtra(thread.Extra),
		},
	}
	if thread.ThreadSource != nil {
		record.Metadata.ThreadSource = string(*thread.ThreadSource)
	}
	if thread.RecencyAt != nil && *thread.RecencyAt > 0 {
		record.RecencyAt = time.Unix(*thread.RecencyAt, 0).UTC()
	}
	for _, turn := range thread.Turns {
		for _, item := range turn.Items {
			record.Items = append(record.Items, session.Item{
				ID: item.ID, Type: item.Type, Role: item.Role, Text: item.Text,
				CreatedAt: time.UnixMilli(item.CreatedAt).UTC(), Data: item.Data,
			})
		}
	}
	// Preserve the legacy summary item count for thread/read responses that
	// intentionally omit turn items.
	if len(record.Items) == 0 && len(thread.Turns) > 0 {
		record.Items = make([]session.Item, len(thread.Turns))
	}
	return record
}

func cloneSessionExtra(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

func sessionMutationSuccessMessage(action string, sessionID session.ThreadID, sessionName string) string {
	sessionName = strings.TrimSpace(sessionName)
	if sessionName != "" {
		return fmt.Sprintf("%s session %s (%s).\n", action, sessionName, sessionID)
	}
	return fmt.Sprintf("%s session %s.\n", action, sessionID)
}

func needsSessionPicker(opts *cli.SessionOptions) bool {
	if opts == nil {
		return true
	}
	return strings.TrimSpace(opts.Target) == "" && !opts.Last
}

func resolveSessionTarget(store *session.Store, opts *cli.SessionOptions) (session.ThreadID, error) {
	if opts != nil {
		if target := strings.TrimSpace(opts.Target); target != "" {
			if isUUIDLike(target) {
				return session.ThreadID(target), nil
			}
			return sessionIDByName(store, opts, target)
		}
		if opts.Last {
			return latestSessionID(store, opts)
		}
	}
	return "", errors.New("SESSION_ID or --last is required")
}

func resolveSessionMutationTarget(store *session.Store, opts *cli.SessionOptions, archived *bool) (session.ThreadID, error) {
	target := ""
	if opts != nil {
		target = strings.TrimSpace(opts.Target)
	}
	if isUUIDLike(target) {
		return session.ThreadID(target), nil
	}
	return sessionIDByNameWithArchiveFilter(store, target, archived)
}

func latestSessionID(store *session.Store, opts *cli.SessionOptions) (session.ThreadID, error) {
	records, err := sessionPickerRecords(store, opts)
	if err != nil {
		return "", err
	}
	// Rust #56308: `resume --last`/`fork --last` stay directory-scoped unless
	// --all explicitly widens the search.
	cwd := latestSessionCWD(opts)
	for i := range records {
		if cwd != "" && !codextui.PathsMatch(records[i].Metadata.CWD, cwd) {
			continue
		}
		return records[i].ID, nil
	}
	return "", session.ErrThreadNotFound
}

// latestSessionCWD resolves the directory scope for a --last lookup. Rust
// latest_session_cwd_filter: --all clears the scope, an explicit launch cwd
// wins, and otherwise the process working directory is used.
func latestSessionCWD(opts *cli.SessionOptions) string {
	if opts != nil {
		if opts.All {
			return ""
		}
		if cwd := strings.TrimSpace(opts.Shared.CWD); cwd != "" {
			return cwd
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		return cwd
	}
	return ""
}

const (
	// resumeApproveForMeNoSelectionMessage mirrors Rust lib.rs #63589: the
	// preset needs an explicitly selected conversation to scope to.
	resumeApproveForMeNoSelectionMessage = "No conversation selected to resume with --approve-for-me."
	// resumeApproveForMeWorkspaceMessage mirrors resume_permissions.rs
	// initial_resume_update: the loaded thread must run in the launch workspace.
	resumeApproveForMeWorkspaceMessage = "Cannot apply --approve-for-me to a different workspace."
)

// sessionResumeApproveForMe reports whether this launch selected Rust's
// `resume --approve-for-me` preset. The flag is parsed into the shared options
// of both the resume command and the global launch surface.
func sessionResumeApproveForMe(opts *cli.SessionOptions, root *cli.RootOptions) bool {
	if opts != nil && opts.Shared.ApproveForMe {
		return true
	}
	return root != nil && root.Shared.ApproveForMe
}

// resumeApproveForMeLaunchCWD is the workspace the preset was resolved for:
// the explicit --cd of either scope, otherwise the process directory.
func resumeApproveForMeLaunchCWD(opts *cli.SessionOptions, root *cli.RootOptions) string {
	if opts != nil {
		if cwd := strings.TrimSpace(opts.Shared.CWD); cwd != "" {
			return filepath.Clean(cwd)
		}
	}
	if root != nil {
		if cwd := strings.TrimSpace(root.Shared.CWD); cwd != "" {
			return filepath.Clean(cwd)
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		return filepath.Clean(cwd)
	}
	return ""
}

// resumeApproveForMeRequestedRoots is the set of directories the preset grants:
// the launch workspace plus every --add-dir of either scope.
func resumeApproveForMeRequestedRoots(opts *cli.SessionOptions, root *cli.RootOptions, cwd string) []string {
	if cwd == "" {
		return nil
	}
	roots := []string{cwd}
	seen := map[string]bool{cwd: true}
	add := func(list []string) {
		for _, raw := range list {
			root := strings.TrimSpace(raw)
			if root == "" {
				continue
			}
			if !filepath.IsAbs(root) {
				root = filepath.Join(cwd, root)
			}
			root = filepath.Clean(root)
			if seen[root] {
				continue
			}
			seen[root] = true
			roots = append(roots, root)
		}
	}
	if opts != nil {
		add(opts.Shared.AddDirs)
	}
	if root != nil {
		add(root.Shared.AddDirs)
	}
	return roots
}

// sessionRecordRuntimeWorkspaceRoots reads the thread's saved runtime roots so
// the preset can reject a conversation that reaches outside the launch
// workspace, like Rust's `active_roots ⊆ requested_roots` check.
func sessionRecordRuntimeWorkspaceRoots(record *session.Record) []string {
	if record == nil || record.Metadata.Extra == nil {
		return nil
	}
	raw, ok := record.Metadata.Extra["runtime_workspace_roots"]
	if !ok {
		return nil
	}
	switch values := raw.(type) {
	case []string:
		return append([]string(nil), values...)
	case []any:
		roots := make([]string, 0, len(values))
		for _, value := range values {
			if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
				roots = append(roots, strings.TrimSpace(text))
			}
		}
		return roots
	}
	return nil
}

// validateResumeApproveForMeWorkspace mirrors Rust's initial_resume_update
// check: the loaded conversation must report the launch workspace, and every
// active runtime root must stay inside the requested set.
func validateResumeApproveForMeWorkspace(opts *cli.SessionOptions, root *cli.RootOptions, threadCWD string, activeRoots []string) error {
	cwd := resumeApproveForMeLaunchCWD(opts, root)
	if cwd == "" {
		return nil
	}
	if threadCWD = strings.TrimSpace(threadCWD); threadCWD != "" && !remoteTUISameCWD(threadCWD, cwd) {
		return errors.New(resumeApproveForMeWorkspaceMessage)
	}
	requested := resumeApproveForMeRequestedRoots(opts, root, cwd)
	for _, active := range activeRoots {
		active = strings.TrimSpace(active)
		if active == "" {
			continue
		}
		inside := false
		for _, allowed := range requested {
			if remoteTUISameCWD(active, allowed) {
				inside = true
				break
			}
		}
		if !inside {
			return errors.New(resumeApproveForMeWorkspaceMessage)
		}
	}
	return nil
}

// applyResumeApproveForMePreset resolves the resume preset under the resumed
// conversation's workspace and persists it as that thread's settings, the way
// Rust sends thread/settings/update after thread/resume. The preset stays out
// of the launch configuration, so later /new and /resume pick their own
// permissions.
func applyResumeApproveForMePreset(store *session.Store, opts *cli.SessionOptions, root *cli.RootOptions, target session.ThreadID, threadCWD string, activeRoots []string) error {
	if err := validateResumeApproveForMeWorkspace(opts, root, threadCWD, activeRoots); err != nil {
		return err
	}
	cwd := resumeApproveForMeLaunchCWD(opts, root)
	if cwd == "" {
		cwd = strings.TrimSpace(threadCWD)
	}
	preset, err := resolveResumeApproveForMePreset(store)
	if err != nil {
		return err
	}
	policy := string(preset.ApprovalPolicy)
	reviewer := string(preset.ApprovalsReviewer)
	sandboxMode := string(preset.SandboxMode)
	// The metadata is the embedded store's thread-settings surface when a Go
	// snapshot exists; a Rust-only rollout has none, and the snapshot below is
	// what an embedded resume restores in either case.
	if store != nil {
		if _, readErr := store.Read(target, true, false); readErr == nil {
			if _, err := store.UpdateMetadata(target, &session.MetadataPatch{
				ApprovalPolicy: &policy,
				SandboxPolicy:  &sandboxMode,
			}, true); err != nil {
				return err
			}
		}
	}
	return appendResumeApproveForMeRolloutSettings(store, target, cwd, policy, reviewer, preset.SandboxMode)
}

// resolveResumeApproveForMePreset resolves Rust #63589's --approve-for-me
// preset under the resumed conversation's managed requirements: a managed
// allow-list replaces a disallowed preset value with the requirement default,
// and a malformed requirements file stops the resume before any settings are
// written.
func resolveResumeApproveForMePreset(store *session.Store) (config.ManagedPermissionRequest, error) {
	request := config.ManagedPermissionRequest{
		ApprovalPolicy:    sandbox.ApprovalOnRequest,
		ApprovalsReviewer: config.ApprovalsReviewerAutoReview,
		SandboxMode:       sandbox.SandboxWorkspaceWrite,
	}
	requirements, err := config.LoadManagedRequirements(sessionCodexHome(store), nil)
	if err != nil {
		return request, fmt.Errorf("cannot verify managed requirements for --approve-for-me: %w", err)
	}
	resolved, _, err := config.ResolveManagedPermissionRequest(requirements, request)
	if err != nil {
		return request, fmt.Errorf("cannot resolve --approve-for-me against managed requirements: %w", err)
	}
	return resolved, nil
}

// resumeApproveForMePermissionProfile maps the resolved sandbox mode to the
// permission profile checkpointed with the preset.
func resumeApproveForMePermissionProfile(mode sandbox.SandboxMode) (sandbox.PermissionProfile, bool) {
	switch mode {
	case sandbox.SandboxWorkspaceWrite:
		return sandbox.WorkspaceWritePermissionProfile(), true
	case sandbox.SandboxReadOnly:
		return sandbox.ReadOnlyPermissionProfile(), true
	case sandbox.SandboxDangerFullAccess:
		return sandbox.FullAccessPermissionProfile(), true
	default:
		return sandbox.PermissionProfile{}, false
	}
}

// appendResumeApproveForMeRolloutSettings writes the thread-settings snapshot
// that Rust's thread/settings/update checkpoints, so exec/TUI resumes restore
// on-request approvals, the auto reviewer and workspace-write.
func appendResumeApproveForMeRolloutSettings(store *session.Store, target session.ThreadID, cwd string, policy string, reviewer string, mode sandbox.SandboxMode) error {
	if store == nil {
		return nil
	}
	path, found, err := rollout.FindRolloutPathByRolloutID(sessionCodexHome(store), string(target))
	if err != nil || !found || strings.TrimSpace(path) == "" {
		return nil
	}
	recorder, err := rollout.Resume(path)
	if err != nil {
		return err
	}
	defer recorder.Close()
	profile, ok := resumeApproveForMePermissionProfile(mode)
	if !ok {
		return fmt.Errorf("cannot checkpoint unsupported sandbox mode %q for --approve-for-me", mode)
	}
	profileJSON, err := sandbox.RuntimePermissionProfileJSON(profile)
	if err != nil {
		return err
	}
	roots := []string{cwd}
	requested := reviewer
	settings := rollout.ThreadSettingsApplied{
		ApprovalPolicy:             policy,
		ApprovalsReviewer:          reviewer,
		RequestedApprovalsReviewer: &requested,
		PermissionProfile:          json.RawMessage(profileJSON),
		CWD:                        cwd,
		RuntimeWorkspaceRoots:      &roots,
	}
	if err := recorder.AppendThreadSettingsAppliedSnapshot(string(target), settings, time.Now().UTC()); err != nil {
		return err
	}
	return confirmResumeApproveForMeSettings(store, target, path, policy, string(mode), settings)
}

// confirmResumeApproveForMeSettings reads back what an embedded resume just
// checkpointed before the initial prompt is submitted: the thread metadata must
// carry the preset's approval policy and sandbox mode, and the newest owned
// thread-settings snapshot must equal the one written (Rust #63589 reads the
// loaded conversation's approval and sandbox settings back and stops the resume
// when the server cannot confirm them).
func confirmResumeApproveForMeSettings(store *session.Store, target session.ThreadID, path string, policy string, sandboxMode string, want rollout.ThreadSettingsApplied) error {
	record, err := store.Read(target, true, false)
	switch {
	case err == nil:
		if record.Metadata.ApprovalPolicy != policy || record.Metadata.SandboxPolicy != sandboxMode {
			return fmt.Errorf("cannot confirm --approve-for-me settings: metadata reports approval %q and sandbox %q", record.Metadata.ApprovalPolicy, record.Metadata.SandboxPolicy)
		}
	case errors.Is(err, session.ErrThreadNotFound):
		// A Rust-only conversation has no Go snapshot; the checkpointed
		// settings snapshot below is the surface an embedded resume restores.
	default:
		return fmt.Errorf("cannot confirm --approve-for-me settings: %w", err)
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		return fmt.Errorf("cannot confirm --approve-for-me settings: %w", err)
	}
	persisted, ok := rollout.LatestPersistedOwnedThreadSettingsApplied(string(target), lines)
	if !ok || !rollout.ThreadSettingsAppliedEqual(persisted, want) {
		return errors.New("cannot confirm --approve-for-me settings: the resumed conversation did not accept them")
	}
	return nil
}

func sessionIDByName(store *session.Store, opts *cli.SessionOptions, name string) (session.ThreadID, error) {
	var legacyIDs []session.ThreadID
	seen := map[session.ThreadID]bool{}
	if store != nil {
		includeNonInteractive := opts != nil && opts.IncludeNonInteractive
		candidates, err := rollout.FindThreadMetaCandidatesByNameInCollection(sessionCodexHome(store), name, false, nil, nil)
		if err != nil {
			return "", err
		}
		for _, candidate := range candidates {
			if candidate.Meta == nil || !resumableSessionSource(candidate.Meta.Source, includeNonInteractive) {
				continue
			}
			id := session.ThreadID(candidate.Meta.ID)
			if !seen[id] {
				seen[id] = true
				legacyIDs = append(legacyIDs, id)
			}
		}
	}
	records, err := sessionPickerRecords(store, opts)
	if err != nil {
		return "", err
	}
	recordIDs := make([]session.ThreadID, 0, len(records))
	for index := range records {
		if localSessionLabel(records[index]) != name {
			continue
		}
		id := records[index].ID
		if !seen[id] {
			seen[id] = true
			recordIDs = append(recordIDs, id)
		}
	}
	ids := append(legacyIDs, recordIDs...)
	if len(ids) == 0 {
		return "", fmt.Errorf("Session not found: %s", name)
	}
	if len(ids) > 1 {
		// Rust #43315: distinct label matches must be disambiguated by UUID.
		return "", ambiguousSessionNameError(name, string(ids[0]), string(ids[1]))
	}
	return ids[0], nil
}

func sessionIDByNameWithArchiveFilter(store *session.Store, name string, archived *bool) (session.ThreadID, error) {
	if store == nil {
		return "", errors.New("session store is nil")
	}
	// Rust stores thread names as Option<String>, so an empty target can never
	// equal an unnamed session and reports the same miss as any other label.
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("No %s session found matching '%s'.", sessionMutationSearchScope(archived), name)
	}
	var ids []session.ThreadID
	seen := map[session.ThreadID]bool{}
	add := func(id session.ThreadID) {
		if strings.TrimSpace(string(id)) == "" || seen[id] {
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}
	// Rust 9c8f9ce897: local workspaces trust SQLite names first, then scan and
	// repair only after a miss or an unusable rollout path. Rust #43315: every
	// match is collected so a duplicate label is rejected rather than resolved
	// to the most recent entry.
	for _, id := range sessionIDsBySQLiteName(store, name, archived) {
		add(id)
	}
	for _, archivedValue := range []bool{false, true} {
		if archived != nil && *archived != archivedValue {
			continue
		}
		candidates, err := rollout.FindThreadMetaCandidatesByNameInCollection(sessionCodexHome(store), name, archivedValue, nil, nil)
		if err != nil {
			return "", err
		}
		for _, candidate := range candidates {
			if candidate.Meta != nil && interactiveSessionSource(candidate.Meta.Source) {
				add(session.ThreadID(candidate.Meta.ID))
			}
		}
	}
	var records []session.Record
	if archived == nil || !*archived {
		active, err := listSessionsByArchived(store, false)
		if err != nil {
			return "", err
		}
		records = append(records, active...)
	}
	if archived == nil || *archived {
		inactive, err := listSessionsByArchived(store, true)
		if err != nil {
			return "", err
		}
		records = append(records, inactive...)
	}
	for i := range records {
		if !isInteractiveSession(&records[i]) {
			continue
		}
		if localSessionLabel(records[i]) == name {
			add(records[i].ID)
		}
	}
	if len(ids) == 0 {
		return "", fmt.Errorf("No %s session found matching '%s'.", sessionMutationSearchScope(archived), name)
	}
	if len(ids) > 1 {
		// Rust #43315: distinct label matches must be disambiguated by UUID.
		return "", ambiguousSessionNameError(name, string(ids[0]), string(ids[1]))
	}
	return ids[0], nil
}

func sessionIDBySQLiteName(store *session.Store, name string, archived *bool) (session.ThreadID, bool) {
	ids := sessionIDsBySQLiteName(store, name, archived)
	if len(ids) == 0 {
		return "", false
	}
	return ids[0], true
}

// sessionIDsBySQLiteName returns every valid state-database match for a label,
// newest first (Rust #43315 enumerates all matches before deciding).
func sessionIDsBySQLiteName(store *session.Store, name string, archived *bool) []session.ThreadID {
	if store == nil {
		return nil
	}
	codexHome := sessionCodexHome(store)
	sqliteConfig, err := state.SqliteConfigForCodexHome(codexHome)
	if err != nil {
		return nil
	}
	runtime, err := state.InitStateRuntime(context.Background(), sqliteConfig, "openai")
	if err != nil {
		return nil
	}
	defer runtime.Close()
	var candidates []state.ThreadListRow
	for _, archivedValue := range []bool{false, true} {
		if archived != nil && *archived != archivedValue {
			continue
		}
		rows, err := runtime.ListThreadRowsByName(context.Background(), name, archivedValue)
		if err != nil {
			continue
		}
		for _, row := range rows {
			if sqliteSessionRolloutValid(codexHome, row, archivedValue) {
				candidates = append(candidates, row)
			}
		}
	}
	ids := make([]session.ThreadID, 0, len(candidates))
	seen := map[session.ThreadID]bool{}
	for _, candidate := range candidates {
		id := session.ThreadID(candidate.ID)
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

func sqliteSessionRolloutValid(codexHome string, row state.ThreadListRow, archived bool) bool {
	path := strings.TrimSpace(row.RolloutPath)
	if path == "" || strings.TrimSpace(row.ID) == "" {
		return false
	}
	root := filepath.Join(codexHome, rollout.SessionsSubdir)
	if archived {
		root = filepath.Join(codexHome, rollout.ArchivedSessionsSubdir)
	}
	if !pathWithinSessionRoot(root, path) {
		return false
	}
	if _, err := os.Stat(path); err != nil {
		return false
	}
	meta, err := rollout.FirstSessionMeta(path)
	if err != nil || meta == nil || strings.TrimSpace(meta.ID) != row.ID {
		return false
	}
	return true
}

func pathWithinSessionRoot(root string, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}

func sessionMutationSearchScope(archived *bool) string {
	if archived == nil {
		return "active or archived"
	}
	if *archived {
		return "archived"
	}
	return "active"
}

func sessionArchivedFilter(archived bool) *bool {
	value := archived
	return &value
}

func isUUIDLike(value string) bool {
	value = strings.TrimSpace(value)
	if len(value) != 36 {
		return false
	}
	for i, r := range value {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
				return false
			}
		}
	}
	return true
}

func writeSessionSummary(stdout io.Writer, action string, record *session.Record) error {
	if stdout == nil {
		return nil
	}
	if record == nil {
		return errors.New("session record is nil")
	}
	payload := struct {
		Action    string           `json:"action"`
		ID        session.ThreadID `json:"id"`
		Title     string           `json:"title,omitempty"`
		Preview   string           `json:"preview,omitempty"`
		Archived  bool             `json:"archived"`
		ItemCount int              `json:"itemCount"`
	}{
		Action:    action,
		ID:        record.ID,
		Title:     record.Title,
		Preview:   record.Preview,
		Archived:  record.Archived,
		ItemCount: len(record.Items),
	}
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(&payload)
}

func writeSessionPicker(stdout io.Writer, store *session.Store, action string, opts *cli.SessionOptions) error {
	if stdout == nil {
		return nil
	}
	records, err := listSessionPickerRecords(store, opts, sessionPickerPageSize)
	if err != nil {
		return err
	}
	if len(records) == 0 {
		fmt.Fprintf(stdout, "No sessions found to %s.\n", action)
		return nil
	}
	response := &sessionPickerResponse{
		Action:   action,
		Count:    len(records),
		Command:  action,
		Sessions: sessionPickerEntries(records),
		Hint:     fmt.Sprintf("Run `codex %s SESSION_ID` with one of these IDs.", action),
	}
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(response)
}

func listSessionPickerRecords(store *session.Store, opts *cli.SessionOptions, limit int) ([]session.Record, error) {
	records, err := sessionPickerRecords(store, opts)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = sessionPickerPageSize
	}
	if len(records) > limit {
		records = records[:limit]
	}
	return records, nil
}

// sessionPickerRecords returns every filtered session so label resolution can
// inspect all matches before deciding uniqueness. The picker-facing helper
// applies its display limit only after this complete set is built.
func sessionPickerRecords(store *session.Store, opts *cli.SessionOptions) ([]session.Record, error) {
	if store == nil {
		return nil, errors.New("session store is nil")
	}
	// Rust lists resume-picker rows from the state database first and only
	// falls back to scanning rollout files when the database has no usable
	// page (codex-rs/tui/src/resume_picker.rs: PageLoadMode::StateDbOnly).
	// Go's JSON thread store keeps full item histories, so reading it just to
	// resolve session labels or --last is prohibitively slow.
	if records, ok := sessionPickerStateRecords(store, opts); ok {
		return records, nil
	}
	records, err := listSessionsByArchived(store, false)
	if err != nil {
		return nil, err
	}
	if opts != nil && opts.All {
		archived, err := listSessionsByArchived(store, true)
		if err != nil {
			return nil, err
		}
		records = append(records, archived...)
	}
	records = filterSessionPickerRecords(records, opts)
	sortSessionRecordsByRecency(records)
	return records, nil
}

// sessionPickerStateRecords projects the indexed thread metadata into picker
// records. It reports false when the state database is unavailable, still
// being backfilled, or empty so the caller can fall back to the filesystem.
func sessionPickerStateRecords(store *session.Store, opts *cli.SessionOptions) ([]session.Record, bool) {
	codexHome := sessionCodexHome(store)
	if codexHome == "" {
		return nil, false
	}
	sqliteConfig, err := state.SqliteConfigForCodexHome(codexHome)
	if err != nil {
		return nil, false
	}
	runtime, err := state.InitStateRuntime(context.Background(), sqliteConfig, "openai")
	if err != nil {
		return nil, false
	}
	defer func() { _ = runtime.Close() }()
	backfill, err := runtime.GetBackfillState(context.Background())
	if err != nil || backfill.Status != state.BackfillComplete {
		return nil, false
	}
	rows, err := runtime.ListThreadRows(context.Background())
	if err != nil || len(rows) == 0 {
		return nil, false
	}
	indexedNames := appserver.IndexedThreadNamesForRows(codexHome, rows)
	var records []session.Record
	for _, archived := range []bool{false, true} {
		if archived && !(opts != nil && opts.All) {
			continue
		}
		listOptions := session.ListOptions{
			Archived:      archived,
			SortKey:       session.SortRecencyAt,
			SortDirection: session.SortDesc,
		}
		projected := appserver.RecordsFromStateRows(rows, indexedNames, listOptions)
		page, listErr := session.ListRecords(projected, listOptions)
		if listErr != nil {
			return nil, false
		}
		records = append(records, page.Records...)
	}
	records = filterSessionPickerRecords(records, opts)
	sortSessionRecordsByRecency(records)
	return records, true
}

func listSessionsByArchived(store *session.Store, archived bool) ([]session.Record, error) {
	page, err := store.List(session.ListOptions{
		SortKey:        session.SortRecencyAt,
		SortDirection:  session.SortDesc,
		Archived:       archived,
		IncludeHistory: false,
	})
	if err != nil {
		return nil, err
	}
	records := append([]session.Record(nil), page.Records...)
	ids := make(map[string]struct{}, len(records))
	for i := range records {
		ids[string(records[i].ID)] = struct{}{}
	}
	rolloutPage, rolloutErr := rollout.ListThreads(sessionCodexHome(store), rollout.ListOptions{
		Archived: archived, PageSize: 0, RequirePreview: true,
	})
	if rolloutErr == nil {
		for i := range rolloutPage.Items {
			threadID := rolloutPage.Items[i].ThreadID
			if _, exists := ids[threadID]; exists {
				continue
			}
			record := rollout.RecordFromThreadItem(rolloutPage.Items[i])
			if record == nil {
				continue
			}
			records = append(records, *record)
			ids[threadID] = struct{}{}
		}
	}
	if names, nameErr := rollout.FindThreadNamesByIDs(sessionCodexHome(store), ids); nameErr == nil {
		for i := range records {
			if name, ok := names[string(records[i].ID)]; ok {
				records[i].Title = name
			}
		}
	}
	return records, nil
}

func sessionCodexHome(store *session.Store) string {
	if store == nil {
		return ""
	}
	root := store.Root()
	if filepath.Base(root) == rollout.SessionsSubdir {
		return filepath.Dir(root)
	}
	return root
}

func interactiveSessionSource(source string) bool {
	return resumableSessionSource(source, false)
}

func filterSessionPickerRecords(records []session.Record, opts *cli.SessionOptions) []session.Record {
	if len(records) == 0 {
		return nil
	}
	includeNonInteractive := opts != nil && opts.IncludeNonInteractive
	filtered := make([]session.Record, 0, len(records))
	for i := range records {
		record := &records[i]
		if !resumableSessionSource(record.Metadata.Source, includeNonInteractive) {
			continue
		}
		filtered = append(filtered, *record)
	}
	return filtered
}

func isInteractiveSession(record *session.Record) bool {
	if record == nil {
		return false
	}
	return interactiveSessionSource(record.Metadata.Source)
}

func resumableSessionSource(source string, includeNonInteractive bool) bool {
	source = normalizeSessionSource(source)
	switch source {
	case "", "cli", "vscode":
		return true
	case "exec", "appserver":
		return includeNonInteractive
	default:
		return false
	}
}

func normalizeSessionSource(source string) string {
	source = strings.ToLower(strings.TrimSpace(source))
	return strings.NewReplacer("_", "", "-", "", "/", "", ":", "", " ", "").Replace(source)
}

func sortSessionRecordsByRecency(records []session.Record) {
	sort.SliceStable(records, func(i int, j int) bool {
		left := sessionRecordRecency(&records[i])
		right := sessionRecordRecency(&records[j])
		if left.Equal(right) {
			return records[i].ID > records[j].ID
		}
		return left.After(right)
	})
}

func sessionRecordRecency(record *session.Record) time.Time {
	if record == nil {
		return time.Time{}
	}
	if !record.RecencyAt.IsZero() {
		return record.RecencyAt
	}
	if !record.UpdatedAt.IsZero() {
		return record.UpdatedAt
	}
	return record.CreatedAt
}

func sessionPickerEntries(records []session.Record) []*sessionPickerEntry {
	entries := make([]*sessionPickerEntry, 0, len(records))
	for i := range records {
		entries = append(entries, sessionPickerEntryFromRecord(&records[i]))
	}
	return entries
}

func sessionPickerEntryFromRecord(record *session.Record) *sessionPickerEntry {
	if record == nil {
		return nil
	}
	updatedAt := sessionRecordRecency(record)
	entry := &sessionPickerEntry{
		ID:            record.ID,
		Title:         record.Title,
		Preview:       record.Preview,
		Archived:      record.Archived,
		CWD:           record.Metadata.CWD,
		Model:         record.Metadata.Model,
		ModelProvider: record.Metadata.ModelProvider,
		Source:        record.Metadata.Source,
		ThreadSource:  record.Metadata.ThreadSource,
	}
	if !updatedAt.IsZero() {
		entry.UpdatedAt = updatedAt.UTC().Format(time.RFC3339)
	}
	return entry
}

type sessionPickerResponse struct {
	Action   string                `json:"action"`
	Count    int                   `json:"count"`
	Command  string                `json:"command"`
	Sessions []*sessionPickerEntry `json:"sessions"`
	Hint     string                `json:"hint,omitempty"`
}

type sessionPickerEntry struct {
	ID            session.ThreadID `json:"id"`
	Title         string           `json:"title,omitempty"`
	Preview       string           `json:"preview,omitempty"`
	Archived      bool             `json:"archived"`
	UpdatedAt     string           `json:"updatedAt,omitempty"`
	CWD           string           `json:"cwd,omitempty"`
	Model         string           `json:"model,omitempty"`
	ModelProvider string           `json:"modelProvider,omitempty"`
	Source        string           `json:"source,omitempty"`
	ThreadSource  string           `json:"threadSource,omitempty"`
}

// runSessionQueue mirrors Rust cli/src/queue_cmd.rs run_queue_command + tui
// session_queue_commands.rs (#39092/#39385): submit a text message through the
// thread/queue/add app-server API for an existing session, resolving the
// session by UUID or exact name (preferring the most recent match) and routing
// to a local or explicit remote app server.
func runSessionQueue(opts *cli.QueueOptions, root *cli.RootOptions, stdout, stderr io.Writer) error {
	if opts == nil {
		return errors.New("queue options are required")
	}
	// Rust #46088: queuing must discover the shared server, so --no-daemon is
	// rejected unless the caller supplied an explicit remote endpoint.
	remoteRoot := mergedSessionRemoteOptions(&cli.SessionOptions{Remote: opts.Remote, RemoteAuthEnv: opts.RemoteAuthEnv}, root)
	if interactiveRootNoDaemon(root, &opts.Shared) {
		if strings.TrimSpace(remoteRoot.Remote) != "" {
			return errors.New(daemonNoDaemonWithRemote)
		}
		if strings.TrimSpace(remoteRoot.RemoteAuthEnv) != "" {
			return errors.New("`--remote-auth-token-env` requires `--remote`.")
		}
		return errors.New(daemonNoDaemonWithQueue)
	}
	if len(opts.Shared.Images) > 0 || (root != nil && len(root.Shared.Images) > 0) {
		return errors.New("`codex queue` does not support image attachments")
	}
	// Rust #57273: queued messages use the thread's model, so a model config
	// override is rejected even though other startup overrides are accepted.
	var overrides []string
	if root != nil {
		overrides = append(overrides, root.ConfigOverrides...)
	}
	overrides = append(overrides, opts.ConfigOverrides...)
	for _, entry := range overrides {
		if key, _, found := strings.Cut(entry, "="); found && strings.TrimSpace(key) == "model" {
			return errors.New("`codex queue` does not support a `model` config override; queued messages use the thread's model")
		}
	}
	// Rust's NonEmptyStringValueParser only rejects a truly empty value, so the
	// queued text is passed through verbatim (whitespace is a valid message).
	message := opts.Message
	if message == "" {
		return errors.New("`codex queue` requires --message <TEXT>")
	}
	sessionOpts := &cli.SessionOptions{
		Target:          strings.TrimSpace(opts.Thread),
		Remote:          opts.Remote,
		RemoteAuthEnv:   opts.RemoteAuthEnv,
		Shared:          opts.Shared,
		StrictConfig:    opts.StrictConfig,
		ConfigOverrides: append([]string(nil), opts.ConfigOverrides...),
	}
	endpoint, err := sessionRemoteEndpointForCommand(sessionOpts, root, "failed to parse -c overrides: ", false)
	if err != nil {
		return err
	}
	if endpoint != nil {
		ctx := context.Background()
		client, clientErr := openSessionRemoteClient(ctx, endpoint, sessionClientPreferenceRoot(root, sessionOpts))
		if clientErr != nil {
			return clientErr
		}
		defer client.close()
		return runRemoteSessionQueueCommand(ctx, client, sessionOpts, message, opts.Resume, true, stdout, stderr)
	}
	if localEndpoint := resolveSessionLocalDaemonEndpoint(sessionOpts, root); localEndpoint != nil {
		ctx := context.Background()
		client, clientErr := connectSessionLocalDaemon(ctx, localEndpoint, sessionOpts, root)
		if clientErr != nil {
			return clientErr
		}
		if client != nil {
			defer client.close()
			return runRemoteSessionQueueCommand(ctx, client, sessionOpts, message, opts.Resume, false, stdout, stderr)
		}
		// The probe answered but initialization failed. Rust falls through to
		// embedded setup only after rechecking that no daemon still owns storage.
		if guardErr := ensureNoLocalDaemonForQueue(auth.DefaultCodexHome()); guardErr != nil {
			return guardErr
		}
	}
	if err := loadSessionRuntimeConfigWithPrefix(sessionOpts, root, "failed to parse -c overrides: ", false); err != nil {
		return err
	}
	if guardErr := ensureNoLocalDaemonForQueue(auth.DefaultCodexHome()); guardErr != nil {
		return guardErr
	}
	return runLocalSessionQueue(sessionOpts, message, opts.Resume, stdout, stderr)
}

func runLocalSessionQueue(opts *cli.SessionOptions, message string, resume bool, stdout, stderr io.Writer) error {
	store := newSessionStore()
	threadID, err := resolveQueueSessionTarget(store, opts)
	if err != nil {
		return err
	}
	if err := ensureNoLocalDaemonForQueue(sessionCodexHome(store)); err != nil {
		return err
	}
	result, closeRuntime, err := openSessionLocalQueueRouter(store, appserver.MethodThreadQueueAdd, appserver.ThreadQueueAddParams{
		ThreadID:            string(threadID),
		Input:               []any{map[string]any{"type": "text", "text": message}},
		ClientUserMessageID: newQueueClientMessageID(),
	})
	if closeRuntime != nil {
		defer closeRuntime()
	}
	if err != nil {
		return err
	}
	response, ok := result.(*appserver.ThreadQueueAddResponse)
	if !ok || response == nil || response.QueuedSubmission == nil {
		return errors.New("queue submission response missing")
	}
	fmt.Fprintf(stdout, "Queued message %s for thread %s.\n", response.QueuedSubmission.ID, threadID)
	if resume {
		// Rust #57232: the local queue path uses an embedded app server, which
		// cannot resume threads; the queued message still succeeds.
		fmt.Fprintf(stderr, "Warning: message was queued, but could not resume thread %s: %v\n", threadID,
			errors.New("start a local daemon or specify a server with --remote"))
	}
	return nil
}

func runRemoteSessionQueue(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root *cli.RootOptions, opts *cli.SessionOptions, message string, resume bool, stdout, stderr io.Writer) error {
	client, err := openSessionRemoteClient(ctx, endpoint, root)
	if err != nil {
		return err
	}
	defer client.close()
	return runRemoteSessionQueueCommand(ctx, client, opts, message, resume, true, stdout, stderr)
}

func runRemoteSessionQueueCommand(ctx context.Context, client *remoteAppServerTUIClient, opts *cli.SessionOptions, message string, resume bool, explicitRemote bool, stdout, stderr io.Writer) error {
	threadID := ""
	target := strings.TrimSpace(opts.Target)
	if isUUIDLike(target) {
		threadID = target
	} else {
		resolved, err := lookupRemoteSessionUniqueByName(ctx, client, target, opts)
		if err != nil {
			return err
		}
		threadID = resolved.threadID
	}
	var response appserver.ThreadQueueAddResponse
	if err := remoteSessionRequest(ctx, client, appserver.MethodThreadQueueAdd, appserver.ThreadQueueAddParams{
		ThreadID:            threadID,
		Input:               []any{map[string]any{"type": "text", "text": message}},
		ClientUserMessageID: newQueueClientMessageID(),
	}, &response); err != nil {
		return queueUnsupportedServerError(err, explicitRemote)
	}
	if response.QueuedSubmission == nil {
		return errors.New("queue submission response missing")
	}
	fmt.Fprintf(stdout, "Queued message %s for thread %s.\n", response.QueuedSubmission.ID, threadID)
	if resume {
		if err := resumeRemoteThreadIfUnloaded(ctx, client, threadID); err != nil {
			fmt.Fprintf(stderr, "Warning: message was queued, but could not resume thread %s: %v\n", threadID, err)
		}
	}
	return nil
}

// resumeRemoteThreadIfUnloaded mirrors Rust session_queue_commands.rs
// resume_if_unloaded (#57232): only a notLoaded thread is resumed, and only the
// thread status is decoded from thread/read so remote metadata from another OS
// cannot fail decoding.
func resumeRemoteThreadIfUnloaded(ctx context.Context, client *remoteAppServerTUIClient, threadID string) error {
	var read struct {
		Thread struct {
			Status appserver.ThreadStatus `json:"status"`
		} `json:"thread"`
	}
	if err := remoteSessionRequest(ctx, client, appserver.MethodThreadRead, appserver.ThreadReadParams{ThreadID: threadID}, &read); err != nil {
		return fmt.Errorf("failed to read thread %s: %w", threadID, err)
	}
	// A fresh loaded thread can accept input before it has any history to resume.
	if read.Thread.Status.Type != "" && read.Thread.Status.Type != "notLoaded" {
		return nil
	}
	var ignored any
	return remoteSessionRequest(ctx, client, appserver.MethodThreadResume, appserver.ThreadResumeParams{
		ThreadID:     threadID,
		ExcludeTurns: true,
	}, &ignored)
}

// resolveQueueSessionTarget resolves the queue target as a UUID or as an exact
// active session name, preferring the most recent duplicate
// (Rust SessionNameMatch::FirstIncludingNonInteractive, #39385).
func resolveQueueSessionTarget(store *session.Store, opts *cli.SessionOptions) (session.ThreadID, error) {
	target := ""
	if opts != nil {
		target = strings.TrimSpace(opts.Target)
	}
	if isUUIDLike(target) {
		return session.ThreadID(target), nil
	}
	return sessionIDByUniqueActiveName(store, target)
}

func sessionIDByUniqueActiveName(store *session.Store, name string) (session.ThreadID, error) {
	if store == nil {
		return "", errors.New("session store is nil")
	}
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("No active session found matching '%s'.", name)
	}
	records, err := listSessionsByArchived(store, false)
	if err != nil {
		return "", err
	}
	record, found, err := uniqueSessionRecordByName(name, records)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("No active session found matching '%s'.", name)
	}
	return record.ID, nil
}

// lookupRemoteSessionUniqueByName resolves a remote active session by its
// displayed label, rejecting distinct matches (Rust #43315).
func lookupRemoteSessionUniqueByName(ctx context.Context, client *remoteAppServerTUIClient, name string, opts *cli.SessionOptions) (remoteResolvedSessionTarget, error) {
	// Queue messages can target interactive, exec, and custom sessions, so the
	// lookup does not restrict source kinds.
	searchOpts := &cli.SessionOptions{}
	if opts != nil {
		*searchOpts = *opts
	}
	searchOpts.IncludeNonInteractive = true
	thread, err := lookupRemoteSessionByName(ctx, client, name, []sessionCollection{sessionCollectionActive}, searchOpts)
	if err != nil {
		return remoteResolvedSessionTarget{}, err
	}
	if thread == nil {
		return remoteResolvedSessionTarget{}, fmt.Errorf("No active session found matching '%s'.", name)
	}
	return remoteSessionTargetFromThread(thread)
}

func remoteThreadRecency(thread *appserver.Thread) int64 {
	if thread == nil {
		return 0
	}
	if thread.RecencyAt != nil {
		return *thread.RecencyAt
	}
	return thread.UpdatedAt
}

// JSON-RPC codes and the queue method gate mirrored from Rust
// session_queue_commands.rs.
const (
	jsonRPCInvalidRequestCode = -32600
	jsonRPCMethodNotFoundCode = -32601
	threadQueueAddMethod      = "thread/queue/add"
)

// experimentalRequiredQueueMessage mirrors Rust's
// `experimental_required_message("thread/queue/add")`.
const experimentalRequiredQueueMessage = threadQueueAddMethod + " requires experimentalApi capability"

// isUnsupportedQueueError recognizes only definitively unsupported
// thread/queue/add errors (Rust session_queue_commands.rs
// `is_unsupported_queue_error`): the method is unknown to an older server (-32601,
// or a -32600 "unknown variant" deserialization failure), or the server gates it
// behind the experimental API. Ordinary request failures - for example a queue
// bound violation - are not reported as an unsupported method.
func isUnsupportedQueueError(err error) bool {
	if err == nil {
		return false
	}
	var rpcErr *remoteRPCError
	if errors.As(err, &rpcErr) {
		switch rpcErr.Code {
		case jsonRPCMethodNotFoundCode:
			return true
		case jsonRPCInvalidRequestCode:
			message := strings.TrimSpace(rpcErr.Message)
			return message == experimentalRequiredQueueMessage ||
				strings.HasPrefix(message, "Invalid request: unknown variant `"+threadQueueAddMethod+"`")
		}
		return false
	}
	// The embedded router flattens JSON-RPC errors to text, so the legacy
	// method-not-found wording stays recognized there.
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "method not found") || strings.Contains(message, "-32601")
}

// queueUnsupportedServerError wraps an unsupported thread/queue/add failure with
// a server upgrade hint (Rust #39092/#39385).
func queueUnsupportedServerError(err error, remote bool) error {
	if err == nil || !isUnsupportedQueueError(err) {
		return err
	}
	server := "local app-server daemon"
	if remote {
		server = "remote app server"
	}
	return fmt.Errorf("the %s does not support thread/queue/add; update or restart the %s: %w", server, server, err)
}

// newQueueClientMessageID mirrors Rust's `Uuid::now_v7()` queue submission id.
func newQueueClientMessageID() string {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.NewString()
	}
	return id.String()
}
