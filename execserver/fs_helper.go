package execserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"codex_go/envutil"
	"codex_go/sandbox"
	"codex_go/sandbox/windowssandbox"
	"codex_go/utils"
)

const FSHelperArg1 = "--codex-run-as-fs-helper"

const (
	// fsHelperExitTimeout bounds how long the parent waits to reap the fs helper
	// after it has responded, killing a stuck helper instead of hanging foreever
	// (Rust #40808 FS_HELPER_EXIT_TIMEOUT).
	fsHelperExitTimeout = 2 * time.Second
	// maxFSHelperStderrBytes bounds the retained stderr diagnostic from a noisy
	// helper (Rust #40808 MAX_FS_HELPER_STDERR_BYTES).
	maxFSHelperStderrBytes = 4096
)

var fsHelperCommandForExecutable = func(executable string) []string {
	return []string{executable, FSHelperArg1}
}

type fsHelperRequest struct {
	Operation string          `json:"operation"`
	Params    json.RawMessage `json:"params"`
}

type fsHelperPayload struct {
	Operation string          `json:"operation"`
	Response  json.RawMessage `json:"response"`
}

type fsHelperResponse struct {
	Status  string          `json:"status"`
	Payload json.RawMessage `json:"payload"`
}

type fsHelperError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func RunFSHelper(stdin io.Reader, stdout io.Writer, stderr io.Writer) int {
	input, err := io.ReadAll(stdin)
	if err != nil {
		fmt.Fprintf(stderr, "fs sandbox helper failed: %v\n", err)
		return 1
	}
	var request fsHelperRequest
	if err := json.Unmarshal(input, &request); err != nil {
		fmt.Fprintf(stderr, "fs sandbox helper failed: %v\n", err)
		return 1
	}
	response, operationErr := runDirectFSHelperRequest(&request)
	var envelope any
	if operationErr != nil {
		failure := fsOperationFailure(operationErr)
		envelope = struct {
			Status  string        `json:"status"`
			Payload fsHelperError `json:"payload"`
		}{Status: "error", Payload: fsHelperError{Code: failure.code, Message: failure.message}}
	} else {
		envelope = struct {
			Status  string          `json:"status"`
			Payload fsHelperPayload `json:"payload"`
		}{Status: "ok", Payload: fsHelperPayload{Operation: request.Operation, Response: response}}
	}
	if err := json.NewEncoder(stdout).Encode(envelope); err != nil {
		fmt.Fprintf(stderr, "fs sandbox helper failed: %v\n", err)
		return 1
	}
	return 0
}

func runDirectFSHelperRequest(request *fsHelperRequest) (json.RawMessage, error) {
	if request == nil {
		return nil, errors.New("fs helper request is required")
	}
	marshalResponse := func(value any, err error) (json.RawMessage, error) {
		if err != nil {
			return nil, err
		}
		data, marshalErr := json.Marshal(value)
		return data, marshalErr
	}
	switch request.Operation {
	case MethodFSReadFile:
		var params FSReadFileParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, err
		}
		params.Sandbox = nil
		response, err := readFile(context.Background(), &params)
		return marshalResponse(response, err)
	case MethodFSWriteFile:
		var params FSWriteFileParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, err
		}
		params.Sandbox = nil
		response, err := writeFile(context.Background(), &params)
		return marshalResponse(response, err)
	case MethodFSCreateDirectory:
		var params FSCreateDirectoryParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, err
		}
		params.Sandbox = nil
		response, err := createDirectory(context.Background(), &params)
		return marshalResponse(response, err)
	case MethodFSGetMetadata:
		var params FSGetMetadataParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, err
		}
		params.Sandbox = nil
		response, err := getMetadata(context.Background(), &params)
		return marshalResponse(response, err)
	case MethodFSGetMetadataBatch:
		var params FSGetMetadataBatchParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, err
		}
		// The helper runs inside the sandbox, so the batch resolves without
		// another helper launch (Rust #63266 run_direct_request).
		params.Sandbox = nil
		response, err := getMetadataBatch(context.Background(), &params)
		return marshalResponse(response, err)
	case MethodFSCanonicalize:
		var params FSCanonicalizeParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, err
		}
		params.Sandbox = nil
		response, err := canonicalize(context.Background(), &params)
		return marshalResponse(response, err)
	case MethodFSReadDirectory:
		var params FSReadDirectoryParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, err
		}
		params.Sandbox = nil
		response, err := readDirectory(context.Background(), &params)
		return marshalResponse(response, err)
	case MethodFSWalk:
		var params FSWalkParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, err
		}
		params.Sandbox = nil
		response, err := walkPath(context.Background(), &params)
		return marshalResponse(response, err)
	case MethodFSRemove:
		var params FSRemoveParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, err
		}
		params.Sandbox = nil
		response, err := removePath(context.Background(), &params)
		return marshalResponse(response, err)
	case MethodFSCopy:
		var params FSCopyParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, err
		}
		params.Sandbox = nil
		response, err := copyPath(context.Background(), &params)
		return marshalResponse(response, err)
	default:
		return nil, requestError(-32602, fmt.Sprintf("unknown fs helper operation %s", request.Operation))
	}
}

