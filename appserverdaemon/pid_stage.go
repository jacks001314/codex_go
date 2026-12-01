package appserverdaemon

import "errors"

// pidStartStageError marks a launch failure that happened after the child
// process spawned, so the startup metric reports the step that failed instead
// of the broad spawn reason (Rust #65049 StartFailure::Backend and
// EarlyChildExit carry the stage).
type pidStartStageError struct {
	stage     StartFailureStage
	earlyExit bool
	err       error
}

func (e *pidStartStageError) Error() string { return e.err.Error() }

func (e *pidStartStageError) Unwrap() error { return e.err }

// pidProcessStageFailure classifies a post-spawn launch failure at stage. A
// child that already exited is an early child exit at that stage, matching
// Rust's `child.try_wait()` check around the process_identity record.
func pidProcessStageFailure(stage StartFailureStage, pid uint32, err error) error {
	exited := pid != 0 && !pidProcessExists(pid)
	return &pidStartStageError{stage: stage, earlyExit: exited, err: err}
}

// startPIDStageFailure keeps the bounded reason and stage for a failed PID
// backend start. Spawn failures stay spawn at process_spawn; a later stage
// reports other (or early_child_exit) at the stage that failed.
func startPIDStageFailure(err error) error {
	var staged *pidStartStageError
	if errors.As(err, &staged) {
		if staged.earlyExit {
			return wrapStartErrorAt(StartFailureEarlyChildExit, staged.stage, err)
		}
		return wrapStartErrorAt(StartFailureOther, staged.stage, err)
	}
	return wrapStartErrorAt(StartFailureSpawn, StartStageProcessSpawn, err)
}
