package tool

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"
)

// Mirrors Rust #64753 (core/tests/suite/network_approval_completion.rs
// `interrupt_during_remote_recovery_does_not_start`): an interrupt that arrives
// while the command is still waiting for its executor connection must cancel the
// wait instead of launching the command afterwards, and it must leave no
// process behind.
func TestUnifiedExecStartupCancelInterruptsRemoteConnectionLikeRust(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	defer func() { _ = listener.Close() }()
	// Accept the connection but never answer the upgrade, so the dial stays in
	// the connection-recovery window until the caller is cancelled.
	accepted := make(chan net.Conn, 1)
	go func() {
		if conn, acceptErr := listener.Accept(); acceptErr == nil {
			accepted <- conn
		}
		close(accepted)
	}()

	manager := NewUnifiedExecManagerWithOptions(2, unifiedExecMinEmptyPollYieldMS)
	defer manager.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	done := make(chan error, 1)
	go func() {
		_, execErr := manager.Exec(ctx, &ShellRequest{
			Command:                  unifiedExecHelperCommand("echo"),
			CWD:                      t.TempDir(),
			UnifiedExecRemoteURL:     fmt.Sprintf("ws://%s", listener.Addr().String()),
			UnifiedExecEnvironmentID: "remote",
			UnifiedExecThreadID:      "thread-startup-cancel",
			UnifiedExecTurnID:        "turn-startup-cancel",
		}, "call-startup-cancel")
		done <- execErr
	}()

	select {
	case execErr := <-done:
		if !errors.Is(execErr, context.Canceled) {
			t.Fatalf("Exec() error = %v, want context.Canceled", execErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled startup kept waiting for the executor connection")
	}
	if conn, ok := <-accepted; ok && conn != nil {
		_ = conn.Close()
	}
	if processes := manager.ListProcesses("thread-startup-cancel"); len(processes) != 0 {
		t.Fatalf("cancelled startup left processes behind: %#v", processes)
	}
}

// Mirrors the second half of Rust #64753: a command that already reported its
// exit keeps that result even when the interrupt arrives in the same window.
func TestUnifiedExecCollectPrefersReportedExitOverCancelLikeRust(t *testing.T) {
	manager := NewUnifiedExecManagerWithOptions(1, unifiedExecMinEmptyPollYieldMS)
	exitCode := 0
	process := &unifiedExecProcess{
		id:         1,
		callID:     "call-exited",
		done:       make(chan struct{}),
		eventDone:  make(chan struct{}),
		output:     newUnifiedExecHeadTailBuffer(unifiedExecOutputMaxBytes),
		transcript: newUnifiedExecHeadTailBuffer(unifiedExecOutputMaxBytes),
		threadID:   "thread-exited",
		turnID:     "turn-exited",
	}
	process.finishWithExit(nil, &exitCode)
	manager.mu.Lock()
	manager.processes = map[int]*unifiedExecProcess{1: process}
	manager.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := manager.collect(ctx, process, 0, nil)
	if err != nil {
		t.Fatalf("collect() error = %v", err)
	}
	if !result.HasExitCode || result.ExitCode != 0 {
		t.Fatalf("collect() result = %#v, want the reported exit", result)
	}
	if result.ProcessID != nil {
		t.Fatalf("collect() kept a process id for an exited command: %#v", result)
	}
}