func runSandboxedFSOperation(traceCtx context.Context, ctx *FileSystemSandboxContext, operation string, params any, target any) (bool, error) {
	required, profile, profileJSON, cwd, workspaceRoots, err := prepareFSSandboxForOperation(ctx, operation)
	if err != nil || !required {
		return required, err
	}
	traceCtx, span := startExecServerSpan(traceCtx, "fs.sandbox_execute", map[string]string{"operation": operation})
	if span != nil {
		defer span.End()
	}
	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return true, err
	}
	var paramsObject map[string]any
	if err := json.Unmarshal(paramsJSON, &paramsObject); err != nil {
		return true, err
	}
	paramsObject["sandbox"] = nil
	paramsJSON, err = json.Marshal(paramsObject)
	if err != nil {
		return true, err
	}
	requestJSON, err := json.Marshal(fsHelperRequest{Operation: operation, Params: paramsJSON})
	if err != nil {
		return true, err
	}
	allowedSymlinkedCodexHome := ""
	if ctx != nil {
		allowedSymlinkedCodexHome = ctx.allowedSymlinkedCodexHome
	}
	command, env, plan, err := fsSandboxCommand(ctx, profile, profileJSON, cwd, workspaceRoots, allowedSymlinkedCodexHome)
	if err != nil {
		return true, err
	}
	// Rust #61276 records the helper policy's entry count during launch
	// preparation, after materializing project roots and before the minimal and
	// runtime read grants are appended (sandboxing::launch::PreparedLaunchPolicy).
	setExecServerSpanAttribute(traceCtx, "permission_entries", int64(plan.PermissionEntryCount))
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = fsHelperLaunchRoot(cwd)
	cmd.Env = fsHelperLauncherEnv(env)
	// Rust #48483: the helper is piped, so it must not allocate a console window
	// when the exec server itself has no console.
	envutil.SuppressConsoleWindow(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return true, requestError(-32603, fmt.Sprintf("fs sandbox helper stdin pipe failed: %v", err))
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return true, requestError(-32603, fmt.Sprintf("fs sandbox helper stdout pipe failed: %v", err))
	}
	stderr := &boundedBuffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return true, requestError(-32603, fmt.Sprintf("fs sandbox helper start failed: %v", err))
	}
	// Write the newline-delimited request. If the pipe fails, terminate the
	// helper so an elevated process cannot survive a disconnected control pipe
	// (Rust #40808).
	if _, err := stdin.Write(append(requestJSON, '\n')); err != nil {
		terminateFSHelper(cmd)
		return true, requestError(-32603, fmt.Sprintf("fs sandbox helper pipe failed: %v", err))
	}
	_ = stdin.Close()

	// Read the newline-delimited response without an operation deadline, then
	// reap the helper with a bounded timeout, killing a stuck helper.
	line, err := readHelperResponse(stdout)
	if err != nil {
		terminateFSHelper(cmd)
		return true, requestError(-32603, fmt.Sprintf("fs sandbox helper failed: %v", err))
	}
	if err := reapFSHelper(cmd); err != nil {
		return true, requestError(-32603, fmt.Sprintf("fs sandbox helper failed with status %v: %s", err, strings.TrimSpace(stderr.String())))
	}
	var response fsHelperResponse
	if err := json.Unmarshal(line, &response); err != nil {
		return true, requestError(-32603, fmt.Sprintf("invalid fs sandbox helper response: %v", err))
	}
	if response.Status == "error" {
		var helperErr fsHelperError
		if err := json.Unmarshal(response.Payload, &helperErr); err != nil {
			return true, requestError(-32603, fmt.Sprintf("invalid fs sandbox helper error response: %v", err))
		}
		return true, requestError(helperErr.Code, helperErr.Message)
	}
	if response.Status != "ok" {
		return true, requestError(-32603, fmt.Sprintf("invalid fs sandbox helper status %q", response.Status))
	}
	var payload fsHelperPayload
	if err := json.Unmarshal(response.Payload, &payload); err != nil {
		return true, requestError(-32603, fmt.Sprintf("invalid fs sandbox helper payload: %v", err))
	}
	if payload.Operation != operation {
		return true, requestError(-32603, fmt.Sprintf("unexpected fs sandbox helper response: expected %s, got %s", operation, payload.Operation))
	}
	if target != nil {
		if err := json.Unmarshal(payload.Response, target); err != nil {
			return true, requestError(-32603, fmt.Sprintf("invalid fs sandbox helper operation response: %v", err))
		}
	}
	return true, nil
}

