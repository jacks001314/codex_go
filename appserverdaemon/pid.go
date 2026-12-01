package appserverdaemon

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"codex_go/codexuds"
	"codex_go/install"
)

const (
	StderrLogTailBytes          int64 = 4096
	RemoteControlDisabledEnvVar       = "CODEX_INTERNAL_APP_SERVER_REMOTE_CONTROL_DISABLED"
	PIDStartPollInterval              = 50 * time.Millisecond
	PIDStopPollInterval               = 50 * time.Millisecond
	// PIDStopForceTimeout is how long stop waits after the grace period for the
	// forced termination to take effect (Rust #43572).
	PIDStopForceTimeout = 10 * time.Second
	// daemonWorkDirName is the dedicated subdirectory managed Windows daemon
	// children use as their working directory (Rust #49850).
	daemonWorkDirName = "workdir"
)

type BackendPaths struct {
	CodexBin             string
	PIDFile              string
	UpdatePIDFile        string
	RemoteControlEnabled bool
	// FeatureOverrides are replayed as `-c features.<name>=<bool>` on the managed
	// app-server launch (Rust BackendPaths::feature_overrides).
	FeatureOverrides map[string]bool
	// RestoreRelease authorizes one updater run to return a pinned package to
	// production updates for that release (Rust PidBackend::new_update_loop).
	RestoreRelease string
}

type PIDCommandKind string

const (
	PIDCommandAppServer  PIDCommandKind = "appServer"
	PIDCommandUpdateLoop PIDCommandKind = "updateLoop"
)

type PIDBackend struct {
	CodexBin             string
	PIDFile              string
	LockFile             string
	CommandKind          PIDCommandKind
	RemoteControlEnabled bool
	FeatureOverrides     map[string]bool
	RestoreRelease       string
}

type PIDRecord struct {
	PID              uint32 `json:"pid"`
	ProcessStartTime string `json:"processStartTime"`
	// ProcessIdentity records a native process identity (Rust #45779). Linux
	// stores the boot ID and kernel start ticks; legacy records omit it.
	ProcessIdentity *ProcessIdentity `json:"processIdentity,omitempty"`
	// ExecutableIdentity digests the binary that was launched at start time so
	// an installer retargeting the selected symlink/junction cannot change which
	// image is considered running (Rust #43552). Omitted for legacy records.
	ExecutableIdentity *install.ExecutableIdentity `json:"executableIdentity,omitempty"`
}

type PIDFileStateKind string

const (
	PIDFileMissing  PIDFileStateKind = "missing"
	PIDFileStarting PIDFileStateKind = "starting"
	PIDFileRunning  PIDFileStateKind = "running"
)

type PIDFileState struct {
	Kind   PIDFileStateKind
	Record *PIDRecord
}

type PIDLogTail struct {
	Path     string
	Contents string
}

func NewPIDBackend(paths BackendPaths) *PIDBackend {
	return &PIDBackend{
		CodexBin:             paths.CodexBin,
		PIDFile:              paths.PIDFile,
		LockFile:             pidPathWithExtension(paths.PIDFile, "pid.lock"),
		CommandKind:          PIDCommandAppServer,
		RemoteControlEnabled: paths.RemoteControlEnabled,
		FeatureOverrides:     CloneFeatureOverrides(paths.FeatureOverrides),
	}
}

func NewPIDUpdateLoopBackend(paths BackendPaths) *PIDBackend {
	return &PIDBackend{
		CodexBin:       paths.CodexBin,
		PIDFile:        paths.UpdatePIDFile,
		LockFile:       pidPathWithExtension(paths.UpdatePIDFile, "pid.lock"),
		CommandKind:    PIDCommandUpdateLoop,
		RestoreRelease: paths.RestoreRelease,
	}
}

func (b *PIDBackend) CommandArgs() []string {
	if b == nil {
		return nil
	}
	switch b.CommandKind {
	case PIDCommandUpdateLoop:
		args := []string{"app-server", "daemon", "pid-update-loop"}
		if strings.TrimSpace(b.RestoreRelease) != "" {
			args = append(args, "--restore-release", b.RestoreRelease)
		}
		return args
	default:
		var args []string
		if b.RemoteControlEnabled {
			args = []string{"app-server", "--remote-control", "--listen", "unix://"}
		} else {
			args = []string{"app-server", "--listen", "unix://"}
		}
		// Match first-party clients' default while preserving explicit analytics
		// opt-outs (Rust PidBackend::command_args, #49426).
		args = append(args, "--analytics-default-enabled")
		// Replay the stored feature overrides so a shared server keeps the
		// services the launch that started it asked for (Rust
		// PidBackend::command_args).
		for _, name := range sortedFeatureOverrideNames(b.FeatureOverrides) {
			args = append(args, "-c", fmt.Sprintf("features.%s=%t", name, b.FeatureOverrides[name]))
		}
		return args
	}
}

