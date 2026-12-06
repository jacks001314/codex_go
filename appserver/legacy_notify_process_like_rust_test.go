package appserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// Rust #65311: the saved notifier is launched directly, with its original
// arguments and the full legacy payload, without waiting for the Computer Use
// helper's cleanup to finish.
func TestLegacyNotifyLaunchesSavedNotifierWhileCleanupRunsLikeRust(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process test relies on shell scripts")
	}
	dir := t.TempDir()
	helperDir := filepath.Join(dir, "SkyComputerUseClient.app", "Contents", "MacOS")
	if err := os.MkdirAll(helperDir, 0o755); err != nil {
		t.Fatalf("mkdir helper: %v", err)
	}
	helperPath := filepath.Join(helperDir, "SkyComputerUseClient")
	helperOut := filepath.Join(dir, "helper.out")
	notifierOut := filepath.Join(dir, "notifier.out")

	helperScript := "#!/bin/sh\nsleep 3\nprintf '%s' \"$1\" > " + helperOut + "\n"
	writeLegacyNotifyScript(t, helperPath, helperScript)
	notifierPath := filepath.Join(dir, "notify.sh")
	writeLegacyNotifyScript(t, notifierPath, "#!/bin/sh\nprintf '%s' \"$1\" > "+notifierOut+"\n")

	saved, err := json.Marshal([]string{notifierPath})
	if err != nil {
		t.Fatalf("marshal saved argv: %v", err)
	}
	argv := []string{helperPath, "turn-ended", "--previous-notify", string(saved)}
	payload := legacyNotifyPayload{
		ThreadID:             "thread-1",
		TurnID:               "turn-1",
		CWD:                  "/work",
		InputMessages:        []string{"do the thing"},
		LastAssistantMessage: stringPtr("done"),
	}

	router := &RuntimeRouter{}
	started := time.Now()
	router.runLegacyNotify(context.Background(), argv, payload)
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("runLegacyNotify waited %s for cleanup", elapsed)
	}

	// The notifier's payload lands while the helper is still sleeping.
	deadline := time.Now().Add(2500 * time.Millisecond)
	for {
		if body, err := os.ReadFile(notifierOut); err == nil && len(body) > 0 {
			var decoded legacyNotifyPayload
			if err := json.Unmarshal(body, &decoded); err != nil {
				t.Fatalf("notifier payload %q: %v", string(body), err)
			}
			if decoded.Type != "agent-turn-complete" || decoded.ThreadID != "thread-1" || decoded.TurnID != "turn-1" {
				t.Fatalf("notifier payload = %#v", decoded)
			}
			if len(decoded.InputMessages) != 1 || decoded.InputMessages[0] != "do the thing" {
				t.Fatalf("notifier input messages = %v, want the full legacy payload", decoded.InputMessages)
			}
			if decoded.LastAssistantMessage == nil || *decoded.LastAssistantMessage != "done" {
				t.Fatalf("notifier last assistant message = %v", decoded.LastAssistantMessage)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the saved notifier never received its payload")
		}
		time.Sleep(25 * time.Millisecond)
	}

	// The helper gets turn metadata only, and it still runs to completion.
	helperDeadline := time.Now().Add(6 * time.Second)
	for {
		if body, err := os.ReadFile(helperOut); err == nil && len(body) > 0 {
			var metadata map[string]any
			if err := json.Unmarshal(body, &metadata); err != nil {
				t.Fatalf("helper payload %q: %v", string(body), err)
			}
			if len(metadata) != 3 {
				t.Fatalf("helper payload = %v, want only type/thread-id/turn-id", metadata)
			}
			for _, key := range []string{"type", "thread-id", "turn-id"} {
				if _, ok := metadata[key]; !ok {
					t.Fatalf("helper payload missing %q: %v", key, metadata)
				}
			}
			for _, key := range []string{"input-messages", "last-assistant-message", "cwd"} {
				if _, ok := metadata[key]; ok {
					t.Fatalf("helper payload leaked %q: %v", key, metadata)
				}
			}
			break
		}
		if time.Now().After(helperDeadline) {
			t.Fatal("the helper never reported its metadata")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Rust #65311 returns from the hook as soon as both children are launched, so a
// slow notifier never blocks turn completion. This variant runs on every
// platform, which the Unix helper test above cannot do.
func TestLegacyNotifyReturnsBeforeTheNotifierExitsLikeRust(t *testing.T) {
	dir := t.TempDir()
	var argv []string
	if runtime.GOOS == "windows" {
		marker := filepath.Join(dir, "slow.txt")
		script := filepath.Join(dir, "slow.cmd")
		writeLegacyNotifyScript(t, script, "@echo off\r\nping -n 4 127.0.0.1 > nul\r\ntype nul > "+marker+"\r\n")
		argv = []string{"cmd", "/c", script}
	} else {
		script := filepath.Join(dir, "slow.sh")
		writeLegacyNotifyScript(t, script, "#!/bin/sh\nsleep 3\nprintf done > "+filepath.Join(dir, "slow.txt")+"\n")
		argv = []string{script}
	}

	router := &RuntimeRouter{}
	started := time.Now()
	router.runLegacyNotify(context.Background(), argv, legacyNotifyPayload{ThreadID: "thread-1", TurnID: "turn-1"})
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("runLegacyNotify blocked for %s, want it to return after the spawn", elapsed)
	}
}

func writeLegacyNotifyScript(t *testing.T, path string, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write script %s: %v", path, err)
	}
}