func prepareFSSandbox(ctx *FileSystemSandboxContext) (bool, *sandbox.PermissionProfile, string, string, []string, error) {
	return prepareFSSandboxForOperation(ctx, "")
}

func prepareFSSandboxForOperation(ctx *FileSystemSandboxContext, operation string) (bool, *sandbox.PermissionProfile, string, string, []string, error) {
	if ctx == nil {
		return false, nil, "", "", nil, nil
	}
	if !hasJSONValue(ctx.Permissions) {
		return true, nil, "", "", nil, requestError(-32602, "file system sandbox context permissions are required")
	}
	if err := ctx.SandboxOverride.Validate(); err != nil {
		return true, nil, "", "", nil, requestError(-32602, "file system sandbox context: "+err.Error())
	}
	profileJSON, err := nativePermissionProfileJSON(ctx.Permissions)
	if err != nil {
		return true, nil, "", "", nil, requestError(-32602, fmt.Sprintf("invalid sandbox permission path URI: %v", err))
	}
	profile, err := sandbox.ParseRuntimePermissionProfileJSON(profileJSON)
	if err != nil {
		return true, nil, "", "", nil, requestError(-32602, fmt.Sprintf("invalid sandbox permission profile: %v", err))
	}
	if profile.Disabled {
		return false, profile, profileJSON, "", nil, nil
	}
	if operation == "" && profile.LegacySandboxPolicy().HasFullDiskWriteAccess() {
		return false, profile, profileJSON, "", nil, nil
	}
	cwd := ""
	if strings.TrimSpace(ctx.CWD) != "" {
		cwd, err = nativeExecServerPath(ctx.CWD, "file system sandbox cwd")
		if err != nil {
			return true, nil, "", "", nil, err
		}
	} else {
		if fsPermissionsDependOnCWD(ctx.Permissions) {
			return true, nil, "", "", nil, requestError(-32602, "file system sandbox context with dynamic permissions requires cwd")
		}
		cwd, err = os.Getwd()
		if err != nil {
			return true, nil, "", "", nil, err
		}
	}
	if !filepath.IsAbs(cwd) {
		return true, nil, "", "", nil, requestError(-32602, fmt.Sprintf("current directory is not absolute: %s", cwd))
	}
	convention := fsSandboxPathConvention(cwd)
	// Rust #58195 omits the sandbox context for an operation the policy does not
	// restrict, so older executors do not sandbox it; a context that survives is
	// then always prepared with SandboxablePreference::Require below.
	if operation != "" && !fsOperationRequiresSandbox(operation, profile, convention) {
		return false, profile, profileJSON, "", nil, nil
	}
	workspaceRoots := make([]string, 0, len(ctx.WorkspaceRoots))
	for _, root := range ctx.WorkspaceRoots {
		native, pathErr := nativeExecServerPath(root, "workspace root")
		if pathErr != nil {
			return true, nil, "", "", nil, pathErr
		}
		workspaceRoots = append(workspaceRoots, native)
	}
	return true, profile, profileJSON, cwd, workspaceRoots, nil
}

