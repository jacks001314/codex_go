//go:build linux

package appserverdaemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestPIDStartTimeFallsBackToProcIdentityLikeRust mirrors Rust #65043: a
// BusyBox-style `ps` that rejects our arguments must not block a launch when
// /proc identifies the live process. The record keeps an empty legacy
// timestamp and matches the process through its native identity.
func TestPIDStartTimeFallsBackToProcIdentityLikeRust(t *testing.T) {
	binDir := t.TempDir()
	brokenPS := filepath.Join(binDir, "ps")
	if err := os.WriteFile(brokenPS, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	command := exec.Command("sleep", "30")
	if err := command.Start(); err != nil {
		t.Fatalf("start sleeper: %v", err)
	}
	pid := uint32(command.Process.Pid)
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	})

	if _, err := readPIDProcessStartTime(pid); err == nil {
		t.Fatal("readPIDProcessStartTime succeeded with a failing ps")
	}
	if !linuxPIDProcessStartTimeFallback(pid) {
		t.Fatal("live /proc identity was not accepted as a launch fallback")
	}
	identity, err := readNativePIDProcessIdentity(pid)
	if err != nil || identity == nil {
		t.Fatalf("read identity = %#v, %v", identity, err)
	}
	record := &PIDRecord{PID: pid, ProcessStartTime: "", ProcessIdentity: identity}
	matched, err := processMatchesPIDRecord(record)
	if err != nil || !matched {
		t.Fatalf("processMatchesPIDRecord = %v, %v; want true", matched, err)
	}
}
