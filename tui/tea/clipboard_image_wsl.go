package tea

// Rust parity: codex-rs/tui/src/clipboard_paste.rs try_wsl_clipboard_fallback
// (#65362, #67665). Under WSL the native selection helpers cannot reach the
// Windows clipboard, so the paste asks the Windows side for the clipboard image.
// The helper answers with PNG bytes rather than a temporary file, and falls back
// to the raw image/png and PNG clipboard formats when WinForms reports no
// bitmap, so a redirected clipboard still pastes.
//
// The helpers live here, without a build tag, so the shell-selection order and
// the payload validation stay testable on every host; the platform wiring that
// runs them is in clipboard_image_wsl_linux.go.

import (
	"context"
	"errors"

	codextui "codex_go/tui"
	"codex_go/tui/imagedecode"
)

// wslClipboardImageScript reads the Windows clipboard image and writes PNG
// bytes to stdout (Rust assets/wsl_clipboard_image.ps1). The bitmap path stays
// first; a redirected clipboard that only carries PNG bytes is copied without
// deserializing clipboard objects, and its payload is size, signature and pixel
// checked before decoding. A truncated first format falls through to the second.
const wslClipboardImageScript = `
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
$img = [System.Windows.Forms.Clipboard]::GetImage()
$source = $null
$png = $null
try {
    if ($null -eq $img) {
        # A redirected clipboard may supply PNG bytes even when Bitmap is unavailable.
        # Copy the native data while the clipboard is open, without deserializing objects.
        Add-Type -TypeDefinition @'
using System;
using System.IO;
using System.Runtime.InteropServices;

public static class ClipboardPng
{
    [DllImport("user32.dll", CharSet = CharSet.Unicode)] static extern uint RegisterClipboardFormat(string name);
    [DllImport("user32.dll")] static extern bool OpenClipboard(IntPtr owner);
    [DllImport("user32.dll")] static extern bool CloseClipboard();
    [DllImport("user32.dll")] static extern IntPtr GetClipboardData(uint format);
    [DllImport("kernel32.dll")] static extern UIntPtr GlobalSize(IntPtr handle);
    [DllImport("kernel32.dll")] static extern IntPtr GlobalLock(IntPtr handle);
    [DllImport("kernel32.dll")] static extern bool GlobalUnlock(IntPtr handle);

    public static MemoryStream Read(string name)
    {
        uint format = RegisterClipboardFormat(name);
        if (format == 0 || !OpenClipboard(IntPtr.Zero)) return null;
        try {
            IntPtr handle = GetClipboardData(format);
            if (handle == IntPtr.Zero) return null;
            IntPtr data = GlobalLock(handle);
            if (data == IntPtr.Zero) return null;
            try {
                return Copy(data, GlobalSize(handle).ToUInt64());
            } finally {
                GlobalUnlock(handle);
            }
        } finally {
            CloseClipboard();
        }
    }

    public static MemoryStream Copy(IntPtr data, ulong length)
    {
        if (length < 33 || length > 1024UL * 1024 * 1024) return null;
        byte[] bytes = new byte[(int)length];
        Marshal.Copy(data, bytes, 0, bytes.Length);
        // PNG signature, then the mandatory 13-byte IHDR chunk.
        if (BitConverter.ToString(bytes, 0, 16) != "89-50-4E-47-0D-0A-1A-0A-00-00-00-0D-49-48-44-52")
            return null;
        int width = System.Net.IPAddress.NetworkToHostOrder(BitConverter.ToInt32(bytes, 16));
        int height = System.Net.IPAddress.NetworkToHostOrder(BitConverter.ToInt32(bytes, 20));
        // Allow at most 512 MiB of pixels even for 16-bit RGBA.
        if (width <= 0 || height <= 0 || (long)width * height > 512L * 1024 * 1024 / 8)
            return null;
        return new MemoryStream(bytes, false);
    }
}
'@
        foreach ($format in 'image/png', 'PNG') {
            $source = [ClipboardPng]::Read($format)
            if ($null -eq $source) { continue }
            try {
                $img = [System.Drawing.Image]::FromStream($source, $false, $true)
                if ($img.RawFormat.Guid -eq [System.Drawing.Imaging.ImageFormat]::Png.Guid) { break }
            } catch {
                # A valid header can precede a truncated image. Try the other format.
            }
            if ($null -ne $img) { $img.Dispose(); $img = $null }
            $source.Dispose()
            $source = $null
        }
        if ($null -eq $img) { exit 1 }
    }
    $png = [System.IO.MemoryStream]::new()
    $img.Save($png, [System.Drawing.Imaging.ImageFormat]::Png)
    if ($png.Length -gt 1GB) { exit 1 }
    $png.WriteTo([Console]::OpenStandardOutput())
} finally {
    if ($null -ne $png) { $png.Dispose() }
    if ($null -ne $img) { $img.Dispose() }
    if ($null -ne $source) { $source.Dispose() }
}
`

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
	// DecodeBytes rejects a payload that is not a decodable image.
	DecodeBytes func(data []byte) error
}

// pasteWSLClipboardImage asks the Windows side for the clipboard image and
// returns its PNG bytes. ok is false whenever the host is not WSL, no trusted
// shell is installed, the clipboard holds no image, or every candidate payload
// is not a decodable image.
func pasteWSLClipboardImage(ctx context.Context, opts wslClipboardImageOptions) ([]byte, bool) {
	if opts.IsWSL == nil || !opts.IsWSL() {
		return nil, false
	}
	if opts.WindowsExecutable == nil || opts.Run == nil {
		return nil, false
	}
	args := []string{"-NoProfile", "-Command", wslClipboardImageScript}
	for _, name := range wslClipboardImageNames {
		executable, ok := opts.WindowsExecutable(name)
		if !ok {
			continue
		}
		output, err := opts.Run(ctx, executable, args)
		if err != nil || len(output) == 0 {
			continue
		}
		// Rust checks the PNG dimensions before handing the payload over; the Go
		// contract needs a decodable image for the same reason.
		if opts.DecodeBytes != nil {
			if err := opts.DecodeBytes(output); err != nil {
				continue
			}
		}
		return output, true
	}
	return nil, false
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

// decodeClipboardImageBytes validates a clipboard payload before it becomes an
// attachment.
func decodeClipboardImageBytes(data []byte) error {
	_, err := imagedecode.DecodeBytes(data, 0)
	return err
}