// fsOperationRequiresSandbox selects sandboxing independently for reads and
// writes (Rust #46122). A full-disk-write policy may still carry deny-read
// entries, so read operations cannot skip enforcement merely because writes are
// unrestricted. Copy is a write operation in Rust's routing.
func fsOperationRequiresSandbox(operation string, profile *sandbox.PermissionProfile, convention utils.PathConvention) bool {
	if profile == nil || profile.Disabled {
		return false
	}
	policy := profile.LegacySandboxPolicy()
	writeRestricted := !policy.HasFullDiskWriteAccess()
	readRestricted := profile.HasDenyReadEntriesForConvention(convention) || !policy.HasFullDiskReadAccess()
	switch strings.TrimSpace(operation) {
	case MethodFSReadFile, MethodFSGetMetadata, MethodFSGetMetadataBatch, MethodFSCanonicalize, MethodFSReadDirectory, MethodFSWalk:
		return readRestricted
	case MethodFSWriteFile, MethodFSCreateDirectory, MethodFSRemove, MethodFSCopy:
		return writeRestricted
	default:
		return writeRestricted
	}
}

// fsSandboxPathConvention infers the executor convention from its cwd. An
// unknown convention is passed through as the zero value so symbolic
// `:slash_tmp` denials still force sandboxing (Rust #46122).
func fsSandboxPathConvention(cwd string) utils.PathConvention {
	legacy := utils.NewLegacyAppPathString(strings.TrimSpace(cwd))
	if convention, ok := legacy.InferAbsolutePathConvention(); ok {
		return convention
	}
	return ""
}

func fsPermissionsDependOnCWD(raw json.RawMessage) bool {
	var wire struct {
		Type       string `json:"type"`
		FileSystem struct {
			Type    string `json:"type"`
			Entries []struct {
				Path struct {
					Type    string `json:"type"`
					Pattern string `json:"pattern"`
					Value   struct {
						Kind string `json:"kind"`
					} `json:"value"`
				} `json:"path"`
			} `json:"entries"`
		} `json:"file_system"`
	}
	if json.Unmarshal(raw, &wire) != nil || wire.Type != "managed" || wire.FileSystem.Type != "restricted" {
		return false
	}
	for _, entry := range wire.FileSystem.Entries {
		if entry.Path.Type == "glob_pattern" && !filepath.IsAbs(entry.Path.Pattern) {
			return true
		}
		if entry.Path.Type == "special" && entry.Path.Value.Kind == "project_roots" {
			return true
		}
	}
	return false
}

