//go:build windows

package tea

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"codex_go/rollout"

	gopty "github.com/aymanbagabas/go-pty"
)

const slashParityEnv = "CODEX_GO_SLASH_PARITY"
const slashParityLocalExeEnv = "CODEX_GO_EXE"

func TestSystemCodexSlashParityWithConPTY(t *testing.T) {
	if os.Getenv(slashParityEnv) != "1" {
		t.Skipf("set %s=1 to run system Codex vs local code.exe slash parity through ConPTY", slashParityEnv)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("get cwd: %v", err)
	}
	root := filepath.Clean(filepath.Join(cwd, "..", ".."))
	localExe := strings.TrimSpace(os.Getenv(slashParityLocalExeEnv))
	if localExe == "" {
		localExe = filepath.Join(root, "code.exe")
	}
	systemExe := strings.TrimSpace(os.Getenv("CODEX_SYSTEM_EXE"))
	if systemExe == "" {
		systemExe = filepath.Join(os.Getenv("APPDATA"), "npm", "node_modules", "@openai", "codex", "node_modules", "@openai", "codex-win32-x64", "vendor", "x86_64-pc-windows-msvc", "bin", "codex.exe")
	}
	for _, path := range []string{localExe, systemExe} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("required executable %s: %v", path, err)
		}
	}

	commands := []string{"/status", "/mcp"}
	// The two implementations brand themselves differently: the Rust release
	// renders "OpenAI Codex" while the Go binary renders "gcode". That identity
	// difference is a documented allowed mapping (parity/domains.json
	// allowedIdentityMappings: rust "codex" <-> go "gcode"), so each side waits
	// for and asserts its own identity marker, while the shared observable
	// surface (/status, /mcp, model, approval, sandbox, session, ...) must
	// appear in both.
	// The wait helper's Contains is case-sensitive, so each side waits for its
	// exact-case identity rendering.
	system := runCodexSlashPTY(t, systemExe, root, "OpenAI Codex", commands)
	local := runCodexSlashPTY(t, localExe, root, "gcode", commands)

	if !strings.Contains(strings.ToLower(system), "openai codex") {
		t.Fatalf("system output missing its identity marker:\n%s", system)
	}
	for _, want := range []string{
		"/status",
		"/mcp",
		"model",
		"approval",
		"permissions",
		"reasoning low",
		"read only",
		"collaboration mode",
		"session",
	} {
		if !strings.Contains(strings.ToLower(system), strings.ToLower(want)) {
			t.Fatalf("system output missing %q:\n%s", want, system)
		}
		if !strings.Contains(strings.ToLower(local), strings.ToLower(want)) {
			t.Fatalf("local output missing %q:\n%s", want, local)
		}
	}
	if !strings.Contains(strings.ToLower(local), "gcode") {
		t.Fatalf("local output missing its identity marker:\n%s", local)
	}
}

// TestSystemCodexSideResumeParityWithConPTY drives the installed Rust CLI and
// the freshly built Go CLI through the same rollout-only resume and side-chat
// flow. The slash picker itself is covered by the bounded local-history tests;
// this black-box gate starts the selected thread directly so terminal timing
// cannot make picker keystrokes flaky. It uses a fake API key and never starts
// a model turn.
func TestSystemCodexSideResumeParityWithConPTY(t *testing.T) {
	if os.Getenv(slashParityEnv) != "1" {
		t.Skipf("set %s=1 to run system Codex vs local side/resume parity through ConPTY", slashParityEnv)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("get cwd: %v", err)
	}
	root := filepath.Clean(filepath.Join(cwd, "..", ".."))
	localExe := strings.TrimSpace(os.Getenv(slashParityLocalExeEnv))
	if localExe == "" {
		localExe = filepath.Join(root, "code.exe")
	}
	systemExe := strings.TrimSpace(os.Getenv("CODEX_SYSTEM_EXE"))
	if systemExe == "" {
		systemExe = filepath.Join(os.Getenv("APPDATA"), "npm", "node_modules", "@openai", "codex", "node_modules", "@openai", "codex-win32-x64", "vendor", "x86_64-pc-windows-msvc", "bin", "codex.exe")
	}
	system := runCodexSideResumePTY(t, systemExe, root, "OpenAI Codex", nil)
	local := runCodexSideResumePTY(t, localExe, root, "OpenAI Codex", []string{"--no-daemon"})
	for name, output := range map[string]string{"rust": system, "go": local} {
		for _, marker := range []string{"side/resume fixture", "Side chat"} {
			if !strings.Contains(output, marker) {
				t.Fatalf("%s output missing %q:\n%s", name, marker, output)
			}
		}
	}
}

