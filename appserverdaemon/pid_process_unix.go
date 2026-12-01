//go:build !windows

package appserverdaemon

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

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
	command, err := managedPIDCommand(resolvePIDLaunchBinary(backend.CodexBin), backend.CommandArgs())
	if err != nil {
		return 0, "", err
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
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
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
	// Handoff suppression belongs to the foreground CLI, not its long-lived
	// children (Rust pid_start's `env_remove(HANDOFF_ENV)`).
	command.Env = withoutEnvVar(command.Env, TelemetryHandoffEnv)
	// Absolutize process-scoped paths and recover a deleted cwd before launch
	// (Rust background_command::set_working_directory, #49819).
	if err := setWorkingDirectory(command, filepath.Dir(backend.PIDFile)); err != nil {
		return 0, "", err
	}
	if err := command.Start(); err != nil {
		return 0, "", fmt.Errorf("failed to spawn detached app-server process using %s: %w", backend.CodexBin, err)
	}
	pid := uint32(command.Process.Pid)
	processStartTime, err := readPIDProcessStartTime(pid)
	if err != nil {
		// BusyBox ps may reject our arguments. Only a live /proc identity can
		// substitute for the legacy timestamp, which ps never returns empty
		// (Rust #65043).
		if !linuxPIDProcessStartTimeFallback(pid) {
			staged := pidProcessStageFailure(StartStageProcessIdentity, pid, fmt.Errorf("failed to record pid-managed app-server process %d startup: %w", pid, err))
			_ = terminatePIDProcess(pid)
			_ = command.Process.Release()
			return 0, "", staged
		}
		processStartTime = ""
	}
	_ = command.Process.Release()
	return pid, processStartTime, nil
}

func processMatchesPIDRecord(record *PIDRecord) (bool, error) {
	if record == nil || record.PID == 0 {
		return false, nil
	}
	if record.ProcessIdentity != nil {
		matched, zombie, available, err := matchNativePIDProcessIdentity(record.ProcessIdentity, record.PID)
		if err != nil {
			if !pidProcessExists(record.PID) {
				return false, nil
			}
			return false, err
		}
		if available {
			if zombie {
				if matched {
					reapZombiePIDProcess(record.PID)
				}
				return false, nil
			}
			return matched, nil
		}
	}
	state, startTime, err := readPIDProcessDetails(record.PID)
	if err != nil {
		if !pidProcessExists(record.PID) {
			return false, nil
		}
		return false, err
	}
	// An unreaped zombie still passes kill(pid, 0) and retains its start time on
	// platforms without /proc, but it can no longer run the app-server or
	// updater (Rust #43504).
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(state)), "Z") {
		if startTime == record.ProcessStartTime {
			reapZombiePIDProcess(record.PID)
		}
		return false, nil
	}
	return startTime == record.ProcessStartTime, nil
}

func terminatePIDProcess(pid uint32) error {
	err := syscall.Kill(int(pid), syscall.SIGTERM)
	if err == nil || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return fmt.Errorf("failed to terminate pid-managed app server %d: %w", pid, err)
}

// terminatePIDProcessGroup signals the updater's whole process group so an
// in-flight installer child is stopped with it (Rust #43542). The updater is
// launched with Setsid, so its process group id is its pid.
func terminatePIDProcessGroup(pid uint32) error {
	err := syscall.Kill(-int(pid), syscall.SIGTERM)
	if err == nil || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return fmt.Errorf("failed to terminate pid-managed updater group %d: %w", pid, err)
}

func forceTerminatePIDProcess(pid uint32, processGroup bool) error {
	target := int(pid)
	if processGroup {
		target = -target
	}
	err := syscall.Kill(target, syscall.SIGKILL)
	if err == nil || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	if processGroup {
		return fmt.Errorf("failed to force terminate pid-managed updater group %d: %w", pid, err)
	}
	return fmt.Errorf("failed to force terminate pid-managed app server %d: %w", pid, err)
}

func pidProcessExists(pid uint32) bool {
	if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		if fields := strings.Fields(string(data)); len(fields) > 2 && fields[2] == "Z" {
			return false
		}
	}
	err := syscall.Kill(int(pid), 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func readPIDProcessStartTime(pid uint32) (string, error) {
	_, startTime, err := readPIDProcessDetails(pid)
	return startTime, err
}

// readPIDProcessDetails returns the process stat code and start time read in a
// single `ps` invocation so a zombie is identified without a race.
func readPIDProcessDetails(pid uint32) (string, string, error) {
	output, err := exec.Command("ps", "-p", strconv.Itoa(int(pid)), "-o", "stat=", "-o", "lstart=").Output()
	if err != nil {
		return "", "", fmt.Errorf("failed to read start time for pid-managed app server %d: %w", pid, err)
	}
	details := stringsTrimSpaceASCII(string(output))
	state := ""
	startTime := ""
	if index := strings.IndexAny(details, " \t"); index >= 0 {
		state = stringsTrimSpaceASCII(details[:index])
		startTime = stringsTrimSpaceASCII(details[index+1:])
	}
	if startTime == "" {
		return "", "", fmt.Errorf("pid-managed app server %d has no recorded start time", pid)
	}
	return state, startTime, nil
}

func stringsTrimSpaceASCII(value string) string {
	for len(value) > 0 {
		switch value[0] {
		case ' ', '\t', '\r', '\n':
			value = value[1:]
		default:
			goto trimRight
		}
	}
trimRight:
	for len(value) > 0 {
		switch value[len(value)-1] {
		case ' ', '\t', '\r', '\n':
			value = value[:len(value)-1]
		default:
			return value
		}
	}
	return value
}