func fsSandboxCommand(ctx *FileSystemSandboxContext, profile *sandbox.PermissionProfile, profileJSON string, cwd string, workspaceRoots []string, allowedSymlinkedCodexHome string) ([]string, map[string]string, *sandbox.CommandRunPlan, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, nil, nil, err
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		return nil, nil, nil, err
	}
	// Rust #61276 rejects a policy working directory that does not exist on
	// this executor before any sandbox preparation runs; the helper must never
	// receive a path it cannot anchor permissions to.
	if err := validateFSHelperPolicyCWD(runtime.GOOS, cwd); err != nil {
		return nil, nil, nil, requestError(-32602, err.Error())
	}
	env := fsHelperEnvironment()
	helperCommand := fsHelperCommandForExecutable(executable)
	planProfile, resolvedTmpdir, err := resolveFSHelperRelativeTmpdir(runtime.GOOS, env, ctx, profile, LocalTemporaryDirectories(cwd))
	if err != nil {
		return nil, nil, nil, err
	}
	planProfileJSON := profileJSON
	if resolvedTmpdir {
		planProfileJSON = ""
	}
	plan, err := fsSandboxRunPlan(ctx, planProfile, planProfileJSON, cwd, workspaceRoots, allowedSymlinkedCodexHome, executable, helperCommand)
	if err != nil {
		return nil, nil, nil, requestError(-32602, fmt.Sprintf("failed to prepare fs sandbox: %v", err))
	}
	if err := plan.UnsupportedError(); err != nil {
		return nil, nil, nil, requestError(-32602, fmt.Sprintf("failed to prepare fs sandbox: %v", err))
	}
	runSandboxIntegrityChecks(plan, string(ctx.SandboxOverride), cwd, plan.Command, env)
	// Rust #61276: a filesystem helper must never run outside a sandbox. A
	// non-Windows executor cannot provide the Windows token sandbox a request
	// asked for, so it reports SandboxUnavailable instead of running the helper
	// unconfined.
	if fsHelperWindowsSandboxUnavailable(runtime.GOOS, ctx, cwd) {
		return nil, nil, nil, requestError(-32602, "filesystem sandbox cannot be enforced on this executor")
	}
	if runtime.GOOS != "windows" {
		return plan.Command, env, plan, nil
	}
	selection, err := selectWindowsSandboxForExecutor(ctx.WindowsSandboxLevel, cwd)
	if err != nil {
		return nil, nil, nil, requestError(-32602, fmt.Sprintf("failed to prepare fs sandbox: %v", err))
	}
	if selection == WindowsSandboxSelectionMXC {
		return nil, nil, nil, requestError(-32602, "failed to prepare fs sandbox: native MXC is unavailable on this executor")
	}
	if selection == WindowsSandboxSelectionDisabled {
		return nil, nil, nil, requestError(-32602, "filesystem sandbox cannot be enforced on this executor")
	}
	level := selection.restrictedTokenLevel()
	args, err := windowssandbox.CreateWindowsSandboxCommandArgsForPermissionProfile(windowssandbox.WindowsSandboxCommandArgsRequest{
		Command:                          helperCommand,
		CommandCWD:                       plan.CommandCWD,
		WorkspaceRoots:                   workspaceRoots,
		Env:                              env,
		PermissionProfile:                plan.PermissionProfile,
		WindowsSandboxLevel:              level,
		ProxySettingsMode:                windowssandbox.ProxySettingsPreserve,
		ReadRootsIncludePlatformDefaults: true,
		CodexHome:                        fsHelperCodexHome(),
		// Rust #44658: filesystem helpers run through short-lived wrappers, so
		// the executor keeps the desktop alive and hands over its name.
		PreparePrivateDesktop: true,
		// The helper reads its request from stdin, so the wrapper must keep the
		// sandboxed child's stdin piped and forward this process's stdin.
		StdinOpen: true,
	})
	if err != nil {
		return nil, nil, nil, requestError(-32602, fmt.Sprintf("failed to prepare fs sandbox: %v", err))
	}
	// The wrapper runs in a separate process and must inherit the parent's
	// runtime selection, not a shell-supplied override (Rust #45550).
	windowssandbox.ApplyWrapperRuntimeEnv(env)
	return append([]string{executable}, args...), env, plan, nil
}

