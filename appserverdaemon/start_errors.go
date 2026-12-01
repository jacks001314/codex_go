package appserverdaemon

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// StartFailureReason classifies a failed foreground auto-start for telemetry
// (Rust #59058 StartError::failure_reason). The tag stays bounded so the
// original diagnostic can travel separately.
type StartFailureReason string

const (
	StartFailureInstall          StartFailureReason = "install"
	StartFailureSpawn            StartFailureReason = "spawn"
	StartFailureEarlyChildExit   StartFailureReason = "early_child_exit"
	StartFailureReadinessTimeout StartFailureReason = "readiness_timeout"
	// StartFailureWindowsDetachRestricted matches the reason the TUI records when
	// it falls back to an embedded app server (Rust #65049).
	StartFailureWindowsDetachRestricted StartFailureReason = "windows_detach_restricted"
	StartFailureOther            StartFailureReason = "other"
)

// StartFailureStage names the startup step that failed (Rust #65049
// StartError::failure_stage). Only this bounded set is exported.
type StartFailureStage string

const (
	StartStageUnknown            StartFailureStage = "unknown"
	StartStagePreflight          StartFailureStage = "preflight"
	StartStageEnvironment        StartFailureStage = "environment"
	StartStageOperationLock      StartFailureStage = "operation_lock"
	StartStageSelectInstallation StartFailureStage = "select_installation"
	StartStageLoadSettings       StartFailureStage = "load_settings"
	StartStageCheckRunning       StartFailureStage = "check_running"
	StartStageInstall            StartFailureStage = "install"
	StartStageSaveSettings       StartFailureStage = "save_settings"
	StartStageBackendStart       StartFailureStage = "backend_start"
	StartStageProcessSpawn       StartFailureStage = "process_spawn"
	StartStageProcessIdentity    StartFailureStage = "process_identity"
	StartStagePIDWrite           StartFailureStage = "pid_write"
	StartStagePIDPublish         StartFailureStage = "pid_publish"
	StartStageReadiness          StartFailureStage = "readiness"
)

// StartError keeps the original diagnostic and its telemetry classification.
type StartError struct {
	Reason StartFailureReason
	Stage  StartFailureStage
	Err    error
}

func (e *StartError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *StartError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// wrapStartError attaches a classification unless one is already present.
func wrapStartError(reason StartFailureReason, err error) error {
	return wrapStartErrorAt(reason, "", err)
}

// wrapStartErrorAt attaches a classification and the startup stage that failed
// unless a classification is already present.
func wrapStartErrorAt(reason StartFailureReason, stage StartFailureStage, err error) error {
	if err == nil {
		return nil
	}
	var existing *StartError
	if errors.As(err, &existing) {
		return err
	}
	return &StartError{Reason: reason, Stage: stage, Err: err}
}

// StartFailureReasonOf reports the bounded failure reason for a failed
// auto-start; unclassified errors are "other".
func StartFailureReasonOf(err error) StartFailureReason {
	if IsDetachedLaunchRestricted(err) {
		return StartFailureWindowsDetachRestricted
	}
	var startErr *StartError
	if errors.As(err, &startErr) && startErr.Reason != "" {
		return startErr.Reason
	}
	return StartFailureOther
}

// StartFailureStageOf reports the bounded startup stage for a failed
// auto-start. A classification without an explicit stage falls back to the
// stage Rust derives from its failure variant.
func StartFailureStageOf(err error) StartFailureStage {
	if IsDetachedLaunchRestricted(err) {
		return StartStageProcessSpawn
	}
	var startErr *StartError
	if errors.As(err, &startErr) {
		if startErr.Stage != "" {
			return startErr.Stage
		}
		switch startErr.Reason {
		case StartFailureSpawn, StartFailureWindowsDetachRestricted:
			return StartStageProcessSpawn
		case StartFailureReadinessTimeout, StartFailureEarlyChildExit:
			return StartStageReadiness
		case StartFailureInstall:
			return StartStageInstall
		}
	}
	return StartStageUnknown
}

// StartFailureTagsOf mirrors Rust #65049's `failure_tags`: the bounded reason,
// the failing stage, and the OS error category. Raw errno values and
// diagnostic text stay local.
func StartFailureTagsOf(err error) map[string]string {
	return map[string]string{
		"failure_reason": string(StartFailureReasonOf(err)),
		"failure_stage":  string(StartFailureStageOf(err)),
		"os_error_kind":  startFailureOSErrorKind(err),
	}
}

// startFailureOSErrorKind maps the innermost OS error to Rust's bounded
// `os_error_kind` categories. An error chain without an OS error reports
// "none"; an OS error outside the known categories reports "other".
func startFailureOSErrorKind(err error) string {
	if err == nil {
		return "none"
	}
	if !hasOSErrorInChain(err) {
		return "none"
	}
	switch {
	case errors.Is(err, fs.ErrPermission):
		return "permission_denied"
	case errors.Is(err, fs.ErrNotExist):
		return "not_found"
	case errors.Is(err, fs.ErrExist):
		return "already_exists"
	case errors.Is(err, syscall.EAGAIN):
		return "would_block"
	case errors.Is(err, syscall.ETIMEDOUT):
		return "timed_out"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused"
	case errors.Is(err, syscall.EINVAL):
		return "invalid_input"
	case errors.Is(err, syscall.ENOSPC):
		return "storage_full"
	case errors.Is(err, syscall.EROFS):
		return "read_only_filesystem"
	case errors.Is(err, syscall.EBUSY):
		return "resource_busy"
	}
	return "other"
}

func hasOSErrorInChain(err error) bool {
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	var sysErr *os.SyscallError
	var errno syscall.Errno
	return errors.As(err, &pathErr) || errors.As(err, &linkErr) ||
		errors.As(err, &sysErr) || errors.As(err, &errno)
}