func (b *PIDBackend) CommandEnv() map[string]string {
	if b == nil || b.CommandKind != PIDCommandAppServer || b.RemoteControlEnabled {
		return nil
	}
	return map[string]string{RemoteControlDisabledEnvVar: "1"}
}

// sortedFeatureOverrideNames keeps the replayed overrides deterministic, which
// Rust gets from iterating a BTreeMap.
func sortedFeatureOverrideNames(overrides map[string]bool) []string {
	if len(overrides) == 0 {
		return nil
	}
	names := make([]string, 0, len(overrides))
	for name := range overrides {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (b *PIDBackend) IsStartingOrRunning() (bool, error) {
	if b == nil {
		return false, nil
	}
	for {
		state, err := ReadPIDFileState(b.PIDFile)
		if err != nil {
			return false, err
		}
		switch state.Kind {
		case PIDFileMissing:
			active, err := fileLockIsActive(b.LockFile)
			if err != nil {
				return false, err
			}
			if active {
				return true, nil
			}
			return false, nil
		case PIDFileStarting:
			active, err := fileLockIsActive(b.LockFile)
			if err != nil {
				return false, err
			}
			if !active {
				if err := os.Remove(b.PIDFile); err != nil && !os.IsNotExist(err) {
					return false, err
				}
				return false, nil
			}
			return true, nil
		case PIDFileRunning:
			if state.Record == nil {
				return false, nil
			}
			active, err := processMatchesPIDRecord(state.Record)
			if err != nil {
				return false, err
			}
			if active {
				return true, nil
			}
			if err := b.removeStalePIDRecord(state.Record); err != nil {
				return false, err
			}
		default:
			return false, fmt.Errorf("unknown pid file state %s", state.Kind)
		}
	}
}

func (b *PIDBackend) Start() (*uint32, error) {
	if b == nil {
		return nil, fmt.Errorf("pid backend is nil")
	}
	if b.PIDFile == "" {
		return nil, fmt.Errorf("%w: pid file is empty", ErrDaemonPathsRequired)
	}
	// The pid directory is the daemon state directory, which the updater also
	// serves its request socket from, so it carries the platform's private
	// contract (Rust pid_start::start_inner).
	if err := codexuds.PreparePrivateSocketDirectory(filepath.Dir(b.PIDFile)); err != nil {
		return nil, fmt.Errorf("failed to create pid directory %s: %w", filepath.Dir(b.PIDFile), err)
	}
	reservationLock, err := acquireExclusiveFileLock(b.LockFile, PIDStartTimeout, PIDStartPollInterval, "pid lock")
	if err != nil {
		return nil, err
	}
	defer reservationLock.Close()
	for {
		file, err := os.OpenFile(b.PIDFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = file.Close()
			break
		}
		if !os.IsExist(err) {
			return nil, fmt.Errorf("failed to reserve pid file %s: %w", b.PIDFile, err)
		}
		state, err := ReadPIDFileState(b.PIDFile)
		if err != nil {
			return nil, err
		}
		if state.Kind == PIDFileRunning && state.Record != nil {
			active, err := processMatchesPIDRecord(state.Record)
			if err != nil {
				return nil, err
			}
			if active {
				return nil, nil
			}
			if err := b.removeStalePIDRecord(state.Record); err != nil {
				return nil, err
			}
			continue
		}
		if err := os.Remove(b.PIDFile); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if state.Kind == PIDFileStarting {
			continue
		}
		if state.Kind != PIDFileMissing {
			return nil, nil
		}
	}
	pid, processStartTime, processIdentity, err := startDetachedPIDProcess(b)
	if err != nil {
		_ = os.Remove(b.PIDFile)
		return nil, startPIDStageFailure(err)
	}
	record := &PIDRecord{
		PID:                pid,
		ProcessStartTime:   processStartTime,
		ProcessIdentity:    processIdentity,
		ExecutableIdentity: launchedExecutableIdentity(b),
	}
	if err := WritePIDRecord(b.PIDFile, record); err != nil {
		// Rust #59058: a managed child that is already gone failed before
		// readiness; a still-running child is terminated before reporting.
		exited := pid != 0 && !pidProcessExists(pid)
		if !exited {
			_ = terminatePIDProcess(pid)
		}
		_ = os.Remove(b.PIDFile)
		if exited {
			return nil, wrapStartErrorAt(StartFailureEarlyChildExit, StartStagePIDWrite, err)
		}
		return nil, wrapStartErrorAt(StartFailureOther, StartStagePIDWrite, err)
	}
	// A detached updater acknowledges readiness once it serves requests; a
	// launcher that gave up on it must not leave a half-started backend behind
	// (Rust PidBackend::finish_updater_start).
	if err := finishUpdaterStart(b, record); err != nil {
		return nil, wrapStartErrorAt(StartFailureReadinessTimeout, StartStageReadiness, err)
	}
	return &record.PID, nil
}

// resolvePIDLaunchBinary resolves the configured binary path before launch so
// the recorded identity and the launched image agree even when an installer
// retargets the selected symlink or junction (Rust #43552).
func resolvePIDLaunchBinary(codexBin string) string {
	codexBin = strings.TrimSpace(codexBin)
	if codexBin == "" {
		return codexBin
	}
	if resolved, err := filepath.EvalSymlinks(codexBin); err == nil && strings.TrimSpace(resolved) != "" {
		return resolved
	}
	return codexBin
}

// launchedExecutableIdentity digests the launch-time binary for pid-managed
// app-server records. Updates run their own recorded identity elsewhere, and an
// unreadable binary leaves the field unset (Rust #43552).
func launchedExecutableIdentity(backend *PIDBackend) *install.ExecutableIdentity {
	if backend == nil || backend.CommandKind != PIDCommandAppServer {
		return nil
	}
	identity, err := install.ExecutableIdentityFromFile(resolvePIDLaunchBinary(backend.CodexBin))
	if err != nil {
		return nil
	}
	return &identity
}

// RunningExecutableIdentity returns the launch-time executable identity of the
// active pid-managed app server, or nil when no matching process is running or
// the record predates the field (Rust #43552).
func (b *PIDBackend) RunningExecutableIdentity() (*install.ExecutableIdentity, error) {
	if b == nil {
		return nil, nil
	}
	state, err := ReadPIDFileState(b.PIDFile)
	if err != nil {
		return nil, err
	}
	if state.Kind != PIDFileRunning || state.Record == nil {
		return nil, nil
	}
	active, err := processMatchesPIDRecord(state.Record)
	if err != nil {
		return nil, err
	}
	if !active {
		return nil, nil
	}
	return state.Record.ExecutableIdentity, nil
}

func (b *PIDBackend) Stop() error {
	return b.StopWithGrace(DefaultShutdownGraceSeconds)
}

// StopWithGrace requests a graceful shutdown and force-terminates the process
// after graceSeconds when it is still alive. Zero forces termination as soon as
// the graceful request is sent (Rust #43572).
func (b *PIDBackend) StopWithGrace(graceSeconds int) error {
	if b == nil {
		return nil
	}
	if graceSeconds < 0 {
		graceSeconds = 0
	}
	if graceSeconds > MaxShutdownGraceSeconds {
		graceSeconds = MaxShutdownGraceSeconds
	}
	forceAfter := time.Duration(graceSeconds) * time.Second
	for {
		record, err := b.waitForPIDStart()
		if err != nil {
			return err
		}
		if record == nil {
			return nil
		}
		active, err := processMatchesPIDRecord(record)
		if err != nil {
			return err
		}
		if !active {
			if err := b.removeStalePIDRecord(record); err != nil {
				return err
			}
			continue
		}
		pid := record.PID
		if err := requestGracefulPIDShutdown(b, record); err != nil {
			return err
		}
		started := time.Now()
		deadline := time.Now().Add(forceAfter + PIDStopForceTimeout)
		forced := false
		for time.Now().Before(deadline) {
			active, err := processMatchesPIDRecord(record)
			if err != nil {
				return err
			}
			if !active {
				return b.removeStalePIDRecord(record)
			}
			if !forced && time.Since(started) >= forceAfter {
				if err := forceTerminatePIDProcess(pid, b.CommandKind == PIDCommandUpdateLoop); err != nil {
					return err
				}
				forced = true
			}
			time.Sleep(PIDStopPollInterval)
		}
		active, err = processMatchesPIDRecord(record)
		if err != nil {
			return err
		}
		if active {
			return fmt.Errorf("timed out waiting for pid-managed app server %d to stop", pid)
		}
		return b.removeStalePIDRecord(record)
	}
}

func (b *PIDBackend) StderrLogPath() string {
	if b == nil || b.PIDFile == "" {
		return ""
	}
	return StderrLogPathForPIDFile(b.PIDFile)
}

func (t *PIDLogTail) AppendToContext(context *string) {
	if t == nil || context == nil {
		return
	}
	*context += fmt.Sprintf("\n\nManaged app-server stderr (%s):", t.Path)
	for _, line := range strings.Split(strings.ReplaceAll(t.Contents, "\r\n", "\n"), "\n") {
		if line == "" {
			continue
		}
		*context += "\n  " + line
	}
}

func ReadPIDRecord(path string) (*PIDRecord, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var record PIDRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, err
	}
	return &record, nil
}

func ReadPIDFileState(path string) (*PIDFileState, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &PIDFileState{Kind: PIDFileMissing}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return &PIDFileState{Kind: PIDFileStarting}, nil
	}
	var record PIDRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, err
	}
	return &PIDFileState{Kind: PIDFileRunning, Record: &record}, nil
}