// resolveFSHelperRelativeTmpdir mirrors Rust #64976 (exec-server/src/fs_sandbox.rs).
// The Linux binder freezes `:tmpdir` into the policy before the helper starts
// at the filesystem root, so a relative TMPDIR must be resolved against the
// executor's cwd, exactly as environment/info does. The helper's own launch
// environment keeps the original TMPDIR for its scratch files.
func resolveFSHelperRelativeTmpdir(goos string, env map[string]string, ctx *FileSystemSandboxContext, profile *sandbox.PermissionProfile, directories []string) (*sandbox.PermissionProfile, bool, error) {
	if goos != "linux" || profile == nil {
		return profile, false, nil
	}
	tmpdir := env["TMPDIR"]
	if tmpdir == "" || filepath.IsAbs(tmpdir) || !sandbox.HasTmpdirEntry(*profile) {
		return profile, false, nil
	}
	if ctx.TemporaryDirectories != nil && !slices.Equal(ctx.TemporaryDirectories, directories) {
		return nil, false, requestError(-32602, "temporary directories do not match the executor")
	}
	if len(directories) == 0 {
		return nil, false, requestError(-32602, "cannot resolve relative TMPDIR on the executor")
	}
	resolved, err := nativeExecServerPath(directories[0], "temporary directory")
	if err != nil {
		return nil, false, err
	}
	updated, err := sandbox.WithResolvedTmpdir(*profile, resolved)
	if err != nil {
		return nil, false, requestError(-32602, fmt.Sprintf("failed to resolve relative TMPDIR: %v", err))
	}
	return updated, true, nil
}

// validateFSHelperPolicyCWD rejects a policy working directory whose absolute
// path convention does not match the executor (Rust #61276's native_path
// "sandbox policy cwd" / "sandbox workspace root" checks). An empty or
// convention-less value is left to the sandbox plan, which already anchors
// relative rules to the launch root.
func validateFSHelperPolicyCWD(goos string, cwd string) error {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return nil
	}
	convention := fsSandboxPathConvention(cwd)
	if convention == "" {
		return nil
	}
	if (goos == "windows") != (convention == utils.ConventionWindows) {
		return fmt.Errorf("'%s' is invalid on '%s'", cwd, goos)
	}
	return nil
}

// fsHelperWindowsSandboxUnavailable reports whether a filesystem-helper request
// asks for a Windows token sandbox on an executor that cannot enforce it
// (Rust #61276 SandboxUnavailable).
func fsHelperWindowsSandboxUnavailable(goos string, ctx *FileSystemSandboxContext, cwd string) bool {
	if goos == "windows" || ctx == nil {
		return false
	}
	if !executorPathUsesWindowsConvention(cwd) {
		return false
	}
	selection, err := selectWindowsSandboxForExecutor(ctx.WindowsSandboxLevel, cwd)
	if err != nil {
		return false
	}
	return selection != WindowsSandboxSelectionDisabled
}

// fsSandboxRunPlan prepares the shared permission boundary used by both the
// platform sandbox command and the Windows restricted-token wrapper.
func fsSandboxRunPlan(ctx *FileSystemSandboxContext, profile *sandbox.PermissionProfile, profileJSON string, cwd string, workspaceRoots []string, allowedSymlinkedCodexHome, executable string, helperCommand []string) (*sandbox.CommandRunPlan, error) {
	// Legacy Landlock does not need runtime executable grants (Rust #61138).
	var readableRoots []string
	if !ctx.UseLegacyLandlock {
		readableRoots = fsHelperReadableRoots(executable, ctx.codexLinuxSandboxExe)
	}

	plan, err := sandbox.BuildCommandRunPlan(&sandbox.CommandRunRequest{
		ResolvedPermissionProfile:     profile,
		ResolvedPermissionProfileID:   "exec-server-fs-helper",
		ResolvedPermissionProfileJSON: profileJSON,
		CWD:                           cwd,
		WorkspaceRoots:                workspaceRoots,
		// Rust #46112: requests carry absolute paths, so launch the helper from
		// the filesystem root. The policy cwd still anchors relative permission
		// rules and the Windows sandbox payload.
		CommandCWD: fsHelperLaunchRoot(cwd),
		// Rust #38561: filesystem helpers only need access to their own
		// executables; granting the containing directory would make unrelated
		// sibling files readable.
		SandboxReadableRoots:      readableRoots,
		CodexLinuxSandboxExe:      ctx.codexLinuxSandboxExe,
		SandboxDisableNetwork:     true,
		UseLegacyLandlock:         ctx.UseLegacyLandlock,
		AllowedSymlinkedCodexHome: allowedSymlinkedCodexHome,
		LinuxSandboxPIDNamespace:  sandbox.LinuxSandboxPIDNamespace(ctx.linuxSandboxPIDNamespace),
		Command:                   helperCommand,
	})
	if err != nil {
		return nil, err
	}
	if runtime.GOOS == "windows" {
		bound, err := sandbox.BindWindowsHelperDenialGlobs(plan.PermissionProfile, cwd)
		if err != nil {
			return nil, err
		}
		plan.PermissionProfile = bound
		plan.PermissionProfileJSON, err = sandbox.RuntimePermissionProfileJSON(*bound)
		if err != nil {
			return nil, err
		}
	}
	return plan, nil

}

