//go:build windows

package appserverdaemon

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"codex_go/codexuds"
	"golang.org/x/sys/windows"
)

// startDetachedPIDProcess launches the managed app-server as a detached
// Windows process (Rust #42381/#42405). The child must be able to break away
// from the launching job, must not run in the launching project's working
// directory, and must not be started from an elevated parent.
func startDetachedPIDProcess(backend *PIDBackend) (uint32, string, *ProcessIdentity, error) {
	pid, processStartTime, err := startDetachedPIDProcessLegacy(backend)
	if err != nil {
		return 0, "", nil, err
	}
	identity, err := readNativePIDProcessIdentity(pid)
	if err != nil {
		staged := pidProcessStageFailure(StartStageProcessIdentity, pid, fmt.Errorf("failed to record pid-managed app-server process %d identity: %w", pid, err))
		_ = terminatePIDProcess(pid)
		return 0, "", nil, staged
	}
	return pid, processStartTime, identity, nil
}

func startDetachedPIDProcessLegacy(backend *PIDBackend) (uint32, string, error) {
	if backend == nil {
		return 0, "", fmt.Errorf("pid backend is nil")
	}
	if err := EnsureNonElevated(); err != nil {
		return 0, "", err
	}
	if err := codexuds.PreparePrivateSocketDirectory(filepath.Dir(backend.PIDFile)); err != nil {
		return 0, "", fmt.Errorf("failed to create pid directory %s: %w", filepath.Dir(backend.PIDFile), err)
	}
	command := exec.Command(resolvePIDLaunchBinary(backend.CodexBin), backend.CommandArgs()...)
	// A Windows process pins its working directory for its lifetime. Launch both
	// managed children from a dedicated workdir rather than the launching
	// project's directory or the private state directory (whose ACL sandbox
	// setup may broaden) (Rust #49850).
	workingDir := filepath.Join(filepath.Dir(backend.PIDFile), daemonWorkDirName)
	if err := os.MkdirAll(workingDir, 0o700); err != nil {
		return 0, "", fmt.Errorf("failed to create daemon working directory %s: %w", workingDir, err)
	}
	command.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NO_WINDOW | windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_BREAKAWAY_FROM_JOB,
	}
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		return 0, "", err
	}
	defer devNull.Close()
	preserveStderrLogBestEffort(backend.StderrLogPath())
	stderrLog, err := os.OpenFile(backend.StderrLogPath(), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, "", fmt.Errorf("failed to open stderr log for pid-managed app server %s: %w", backend.StderrLogPath(), err)
	}
	defer stderrLog.Close()
	command.Stdin = devNull
	command.Stdout = devNull
	command.Stderr = stderrLog
	if env := backend.CommandEnv(); len(env) > 0 {
		command.Env = os.Environ()
		for key, value := range env {
			command.Env = append(command.Env, key+"="+value)
		}
	}
	if command.Env == nil {
		command.Env = os.Environ()
	}
	command.Env = append(command.Env, UpdaterPIDFileEnv+"="+backend.PIDFile)
	// A managed app-server accepts the control socket's shutdown request; the
	// detached updater, which has no control socket, is signalled through a
	// file instead (Rust backend::pid_start's Windows shutdown wiring).
	if backend.CommandKind == PIDCommandUpdateLoop {
		shutdownFile := daemonShutdownFilePath(backend.PIDFile)
		_ = os.Remove(shutdownFile)
		// The updater re-acknowledges readiness once it serves requests.
		clearUpdaterReadyMarker(backend.PIDFile)
		command.Env = append(command.Env, DaemonShutdownFileEnv+"="+shutdownFile)
	} else {
		command.Env = append(command.Env, DaemonShutdownSocketEnv+"=1")
	}
	// Handoff suppression belongs to the foreground CLI, not its long-lived
	// children (Rust pid_start's `env_remove(HANDOFF_ENV)`).
	command.Env = withoutEnvVar(command.Env, TelemetryHandoffEnv)
	// Absolutize process-scoped paths before changing cwd, then pin the pinned
	// workdir (Rust background_command::set_working_directory, #49819).
	if err := setWorkingDirectory(command, filepath.Dir(backend.PIDFile)); err != nil {
		return 0, "", err
	}
	command.Dir = workingDir
	if err := startDetachedCommand(command); err != nil {
		return 0, "", fmt.Errorf("failed to spawn detached app-server process using %s: %w", backend.CodexBin, err)
	}
	pid := uint32(command.Process.Pid)
	processStartTime, err := readPIDProcessStartTime(pid)
	if err != nil {
		staged := pidProcessStageFailure(StartStageProcessIdentity, pid, fmt.Errorf("failed to record pid-managed app-server process %d startup: %w", pid, err))
		_ = terminatePIDProcess(pid)
		_ = command.Process.Release()
		return 0, "", staged
	}
	_ = command.Process.Release()
	return pid, processStartTime, nil
}