func runCodexSideResumePTY(t *testing.T, exe string, cwd string, startupMarker string, extraArgs []string) string {
	t.Helper()
	home := t.TempDir()
	t.Cleanup(func() {
		killCodexProcessesUnderPath(home)
		time.Sleep(500 * time.Millisecond)
	})
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"sk-test"}`), 0o600); err != nil {
		t.Fatalf("write isolated PTY auth fixture: %v", err)
	}
	config := "[projects." + strconv.Quote(cwd) + "]\ntrust_level = \"trusted\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatalf("write isolated PTY trust fixture: %v", err)
	}
	const threadID = "019fdb85-0000-7000-8000-000000000003"
	now := time.Now().UTC().Add(-time.Minute)
	recorder, err := rollout.NewRecorder(&rollout.CreateParams{
		CodexHome: home, ThreadID: threadID, SessionID: threadID, Source: "cli",
		CWD: cwd, ModelProvider: "openai", HistoryMode: "paginated", Now: now,
	})
	if err != nil {
		t.Fatalf("create rollout fixture: %v", err)
	}
	if err := recorder.AppendTurnStarted("turn-1", now); err != nil {
		t.Fatalf("append fixture turn: %v", err)
	}
	if err := recorder.AppendItem(rollout.Item{ID: "user-1", Type: "user_message", Text: "side/resume fixture", Data: map[string]any{"turn_id": "turn-1"}}); err != nil {
		t.Fatalf("append fixture item: %v", err)
	}
	if err := recorder.AppendTurnComplete("turn-1", now.Add(time.Second), 1000); err != nil {
		t.Fatalf("complete fixture turn: %v", err)
	}
	if err := recorder.Close(); err != nil {
		t.Fatalf("close rollout fixture: %v", err)
	}

	terminal, err := gopty.New()
	if err != nil {
		t.Fatalf("create ConPTY for %s: %v", exe, err)
	}
	if err := terminal.Resize(120, 36); err != nil {
		t.Fatalf("resize ConPTY for %s: %v", exe, err)
	}
	args := append([]string{"--no-alt-screen"}, extraArgs...)
	command := terminal.Command(exe, args...)
	command.Dir = cwd
	command.Env = append(os.Environ(), "CODEX_HOME="+home, "OPENAI_API_KEY=sk-test", "TERM=xterm-256color")
	if err := command.Start(); err != nil {
		t.Fatalf("spawn %s: %v", exe, err)
	}
	exited := make(chan error, 1)
	go func() { exited <- command.Wait() }()
	var output lockedTerminalOutput
	outputDone := make(chan struct{})
	go func() {
		defer close(outputDone)
		buffer := make([]byte, 4096)
		for {
			read, readErr := terminal.Read(buffer)
			if read > 0 {
				output.Write(buffer[:read])
			}
			if readErr != nil {
				return
			}
		}
	}()
	ready, earlyExit := waitForGoPTYOutputOrExit(&output, startupMarker, exited, 45*time.Second)
	if !ready {
		_ = command.Process.Kill()
		t.Fatalf("%s failed to render (exit=%v): %s", exe, earlyExit, output.String())
	}
	// The Rust frame renders its banner before startup/backfill is ready to
	// dispatch slash commands. Wait for the same post-banner settling window as
	// the existing slash parity harness.
	time.Sleep(4 * time.Second)
	for _, input := range []struct {
		text  string
		pause time.Duration
	}{{"/resume", 500 * time.Millisecond}, {"\r", 2 * time.Second}, {"\r", 4 * time.Second}, {"/side", 500 * time.Millisecond}, {"\r", 3 * time.Second}} {
		if _, err := terminal.Write([]byte(input.text)); err != nil {
			t.Fatalf("write to %s: %v", exe, err)
		}
		time.Sleep(input.pause)
	}
	_ = command.Process.Kill()
	conPTY, ok := terminal.(gopty.ConPty)
	if ok {
		_ = conPTY.InputPipe().Close()
		_ = conPTY.OutputPipe().Close()
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not stop; output=%q", exe, output.String())
	}
	select {
	case <-outputDone:
	case <-time.After(time.Second):
		t.Fatalf("timed out draining %s", exe)
	}
	return output.String()
}

func runCodexSlashPTY(t *testing.T, exe string, cwd string, startupMarker string, commands []string) string {
	t.Helper()
	home := t.TempDir()
	// A daemon launched for this session can outlive the TUI and keep its
	// socket open, so stop only processes rooted at this test's CODEX_HOME
	// before TempDir cleanup runs.
	t.Cleanup(func() {
		killCodexProcessesUnderPath(home)
		time.Sleep(500 * time.Millisecond)
	})
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"sk-test"}`), 0o600); err != nil {
		t.Fatalf("write isolated PTY auth fixture: %v", err)
	}
	config := "[projects." + strconv.Quote(cwd) + "]\ntrust_level = \"trusted\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatalf("write isolated PTY trust fixture: %v", err)
	}
	terminal, err := gopty.New()
	if err != nil {
		t.Fatalf("create production ConPTY for %s: %v", exe, err)
	}
	if err := terminal.Resize(120, 36); err != nil {
		t.Fatalf("resize production ConPTY for %s: %v", exe, err)
	}
	command := terminal.Command(exe, "--no-alt-screen")
	command.Dir = cwd
	command.Env = append(os.Environ(),
		"CODEX_HOME="+home,
		"OPENAI_API_KEY=sk-test",
		"TERM=xterm-256color",
	)
	if err := command.Start(); err != nil {
		t.Fatalf("spawn %s through production ConPTY: %v", exe, err)
	}
	exited := make(chan error, 1)
	go func() { exited <- command.Wait() }()

	var output lockedTerminalOutput
	outputDone := make(chan struct{})
	go func() {
		defer close(outputDone)
		buffer := make([]byte, 4096)
		for {
			read, readErr := terminal.Read(buffer)
			if read > 0 {
				output.Write(buffer[:read])
			}
			if readErr != nil {
				return
			}
		}
	}()
	ready, earlyExit := waitForGoPTYOutputOrExit(&output, startupMarker, exited, 10*time.Second)
	if !ready {
		if earlyExit != nil {
			t.Fatalf("%s exited before rendering: %v output=%q", exe, earlyExit, output.String())
		}
		_ = command.Process.Kill()
		t.Fatalf("%s did not render through production ConPTY; output=%q", exe, output.String())
	}
	time.Sleep(3 * time.Second)
	for _, command := range commands {
		if _, err := terminal.Write([]byte(command + "\r")); err != nil {
			t.Fatalf("write %q to %s: %v", command, exe, err)
		}
		time.Sleep(750 * time.Millisecond)
	}
	time.Sleep(2 * time.Second)
	_ = command.Process.Kill()
	conPTY, ok := terminal.(gopty.ConPty)
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		if ok {
			_ = conPTY.InputPipe().Close()
		}
		t.Fatalf("%s did not stop after slash capture; output=%q", exe, output.String())
	}
	if ok {
		_ = conPTY.InputPipe().Close()
		_ = conPTY.OutputPipe().Close()
	}
	select {
	case <-outputDone:
	case <-time.After(time.Second):
		t.Fatalf("timed out draining %s ConPTY output", exe)
	}
	return output.String()
}