// fsHelperLaunchRoot returns the filesystem root that contains the policy cwd.
// The helper receives absolute paths, so starting there keeps filesystem RPCs
// working after the selected working directory has been removed (Rust #46112).
func fsHelperLaunchRoot(cwd string) string {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return ""
	}
	volume := filepath.VolumeName(cwd)
	if volume == "" {
		return string(filepath.Separator)
	}
	return volume + string(filepath.Separator)
}

// fsHelperReadableRoots returns the exact executables a filesystem helper may
// read. The Go helper is the current executable; a separately dispatched Linux
// sandbox launcher is granted too when it differs (Rust helper_read_roots
// #38561/#61138). Parent directories are never granted.
func fsHelperReadableRoots(executable, linuxSandboxExe string) []string {
	var roots []string
	seen := map[string]bool{}
	for _, path := range []string{executable, linuxSandboxExe} {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		path = filepath.Clean(path)
		if seen[path] {
			continue
		}
		seen[path] = true
		roots = append(roots, path)
	}
	return roots
}

func fsHelperEnvironment() map[string]string {
	return fsHelperEnvironmentFrom(os.Environ(), runtime.GOOS)
}

// fsHelperEnvironmentFrom filters the helper's launch environment like Rust's
// `helper_env_from_vars` (exec-server/src/fs_sandbox.rs): a small portable
// allowlist, plus the platform-specific entries the sandboxed helper needs.
// Windows environment names are case-insensitive, so SystemDrive, SystemRoot
// and LOCALAPPDATA match in any spelling and keep the host's own casing
// (Rust #56468: MXC needs SystemRoot to create the helper process).
func fsHelperEnvironmentFrom(vars []string, goos string) map[string]string {
	env := map[string]string{}
	for _, key := range []string{"PATH", "TMPDIR", "TMP", "TEMP"} {
		if value, ok := lookupEnvVar(vars, key, false); ok {
			env[key] = value
		}
	}
	if goos == "windows" {
		for _, key := range []string{"PATH", "SystemDrive", "SystemRoot", "LOCALAPPDATA"} {
			for _, candidate := range vars {
				name, value, found := strings.Cut(candidate, "=")
				if !found || !strings.EqualFold(name, key) {
					continue
				}
				env[name] = value
				break
			}
		}
	}
	// CoreFoundation consults this before falling back to user lookup during
	// helper startup on macOS.
	if goos == "darwin" {
		if value, ok := lookupEnvVar(vars, "__CF_USER_TEXT_ENCODING", false); ok {
			env["__CF_USER_TEXT_ENCODING"] = value
		}
	}
	return env
}

