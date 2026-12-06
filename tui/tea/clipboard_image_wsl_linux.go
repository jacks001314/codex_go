//go:build linux

package tea

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"syscall"
	"time"

	"codex_go/envutil"
	codextui "codex_go/tui"
)

// defaultWSLClipboardImage resolves the Windows side from trusted system
// locations only, so a PATH entry cannot smuggle in a different shell
// (Rust system_executable, #42324).
func defaultWSLClipboardImageOptions() wslClipboardImageOptions {
	return wslClipboardImageOptions{
		IsWSL:             codextui.IsProbablyWSL,
		WindowsExecutable: envutil.TrustedExecutable,
		Run:               runWSLClipboardDump,
		WSLPathExists:     wslpathInstalled,
		RunWSLPath:        runWSLPath,
		ReadMountInfo:     func() ([]byte, error) { return os.ReadFile("/proc/self/mountinfo") },
		DecodeFile:        decodeClipboardImageFile,
	}
}

// pasteWSLClipboardImagePlatform runs the Windows clipboard fallback with the
// real platform hooks.
func pasteWSLClipboardImagePlatform(ctx context.Context) (string, bool) {
	return pasteWSLClipboardImage(ctx, defaultWSLClipboardImageOptions())
}

func wslpathInstalled() bool {
	info, err := os.Stat("/bin/wslpath")
	return err == nil && !info.IsDir()
}

// runWSLClipboardDump spawns the Windows shell through /bin/sh: spawning a
// Windows executable directly can stall under WSL (Rust shell_command), and the
// child owns its process group so a wedged interop call dies with the timeout.
func runWSLClipboardDump(ctx context.Context, executable string, args []string) ([]byte, error) {
	argv := append([]string{"-c", `exec "$@"`, "codex-wsl-image", executable}, args...)
	command := exec.CommandContext(ctx, "/bin/sh", argv...)
	// The trusted PATH is the only lookup path the child gets; the shell and the
	// Windows helper are both addressed by absolute path (Rust system_path).
	systemPath, _ := envutil.TrustedSystemPath()
	command.Env = []string{"PATH=" + systemPath}
	var stdout bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = nil
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.WaitDelay = 100 * time.Millisecond
	command.Cancel = func() error {
		if command.Process == nil {
			return nil
		}
		if err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL); err != nil {
			return command.Process.Kill()
		}
		return nil
	}
	if err := command.Run(); err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

// runWSLPath maps one Windows path with the WSL-installed helper. wslpath reads
// its working directory even for absolute paths, so the child starts at /.
func runWSLPath(ctx context.Context, windowsPath string) ([]byte, error) {
	command := exec.CommandContext(ctx, "/bin/wslpath", "-u", windowsPath)
	command.Dir = "/"
	command.WaitDelay = 100 * time.Millisecond
	var stdout bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = nil
	if err := command.Run(); err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}
