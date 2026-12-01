package appserverdaemon

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
	"testing"
)

// TestStartFailureTagsLikeRust mirrors Rust #65049: failures carry a bounded
// reason, the startup stage, and an OS error category, and neither raw errno
// values nor diagnostic text leak into the metric.
func TestStartFailureTagsLikeRust(t *testing.T) {
	missing := wrapStartErrorAt(StartFailureSpawn, StartStageProcessSpawn,
		&fs.PathError{Op: "fork", Path: "/opt/codex", Err: syscall.ENOENT})
	tags := StartFailureTagsOf(missing)
	if tags["failure_reason"] != "spawn" || tags["failure_stage"] != "process_spawn" || tags["os_error_kind"] != "not_found" {
		t.Fatalf("missing executable tags = %#v", tags)
	}

	unknown := StartFailureTagsOf(wrapStartErrorAt(StartFailureOther, StartStageBackendStart,
		&fs.PathError{Op: "rename", Path: "daemon.pid", Err: syscall.Errno(0x7fff_fffe)}))
	if unknown["failure_reason"] != "other" || unknown["failure_stage"] != "backend_start" || unknown["os_error_kind"] != "other" {
		t.Fatalf("unknown OS code tags = %#v", unknown)
	}

	plain := StartFailureTagsOf(errors.New("boom"))
	if plain["failure_reason"] != "other" || plain["failure_stage"] != "unknown" || plain["os_error_kind"] != "none" {
		t.Fatalf("diagnostic-only tags = %#v", plain)
	}

	restricted := StartFailureTagsOf(&DetachedLaunchRestrictedError{err: errors.New("job")})
	if restricted["failure_reason"] != "windows_detach_restricted" || restricted["failure_stage"] != "process_spawn" {
		t.Fatalf("detach restriction tags = %#v", restricted)
	}
	if got := StartFailureStageOf(wrapStartError(StartFailureReadinessTimeout, errors.New("not ready"))); got != StartStageReadiness {
		t.Fatalf("derived readiness stage = %q", got)
	}
	if got := StartFailureStageOf(wrapStartError(StartFailureInstall, errors.New("install"))); got != StartStageInstall {
		t.Fatalf("derived install stage = %q", got)
	}
}

// TestPIDStartStageFailureTagsLikeRust pins the post-spawn stages: Rust labels
// the record-building step process_identity, reports an already-exited child as
// an early child exit at that stage, and keeps spawn failures at process_spawn.
func TestPIDStartStageFailureTagsLikeRust(t *testing.T) {
	identity := startPIDStageFailure(pidProcessStageFailure(StartStageProcessIdentity, uint32(os.Getpid()), errors.New("identity")))
	if tags := StartFailureTagsOf(identity); tags["failure_reason"] != "other" ||
		tags["failure_stage"] != "process_identity" || tags["os_error_kind"] != "none" {
		t.Fatalf("live identity failure tags = %#v", tags)
	}

	early := startPIDStageFailure(pidProcessStageFailure(StartStageProcessIdentity, 0x7fff_fffe, errors.New("gone")))
	if tags := StartFailureTagsOf(early); tags["failure_reason"] != "early_child_exit" ||
		tags["failure_stage"] != "process_identity" || tags["os_error_kind"] != "none" {
		t.Fatalf("exited identity failure tags = %#v", tags)
	}

	spawn := startPIDStageFailure(&fs.PathError{Op: "fork", Path: "/opt/codex", Err: syscall.ENOENT})
	if tags := StartFailureTagsOf(spawn); tags["failure_reason"] != "spawn" ||
		tags["failure_stage"] != "process_spawn" || tags["os_error_kind"] != "not_found" {
		t.Fatalf("spawn failure tags = %#v", tags)
	}
}