func lookupEnvVar(vars []string, key string, caseInsensitive bool) (string, bool) {
	for _, candidate := range vars {
		name, value, found := strings.Cut(candidate, "=")
		if !found {
			continue
		}
		if name == key || (caseInsensitive && strings.EqualFold(name, key)) {
			return value, true
		}
	}
	return "", false
}

func fsHelperCodexHome() string {
	if value := strings.TrimSpace(os.Getenv("GCODE_HOME")); value != "" && filepath.IsAbs(value) {
		return filepath.Clean(value)
	}
	if value := strings.TrimSpace(os.Getenv("CODEX_HOME")); value != "" && filepath.IsAbs(value) {
		return filepath.Clean(value)
	}
	home, err := os.UserHomeDir()
	if err == nil && filepath.IsAbs(home) {
		return filepath.Join(home, ".gcode")
	}
	return filepath.Join(filepath.VolumeName(os.TempDir())+string(filepath.Separator), ".gcode")
}

func fsOperationFailure(err error) *requestFailure {
	var failure *requestFailure
	if errors.As(err, &failure) {
		return failure
	}
	switch {
	case os.IsNotExist(err):
		return &requestFailure{code: -32004, message: err.Error()}
	case os.IsPermission(err), errors.Is(err, os.ErrInvalid):
		return &requestFailure{code: fsPermissionErrorCode, message: err.Error()}
	default:
		return &requestFailure{code: -32603, message: err.Error()}
	}
}

func mapFSRequestError(err error) error {
	if err == nil {
		return nil
	}
	return fsOperationFailure(err)
}

// boundedBuffer retains a bounded prefix of helper stderr so a noisy helper
// cannot exhaust memory (Rust #40808 MAX_FS_HELPER_STDERR_BYTES).
type boundedBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.buf) < maxFSHelperStderrBytes {
		remaining := maxFSHelperStderrBytes - len(b.buf)
		if len(p) > remaining {
			b.buf = append(b.buf, p[:remaining]...)
		} else {
			b.buf = append(b.buf, p...)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// readHelperResponse reads the newline-delimited fs helper response from stdout
// without imposing an operation deadline, mirroring Rust read_helper_response.
func readHelperResponse(stdout io.Reader) ([]byte, error) {
	line, err := bufio.NewReader(stdout).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return nil, errors.New("fs sandbox helper closed stdout without responding")
	}
	return bytes.TrimSpace(line), nil
}

// reapFSHelper waits up to fsHelperExitTimeout for the helper to exit after it
// has responded, killing a stuck helper (Rust #40808).
func reapFSHelper(cmd *exec.Cmd) error {
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(fsHelperExitTimeout):
		_ = cmd.Process.Kill()
		<-done
		return errors.New("fs sandbox helper did not exit after responding")
	}
}

// terminateFSHelper kills and reaps a helper whose control pipe failed so an
// elevated process cannot survive a disconnected control pipe (Rust #40808).
func terminateFSHelper(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
}

// fsHelperLauncherEnv builds the environment for the launcher process that runs
// the helper. On Windows that process is the sandbox wrapper, which resolves the
// executor profile to build the restricted token and ACLs, so it needs the
// profile variables; the sandboxed helper itself still receives only the
// allowlisted map (fsHelperEnvironmentFrom). Rust does the same split: the
// launcher runs in the executor's environment and the helper gets the filtered
// one.
func fsHelperLauncherEnv(env map[string]string) []string {
	pairs := envPairs(env)
	if runtime.GOOS != "windows" {
		return pairs
	}
	seen := map[string]bool{}
	for _, pair := range pairs {
		if name, _, ok := strings.Cut(pair, "="); ok {
			seen[strings.ToUpper(name)] = true
		}
	}
	for _, key := range []string{"USERPROFILE", "HOMEDRIVE", "HOMEPATH", "APPDATA", "SystemDrive", "SystemRoot", "LOCALAPPDATA"} {
		if seen[strings.ToUpper(key)] {
			continue
		}
		if value := os.Getenv(key); value != "" {
			pairs = append(pairs, key+"="+value)
		}
	}
	return pairs
}