func (b *PIDBackend) waitForPIDStart() (*PIDRecord, error) {
	deadline := time.Now().Add(PIDStartTimeout)
	for {
		state, err := ReadPIDFileState(b.PIDFile)
		if err != nil {
			return nil, err
		}
		switch state.Kind {
		case PIDFileMissing:
			return nil, nil
		case PIDFileRunning:
			return state.Record, nil
		case PIDFileStarting:
			active, err := fileLockIsActive(b.LockFile)
			if err != nil {
				return nil, err
			}
			if !active {
				if err := os.Remove(b.PIDFile); err != nil && !os.IsNotExist(err) {
					return nil, err
				}
				return nil, nil
			}
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("timed out waiting for pid reservation in %s to finish initializing", b.PIDFile)
			}
			time.Sleep(PIDStartPollInterval)
		default:
			return nil, fmt.Errorf("unknown pid file state %s", state.Kind)
		}
	}
}

func (b *PIDBackend) removeStalePIDRecord(expected *PIDRecord) error {
	if b == nil || expected == nil {
		return nil
	}
	current, err := ReadPIDFileState(b.PIDFile)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if current.Kind != PIDFileRunning || current.Record == nil {
		return nil
	}
	if current.Record.PID != expected.PID || current.Record.ProcessStartTime != expected.ProcessStartTime {
		return nil
	}
	if err := os.Remove(b.PIDFile); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func WritePIDRecord(path string, record *PIDRecord) error {
	if record == nil {
		return fmt.Errorf("pid record is nil")
	}
	if err := codexuds.PreparePrivateSocketDirectory(filepath.Dir(path)); err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func ReadStderrLogTail(pidFile string) (*PIDLogTail, error) {
	path := StderrLogPathForPIDFile(pidFile)
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() == 0 {
		return nil, nil
	}
	offset := int64(0)
	if info.Size() > StderrLogTailBytes {
		offset = info.Size() - StderrLogTailBytes
	}
	if _, err := file.Seek(offset, 0); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, err
	}
	if offset > 0 {
		if newline := strings.IndexByte(string(data), '\n'); newline >= 0 {
			data = data[newline+1:]
		}
	}
	contents := strings.TrimRight(string(data), "\r\n")
	if contents == "" {
		return nil, nil
	}
	return &PIDLogTail{Path: path, Contents: contents}, nil
}

func StderrLogPathForPIDFile(pidFile string) string {
	return pidPathWithExtension(pidFile, "stderr.log")
}

func pidPathWithExtension(path string, extension string) string {
	if path == "" {
		return ""
	}
	ext := filepath.Ext(path)
	if ext == "" {
		return path + "." + extension
	}
	return strings.TrimSuffix(path, ext) + "." + extension
}
