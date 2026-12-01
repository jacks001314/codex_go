package execserver

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const (
	detachedOutputHelperEnv = "CODEX_EXEC_DETACHED_HELPER"
	detachedOutputChildEnv  = "CODEX_EXEC_DETACHED_CHILD"
)

// TestExecServerDetachedOutputHelper is the process the regression below starts.
// It leaves a grandchild holding the inherited output stream after it exits.
func TestExecServerDetachedOutputHelper(t *testing.T) {
	if os.Getenv(detachedOutputHelperEnv) != "1" {
		t.Skip("helper process only")
	}
	if os.Getenv(detachedOutputChildEnv) == "1" {
		time.Sleep(500 * time.Millisecond)
		fmt.Print("late\n")
		return
	}
	child := exec.Command(os.Args[0], "-test.run=^TestExecServerDetachedOutputHelper$")
	child.Env = append(os.Environ(), detachedOutputHelperEnv+"=1", detachedOutputChildEnv+"=1")
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "start detached writer: %v\n", err)
		t.Fatalf("start detached writer: %v", err)
	}
	fmt.Fprintf(os.Stderr, "started detached writer %d\n", child.Process.Pid)
	time.Sleep(50 * time.Millisecond)
}

// TestExitPublishesWithoutWaitingForDetachedStreamsLikeRust mirrors Rust #65017:
// a detached child keeps the output streams open after the process exits, so the
// exit is published after the short output grace instead of waiting for the
// pipes, and the late output stays readable.
func TestExitPublishesWithoutWaitingForDetachedStreamsLikeRust(t *testing.T) {
	server := NewServer()
	if _, err := server.startProcess(context.Background(), &ExecParams{
		ProcessID: "proc-detached-output",
		Argv:      []string{os.Args[0], "-test.run=^TestExecServerDetachedOutputHelper$"},
		CWD:       "",
		EnvPolicy: &ExecEnvPolicy{Inherit: "core", IgnoreDefaultExcludes: true},
		Env:       map[string]string{detachedOutputHelperEnv: "1"},
	}); err != nil {
		t.Fatalf("startProcess() error = %v", err)
	}
	started := time.Now()
	after := uint64(0)
	wait := uint64(500)
	var exitCursor uint64
	var exitChunks []outputChunk
	for {
		response, err := server.readProcess(&ReadParams{ProcessID: "proc-detached-output", AfterSeq: &after, WaitMS: &wait})
		if err != nil {
			t.Fatalf("readProcess() error = %v", err)
		}
		if len(response.Chunks) > 0 {
			after = response.Chunks[len(response.Chunks)-1].Seq
		}
		if response.Exited {
			exitCursor = after
			exitChunks = response.Chunks
			break
		}
		if time.Since(started) > 1500*time.Millisecond {
			t.Fatalf("process/exited was not published within 1.5s: %+v", response)
		}
	}
	// The exit must be published while the detached writer still owns the pipe,
	// so no output written after the exit may be part of the exit observation.
	if strings.Contains(decodedChunks(exitChunks, "stdout"), "late") {
		t.Fatalf("process/exited waited for the detached writer: %q", decodedChunks(exitChunks, "stdout"))
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		lateWait := uint64(500)
		response, err := server.readProcess(&ReadParams{ProcessID: "proc-detached-output", AfterSeq: &exitCursor, WaitMS: &lateWait})
		if err != nil {
			t.Fatalf("late readProcess() error = %v", err)
		}
		if strings.Contains(decodedChunks(response.Chunks, "stdout"), "late") {
			return
		}
		if len(response.Chunks) > 0 {
			exitCursor = response.Chunks[len(response.Chunks)-1].Seq
		}
		if time.Now().After(deadline) {
			all, _ := server.readProcess(&ReadParams{ProcessID: "proc-detached-output", AfterSeq: new(uint64), WaitMS: new(uint64)})
			t.Fatalf("late output was not readable after exit: %+v all=%+v stderr=%q", response, all, decodedChunks(all.Chunks, "stderr"))
		}
	}
}
