package tea

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	codextui "codex_go/tui"
)

type wslImageCalls struct {
	shells   []string
	executed []string
}

// wslImageOptions wires the fallback to fake shells that answer with PNG bytes.
func wslImageOptions(calls *wslImageCalls, isWSL bool) wslClipboardImageOptions {
	return wslClipboardImageOptions{
		IsWSL: func() bool { return isWSL },
		WindowsExecutable: func(name string) (string, bool) {
			calls.shells = append(calls.shells, name)
			switch name {
			case "powershell.exe":
				return "/mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe", true
			case "pwsh":
				return "/mnt/c/Program Files/PowerShell/7/pwsh.exe", true
			}
			return "", false
		},
		Run: func(_ context.Context, executable string, args []string) ([]byte, error) {
			calls.executed = append(calls.executed, executable)
			want := []string{"-NoProfile", "-Command", wslClipboardImageScript}
			if !reflect.DeepEqual(args, want) {
				return nil, errors.New("unexpected arguments")
			}
			return []byte("PNGDATA"), nil
		},
		DecodeBytes: func(data []byte) error {
			if string(data) != "PNGDATA" {
				return errors.New("unexpected payload")
			}
			return nil
		},
	}
}

// Rust #67665: the Windows fallback resolves a trusted shell, asks it for the
// clipboard image, and hands back the PNG bytes it printed.
func TestPasteWSLClipboardImageReturnsPayloadLikeRust(t *testing.T) {
	var calls wslImageCalls
	pasted, ok := pasteWSLClipboardImage(context.Background(), wslImageOptions(&calls, true))
	if !ok {
		t.Fatal("pasteWSLClipboardImage() = false, want the clipboard payload")
	}
	if string(pasted) != "PNGDATA" {
		t.Fatalf("pasted = %q", pasted)
	}
	if !reflect.DeepEqual(calls.executed, []string{"/mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe"}) {
		t.Fatalf("executed = %#v, want only the first trusted shell", calls.executed)
	}
}

// Rust #65362: shells are tried in order and a failing candidate does not end
// the search.
func TestPasteWSLClipboardImageTriesShellsInOrderLikeRust(t *testing.T) {
	var calls wslImageCalls
	options := wslImageOptions(&calls, true)
	options.WindowsExecutable = func(name string) (string, bool) {
		calls.shells = append(calls.shells, name)
		return "/trusted/" + name, name != "powershell"
	}
	options.Run = func(_ context.Context, executable string, _ []string) ([]byte, error) {
		calls.executed = append(calls.executed, executable)
		if strings.HasSuffix(executable, "powershell.exe") {
			return nil, errors.New("interop stalled")
		}
		return []byte("PNGDATA"), nil
	}
	if _, ok := pasteWSLClipboardImage(context.Background(), options); !ok {
		t.Fatal("pasteWSLClipboardImage() = false, want the second shell to succeed")
	}
	if !reflect.DeepEqual(calls.shells, []string{"powershell.exe", "pwsh"}) {
		t.Fatalf("shell candidates = %#v", calls.shells)
	}
	if !reflect.DeepEqual(calls.executed, []string{"/trusted/powershell.exe", "/trusted/pwsh"}) {
		t.Fatalf("executed = %#v, want powershell.exe then pwsh", calls.executed)
	}
}

// Rust #65362: a host that is not WSL, or a shell the trusted resolver refuses,
// never spawns anything.
func TestPasteWSLClipboardImageSkipsUntrustedHostsLikeRust(t *testing.T) {
	var calls wslImageCalls
	if _, ok := pasteWSLClipboardImage(context.Background(), wslImageOptions(&calls, false)); ok {
		t.Fatal("non-WSL host returned a clipboard image")
	}
	if len(calls.shells) != 0 || len(calls.executed) != 0 {
		t.Fatalf("non-WSL calls = %#v", calls)
	}

	var untrusted wslImageCalls
	options := wslImageOptions(&untrusted, true)
	options.WindowsExecutable = func(name string) (string, bool) {
		untrusted.shells = append(untrusted.shells, name)
		return "", false
	}
	if _, ok := pasteWSLClipboardImage(context.Background(), options); ok {
		t.Fatal("untrusted shells produced a clipboard image")
	}
	if len(untrusted.executed) != 0 {
		t.Fatalf("executed = %#v, want no spawn", untrusted.executed)
	}
}

