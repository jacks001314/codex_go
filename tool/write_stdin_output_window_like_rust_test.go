package tool

import (
	"context"
	"strings"
	"testing"
	"time"

	"codex_go/execserver"
)

// TestAcceptedTerminalWriteStartsTheOutputWindowImmediatelyLikeRust covers Rust
// #65686: a write the terminal accepts opens the output collection window at
// once, so the wait for a reply is the yield window itself rather than that
// window plus a fixed pause.
func TestAcceptedTerminalWriteStartsTheOutputWindowImmediatelyLikeRust(t *testing.T) {
	probeCtx, cancelProbe := context.WithTimeout(context.Background(), 3*time.Second)
	ttyAvailable, probeErr := execserver.TTYOutputAvailable(probeCtx)
	cancelProbe()
	if probeErr != nil || !ttyAvailable {
		t.Skipf("host PTY output is unavailable: %v", probeErr)
	}
	serverCtx, cancelServer := context.WithCancel(context.Background())
	defer cancelServer()
	var listenOutput lockedUnifiedExecBuffer
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- execserver.NewServer().ServeTransport(serverCtx, "ws://127.0.0.1:0", nil, &listenOutput)
	}()
	remoteURL := waitUnifiedExecServerURL(t, &listenOutput)

	manager := NewUnifiedExecManagerWithOptions(2, unifiedExecMinEmptyPollYieldMS)
	defer manager.Close()
	opened, err := manager.Exec(context.Background(), &ShellRequest{
		Command:                  unifiedExecHelperCommand("echo"),
		HookCommand:              "remote echo helper",
		CWD:                      t.TempDir(),
		TTY:                      true,
		YieldTimeMS:              unifiedExecMinYieldMS,
		TimeoutMS:                15_000,
		UnifiedExecRemoteURL:     remoteURL,
		UnifiedExecEnvironmentID: "remote",
	}, "call-write-window")
	if err != nil {
		t.Fatalf("remote Exec() error = %v", err)
	}
	if opened.ProcessID == nil || !strings.Contains(opened.Stdout, "READY") {
		t.Fatalf("opened = %#v", opened)
	}

	started := time.Now()
	continued, err := manager.WriteStdin(context.Background(), &WriteStdinArgs{
		SessionID:   *opened.ProcessID,
		Chars:       "hello\n",
		YieldTimeMS: unifiedExecMinYieldMS,
	}, nil)
	wall := time.Since(started)
	if err != nil {
		t.Fatalf("WriteStdin() error = %v", err)
	}
	if continued == nil || continued.ProcessID == nil || !strings.Contains(continued.Stdout, "ECHO:hello") {
		t.Fatalf("WriteStdin() = %#v, want the echoed reply", continued)
	}
	if pause := wall - continued.Duration; pause > 50*time.Millisecond {
		t.Fatalf("WriteStdin() waited %s before opening the output window (wall %s, collection %s)", pause, wall, continued.Duration)
	}

	cancelServer()
	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatalf("exec-server shutdown error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("exec-server did not stop")
	}
}
