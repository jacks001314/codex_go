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
	paths    []string
	executed []string
}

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
			want := []string{"-NoProfile", "-Command", wslClipboardDumpScript}
			if !reflect.DeepEqual(args, want) {
				return nil, errors.New("unexpected arguments")
			}
			return []byte("C:\\Users\\me\\AppData\\Local\\Temp\\tmpAB12.png\r\n"), nil
		},
		WSLPathExists: func() bool { return true },
		RunWSLPath: func(_ context.Context, windowsPath string) ([]byte, error) {
			calls.paths = append(calls.paths, windowsPath)
			return []byte("/mnt/c/Users/me/AppData/Local/Temp/tmpAB12.png\n"), nil
		},
		DecodeFile: func(string) error { return nil },
	}
}

// Rust #65362: the Windows fallback resolves a trusted shell, dumps the
// clipboard image, and returns the distro path for it.
func TestPasteWSLClipboardImageMapsTrustedShellOutputLikeRust(t *testing.T) {
	var calls wslImageCalls
	pasted, ok := pasteWSLClipboardImage(context.Background(), wslImageOptions(&calls, true))
	if !ok {
		t.Fatal("pasteWSLClipboardImage() = false, want the mapped clipboard image")
	}
	if pasted != "/mnt/c/Users/me/AppData/Local/Temp/tmpAB12.png" {
		t.Fatalf("pasted = %q", pasted)
	}
	if !reflect.DeepEqual(calls.executed, []string{"/mnt/c/Windows/System32/WindowsPowerShell/v1.0/powershell.exe"}) {
		t.Fatalf("executed = %#v, want only the first trusted shell", calls.executed)
	}
	wantPaths := []string{"C:\\Users\\me\\AppData\\Local\\Temp\\tmpAB12.png"}
	if !reflect.DeepEqual(calls.paths, wantPaths) {
		t.Fatalf("mapped inputs = %#v, want %#v", calls.paths, wantPaths)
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
		return []byte("C:\\Temp\\clip.png"), nil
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

// Rust #65362 validates the mapped file before handing it over, and keeps
// searching when a candidate is not a decodable image.
func TestPasteWSLClipboardImageRequiresDecodableFileLikeRust(t *testing.T) {
	var calls wslImageCalls
	options := wslImageOptions(&calls, true)
	options.DecodeFile = func(path string) error { return errors.New("not an image") }
	if _, ok := pasteWSLClipboardImage(context.Background(), options); ok {
		t.Fatal("undecodable clipboard file was accepted")
	}
	if len(calls.executed) != 2 {
		t.Fatalf("executed = %#v, want both candidate shells tried", calls.executed)
	}
}

// Rust #65362 maps drive paths with /bin/wslpath when installed and only falls
// back to the default mount when it is absent.
func TestConvertWindowsPathToWSLLikeRust(t *testing.T) {
	mountinfo := []byte("173 22 0:28 / /mnt/c rw,relatime - 9p C:\\134 rw\n")
	cases := []struct {
		name       string
		input      string
		wslpath    bool
		wslpathOut string
		mountinfo  []byte
		want       string
		wantOK     bool
	}{
		{name: "wslpath", input: "C:\\Temp\\clip.png", wslpath: true, wslpathOut: "/mnt/c/Temp/clip.png\n", want: "/mnt/c/Temp/clip.png", wantOK: true},
		{name: "wslpath empty answer", input: "C:\\Temp\\clip.png", wslpath: true, wslpathOut: "\n"},
		{name: "wslpath relative answer", input: "C:\\Temp\\clip.png", wslpath: true, wslpathOut: "Temp/clip.png\n"},
		{name: "default mount", input: "C:\\Temp\\clip.png", mountinfo: mountinfo, want: "/mnt/c/Temp/clip.png", wantOK: true},
		{name: "default mount normalizes", input: "C:/Temp/./sub/../clip.png", mountinfo: mountinfo, want: "/mnt/c/Temp/clip.png", wantOK: true},
		{name: "default mount escape", input: "C:\\..\\clip.png", mountinfo: mountinfo},
		{name: "unc path", input: "\\\\server\\share\\clip.png", mountinfo: mountinfo},
		{name: "unmounted drive", input: "D:\\Temp\\clip.png", mountinfo: mountinfo},
		{name: "mount point is a plain directory", input: "C:\\Temp\\clip.png", mountinfo: []byte("173 22 0:28 / /mnt/c-old rw - 9p C:\\134 rw\n")},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			options := wslClipboardImageOptions{
				WSLPathExists: func() bool { return testCase.wslpath },
				RunWSLPath: func(_ context.Context, value string) ([]byte, error) {
					if value != testCase.input {
						return nil, errors.New("unexpected input")
					}
					return []byte(testCase.wslpathOut), nil
				},
				ReadMountInfo: func() ([]byte, error) { return testCase.mountinfo, nil },
			}
			got, ok := convertWindowsPathToWSL(context.Background(), testCase.input, options)
			if ok != testCase.wantOK || got != testCase.want {
				t.Fatalf("convertWindowsPathToWSL(%q) = %q, %v; want %q, %v", testCase.input, got, ok, testCase.want, testCase.wantOK)
			}
		})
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