// Rust #67665 validates the payload before handing it over, and keeps
// searching when a candidate is not a decodable image.
func TestPasteWSLClipboardImageRequiresDecodablePayloadLikeRust(t *testing.T) {
	var calls wslImageCalls
	options := wslImageOptions(&calls, true)
	options.DecodeBytes = func([]byte) error { return errors.New("not an image") }
	if _, ok := pasteWSLClipboardImage(context.Background(), options); ok {
		t.Fatal("undecodable clipboard payload was accepted")
	}
	if len(calls.executed) != 2 {
		t.Fatalf("executed = %#v, want both candidate shells tried", calls.executed)
	}

	var empty wslImageCalls
	emptyOptions := wslImageOptions(&empty, true)
	emptyOptions.Run = func(context.Context, string, []string) ([]byte, error) { return nil, nil }
	if _, ok := pasteWSLClipboardImage(context.Background(), emptyOptions); ok {
		t.Fatal("an empty payload produced a clipboard image")
	}
}

// Rust #67665 keeps the bitmap path first and only falls back to the raw
// clipboard formats when WinForms reports no image, validating the payload
// before decoding and trying the second format when the first is truncated.
func TestWSLClipboardImageScriptReadsRawPNGLikeRust(t *testing.T) {
	script := wslClipboardImageScript
	bitmap := strings.Index(script, "Clipboard]::GetImage()")
	rawPNG := strings.Index(script, "foreach ($format in 'image/png', 'PNG')")
	if bitmap < 0 || rawPNG < 0 {
		t.Fatalf("script lost the bitmap or the raw-PNG fallback:\n%s", script)
	}
	if bitmap > rawPNG {
		t.Fatal("the raw clipboard formats must only be read when the bitmap path is empty")
	}
	if strings.Index(script, "'image/png'") > strings.Index(script, "'PNG'") {
		t.Fatal("image/png must be tried before PNG")
	}
	// The payload is checked for its size, PNG signature and pixel count before
	// any decode, so a corrupt or hostile clipboard cannot exhaust the decoder.
	for _, want := range []string{
		"length < 33",
		"length > 1024UL * 1024 * 1024",
		"89-50-4E-47-0D-0A-1A-0A-00-00-00-0D-49-48-44-52",
		"(long)width * height > 512L * 1024 * 1024 / 8",
		"ImageFormat]::Png.Guid",
		"[Console]::OpenStandardOutput()",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("script is missing %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "[System.Windows.Forms.Clipboard]::GetData") {
		t.Fatal("the raw formats must be copied natively, without deserializing clipboard objects")
	}
}

// Rust #65362 only retries through Windows for clipboard failures; an encode or
// IO error stays authoritative.
func TestWSLClipboardImageFallbackGatesLikeRust(t *testing.T) {
	applies := []codextui.PasteImageErrorKind{
		codextui.PasteImageClipboardUnavailable,
		codextui.PasteImageNoImage,
		codextui.PasteImageImageReadFailed,
	}
	for _, kind := range applies {
		if !wslClipboardImageFallbackApplies(codextui.PasteImageError{Kind: kind, Message: "x"}) {
			t.Fatalf("kind %v must reach the WSL fallback", kind)
		}
	}
	for _, kind := range []codextui.PasteImageErrorKind{codextui.PasteImageEncodeFailed, codextui.PasteImageIOError} {
		if wslClipboardImageFallbackApplies(codextui.PasteImageError{Kind: kind, Message: "x"}) {
			t.Fatalf("kind %v must stay authoritative", kind)
		}
	}
	if wslClipboardImageFallbackApplies(errors.New("plain")) {
		t.Fatal("a non-paste error must not reach the WSL fallback")
	}
}
