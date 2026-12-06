package tea

// Rust parity: codex-rs/tui/src/clipboard_paste.rs try_wsl_clipboard_fallback
// (#65362). Under WSL the native selection helpers cannot reach the Windows
// clipboard, so the paste asks the Windows side to save the clipboard image to
// a temporary PNG and maps the resulting Windows path back into the distro.
//
// The helpers live here, without a build tag, so the path mapping and the
// shell-selection order stay testable on every host; the platform wiring that
// runs them is in clipboard_image_wsl_linux.go.

import (
	"context"
	"errors"
	"path"
	"strings"

	codextui "codex_go/tui"
	"codex_go/tui/imagedecode"
)

// wslClipboardDumpScript saves the clipboard image to a temporary PNG and
// prints the Windows path. Output is forced to UTF-8 so powershell.exe and pwsh
// agree on the encoding. Like Rust, the script never evaluates clipboard
// contents and exits non-zero when the clipboard holds no image.
const wslClipboardDumpScript = `[Console]::OutputEncoding = [System.Text.Encoding]::UTF8; $img = Get-Clipboard -Format Image; if ($img -ne $null) { $p = [System.IO.Path]::ChangeExtension([System.IO.Path]::GetTempFileName(), 'png'); $img.Save($p, [System.Drawing.Imaging.ImageFormat]::Png); Write-Output $p } else { exit 1 }`

// wslClipboardImageNames lists the Windows shells Rust tries, in order.
var wslClipboardImageNames = []string{"powershell.exe", "pwsh", "powershell"}

// wslClipboardImageOptions supplies the platform hooks so the fallback can be
// exercised without WSL or PowerShell.
type wslClipboardImageOptions struct {
	// IsWSL reports whether this is a WSL distro (Rust is_probably_wsl).
	IsWSL func() bool
	// WindowsExecutable resolves a Windows interop helper from trusted system
	// locations only, never from PATH (Rust system_executable, #42324).
	WindowsExecutable func(name string) (string, bool)
	// Run executes one Windows shell and returns its stdout.
	Run func(ctx context.Context, executable string, args []string) ([]byte, error)
	// WSLPathExists reports whether /bin/wslpath is installed.
	WSLPathExists func() bool
	// RunWSLPath runs `/bin/wslpath -u <windowsPath>` and returns its stdout.
	RunWSLPath func(ctx context.Context, windowsPath string) ([]byte, error)
	// ReadMountInfo returns /proc/self/mountinfo for the default-mount fallback.
	ReadMountInfo func() ([]byte, error)
	// DecodeFile rejects a mapped path that is not a decodable image.
	DecodeFile func(path string) error
}

// pasteWSLClipboardImage asks the Windows side for the clipboard image and
// returns the mapped distro path. ok is false whenever the host is not WSL, no
// trusted shell is installed, the clipboard holds no image, or the saved file
// does not map back into this distro.
func pasteWSLClipboardImage(ctx context.Context, opts wslClipboardImageOptions) (string, bool) {
	if opts.IsWSL == nil || !opts.IsWSL() {
		return "", false
	}
	if opts.WindowsExecutable == nil || opts.Run == nil {
		return "", false
	}
	args := []string{"-NoProfile", "-Command", wslClipboardDumpScript}
	for _, name := range wslClipboardImageNames {
		executable, ok := opts.WindowsExecutable(name)
		if !ok {
			continue
		}
		output, err := opts.Run(ctx, executable, args)
		if err != nil {
			continue
		}
		windowsPath := strings.TrimSpace(string(output))
		if windowsPath == "" {
			continue
		}
		mapped, ok := convertWindowsPathToWSL(ctx, windowsPath, opts)
		if !ok {
			continue
		}
		// Rust validates the dimensions before handing the path over; the Go
		// contract needs a decodable image for the same reason.
		if opts.DecodeFile != nil {
			if err := opts.DecodeFile(mapped); err != nil {
				continue
			}
		}
		return mapped, true
	}
	return "", false
}

// convertWindowsPathToWSL maps a `C:\...` path into the distro (Rust
// convert_windows_path_to_wsl): /bin/wslpath when installed, otherwise the
// default `/mnt/<drive>` mount proven by /proc/self/mountinfo.
func convertWindowsPathToWSL(ctx context.Context, input string, opts wslClipboardImageOptions) (string, bool) {
	if !isWindowsDrivePath(input) {
		return "", false
	}
	if opts.WSLPathExists != nil && opts.WSLPathExists() && opts.RunWSLPath != nil {
		output, err := opts.RunWSLPath(ctx, input)
		if err != nil {
			return "", false
		}
		// wslpath ends its answer with a newline; an empty or relative answer
		// means the mapping failed.
		mapped := strings.TrimSuffix(string(output), "\n")
		if !strings.HasPrefix(mapped, "/") {
			return "", false
		}
		return mapped, true
	}
	if opts.ReadMountInfo == nil {
		return "", false
	}
	mountinfo, err := opts.ReadMountInfo()
	if err != nil {
		return "", false
	}
	return windowsPathOnDefaultMount(input, mountinfo)
}

// windowsPathOnDefaultMount maps a drive path to `/mnt/<drive>` only when that
// mount point actually exists in this mount namespace.
func windowsPathOnDefaultMount(input string, mountinfo []byte) (string, bool) {
	if !isWindowsDrivePath(input) {
		return "", false
	}
	drive := strings.ToLower(input[:1])
	mountPoint := "/mnt/" + drive
	if !mountInfoHasMountPoint(mountinfo, mountPoint) {
		return "", false
	}
	mapped := mountPoint
	for _, component := range strings.FieldsFunc(input[2:], func(r rune) bool { return r == '\\' || r == '/' }) {
		switch component {
		case "", ".":
			continue
		case "..":
			if mapped == mountPoint {
				return "", false
			}
			mapped = path.Dir(mapped)
		default:
			mapped = path.Join(mapped, component)
		}
	}
	return mapped, true
}

// mountInfoHasMountPoint reports whether field five of any mountinfo line is
// the mount point; an ordinary directory at the same path is not enough.
func mountInfoHasMountPoint(mountinfo []byte, mountPoint string) bool {
	for _, line := range strings.Split(string(mountinfo), "\n") {
		fields := strings.Split(line, " ")
		if len(fields) > 4 && fields[4] == mountPoint {
			return true
		}
	}
	return false
}

// isWindowsDrivePath matches `C:\...` and `C:/...` (Rust is_windows_drive_path).
func isWindowsDrivePath(input string) bool {
	if len(input) < 3 {
		return false
	}
	drive := input[0]
	if (drive < 'a' || drive > 'z') && (drive < 'A' || drive > 'Z') {
		return false
	}
	return input[1] == ':' && (input[2] == '\\' || input[2] == '/')
}

// wslClipboardImageFallbackApplies mirrors Rust's guard: only clipboard
// unavailability, a missing image, or a failed image read reach the Windows
// fallback. An encode or IO failure stays authoritative.
func wslClipboardImageFallbackApplies(err error) bool {
	var pasteErr codextui.PasteImageError
	if !errors.As(err, &pasteErr) {
		return false
	}
	switch pasteErr.Kind {
	case codextui.PasteImageClipboardUnavailable, codextui.PasteImageNoImage, codextui.PasteImageImageReadFailed:
		return true
	}
	return false
}

// decodeClipboardImageFile validates a mapped clipboard path.
func decodeClipboardImageFile(imagePath string) error {
	_, err := imagedecode.DecodeFile(imagePath, 0)
	return err
}