// startDetachedCommand starts a prepared detached process. Rust #48272 clears
// the launcher's own standard-handle inheritance flags before spawning
// (`SetHandleInformation(.., HANDLE_FLAG_INHERIT, 0)`) because a detached child
// would otherwise keep the launcher's output pipes open and leave the caller
// waiting for EOF.
//
// Go reaches the same end state without touching the launcher's handles:
// `syscall.StartProcess` always passes an explicit
// `PROC_THREAD_ATTRIBUTE_HANDLE_LIST` containing exactly the child's configured
// stdio (plus `SysProcAttr.AdditionalInheritedHandles`), so unrelated inheritable
// handles - including the launcher's own stdout/stderr pipes - are never
// propagated to the child. The Windows regression test asserts that property
// against this entry point.
func startDetachedCommand(command *exec.Cmd) error {
	if command == nil {
		return fmt.Errorf("detached command is nil")
	}
	return command.Start()
}

func processMatchesPIDRecord(record *PIDRecord) (bool, error) {
	if record == nil || record.PID == 0 {
		return false, nil
	}
	if !pidProcessExists(record.PID) {
		return false, nil
	}
	startTime, err := readPIDProcessStartTime(record.PID)
	if err != nil {
		if !pidProcessExists(record.PID) {
			return false, nil
		}
		return false, err
	}
	return startTime == record.ProcessStartTime, nil
}

func terminatePIDProcess(pid uint32) error {
	return windowsTerminatePIDProcess(pid, false)
}

func forceTerminatePIDProcess(pid uint32, _ bool) error {
	return windowsTerminatePIDProcess(pid, true)
}

func windowsTerminatePIDProcess(pid uint32, force bool) error {
	handle, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return nil
		}
		return fmt.Errorf("failed to open pid-managed app server %d for termination: %w", pid, err)
	}
	defer windows.CloseHandle(handle)
	if err := windows.TerminateProcess(handle, 1); err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return nil
		}
		kind := "app server"
		if force {
			kind = "app server (forced)"
		}
		return fmt.Errorf("failed to terminate pid-managed %s %d: %w", kind, pid, err)
	}
	return nil
}

// waitTimeoutEvent is the WAIT_TIMEOUT event value WaitForSingleObject returns
// while the process has not signaled exit.
const waitTimeoutEvent = 0x00000102

func pidProcessExists(pid uint32) bool {
	if pid == 0 {
		return false
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return !errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(handle)
	// A terminated process that has not been reaped yet still opens, so only a
	// process that has not signaled exit counts as running (Rust
	// backend::windows::Process::is_running).
	event, err := windows.WaitForSingleObject(handle, 0)
	if err != nil {
		return false
	}
	return event == waitTimeoutEvent
}

// readPIDProcessStartTime returns a stable per-process creation timestamp that
// distinguishes PID reuse (Rust #42381). The FILETIME->UTC conversion has
// enough precision that a reused PID can never match the recorded value.
func readPIDProcessStartTime(pid uint32) (string, error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return "", nil
		}
		return "", fmt.Errorf("failed to open pid-managed app server %d: %w", pid, err)
	}
	defer windows.CloseHandle(handle)
	var creationTime windows.Filetime
	var exitTime windows.Filetime
	var kernelTime windows.Filetime
	var userTime windows.Filetime
	if err := windows.GetProcessTimes(handle, &creationTime, &exitTime, &kernelTime, &userTime); err != nil {
		return "", fmt.Errorf("failed to read creation time for pid-managed app server %d: %w", pid, err)
	}
	return time.Unix(0, creationTime.Nanoseconds()).UTC().Format(time.RFC3339Nano), nil
}
