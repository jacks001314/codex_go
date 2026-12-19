package tui

import (
	"strings"
	"testing"

	"codex_go/shell"
)

func fileLinkTestEnv(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func TestTerminalFileLinkHostMatchesRustFileKinds(t *testing.T) {
	pane := FileLinkHost{Pane: true}
	named := FileLinkHost{Named: "build-host"}
	host := func() (string, error) { return "build-host", nil }
	cases := []struct {
		name     string
		terminal *shell.TerminalInfo
		env      map[string]string
		goos     string
		want     *FileLinkHost
	}{
		{"tmux unix becomes named", &shell.TerminalInfo{Name: shell.TerminalIterm2, Multiplexer: &shell.Multiplexer{Name: shell.MultiplexerTmux}}, map[string]string{"TMUX": "session"}, "linux", &named},
		{"mosh suppresses links", &shell.TerminalInfo{Name: shell.TerminalIterm2}, map[string]string{"MOSH_IP": "192.0.2.1"}, "linux", nil},
		{"direct unix uses pane", &shell.TerminalInfo{Name: shell.TerminalIterm2}, nil, "linux", &named},
		{"direct windows uses pane", &shell.TerminalInfo{Name: shell.TerminalIterm2}, nil, "windows", &pane},
		{"ssh uses named host", &shell.TerminalInfo{Name: shell.TerminalIterm2}, map[string]string{"SSH_TTY": "pts"}, "linux", &named},
		{"wsl suppresses links", &shell.TerminalInfo{Name: shell.TerminalIterm2}, map[string]string{"WSL_INTEROP": "socket"}, "windows", nil},
		{"remote containers suppresses links", &shell.TerminalInfo{Name: shell.TerminalIterm2}, map[string]string{"REMOTE_CONTAINERS": "true"}, "linux", nil},
		{"dumb terminal suppresses links", &shell.TerminalInfo{Name: shell.TerminalDumb}, nil, "linux", nil},
		{"rex without block suppresses links", &shell.TerminalInfo{Name: shell.TerminalRex}, nil, "linux", nil},
		{"rex direct uses pane", &shell.TerminalInfo{Name: shell.TerminalRex}, map[string]string{"TERM_PROGRAM": "rex", "REX_BLOCK": "1"}, "linux", &pane},
	}
	for _, tc := range cases {
		got, ok := fileLinkHostFor(tc.terminal, fileLinkTestEnv(tc.env), true, tc.goos, host)
		if ok != (tc.want != nil) || (ok && *tc.want != got) {
			t.Fatalf("%s: got (%+v,%v), want %+v", tc.name, got, ok, tc.want)
		}
	}
}

func TestTerminalFileLinkURLMatchesRustAndDoesNotReadFiles(t *testing.T) {
	cwd := "/workspace"
	host := FileLinkHost{Pane: true}
	cases := []struct {
		destination string
		want        string
	}{
		{"./guide.html", "file:///workspace/guide.html"},
		{"../Draft #1.html", "file:///Draft%20%231.html"},
		{"/workspace/lib.rs", "file:///workspace/lib.rs"},
		{"./report%20one.pdf", "file:///workspace/report%20one.pdf"},
	}
	for _, tc := range cases {
		got, ok := FileLinkURL(cwd, tc.destination, host)
		if !ok || got != tc.want {
			t.Fatalf("FileLinkURL(%q) = %q, %v; want %q", tc.destination, got, ok, tc.want)
		}
	}
	if _, ok := FileLinkURL(cwd, "./a\x00b", host); ok {
		t.Fatal("NUL path must be rejected")
	}
}

func fileLinkTestStringPtr(value string) *string { return &value }

func TestTerminalFileLinkHostMatchesRustFallbackMatrix(t *testing.T) {
	pane := FileLinkHost{Pane: true}
	named := FileLinkHost{Named: "build-host"}
	host := func() (string, error) { return "build-host", nil }
	ghosttyOld := &shell.TerminalInfo{Name: shell.TerminalGhostty, Version: fileLinkTestStringPtr("1.3.1")}
	ghosttyRC := &shell.TerminalInfo{Name: shell.TerminalGhostty, Version: fileLinkTestStringPtr("1.4.0-rc.1")}
	ghosttySafe := &shell.TerminalInfo{Name: shell.TerminalGhostty, Version: fileLinkTestStringPtr("1.4.0")}
	ghosttyBuild := &shell.TerminalInfo{Name: shell.TerminalGhostty, Version: fileLinkTestStringPtr("1.4.0+build")}
	cases := []struct {
		name     string
		terminal *shell.TerminalInfo
		env      map[string]string
		goos     string
		want     *FileLinkHost
	}{
		{"tmux unix remains named", &shell.TerminalInfo{Name: shell.TerminalIterm2, Multiplexer: &shell.Multiplexer{Name: shell.MultiplexerTmux}}, map[string]string{"TMUX": "x"}, "linux", &named},
		{"attach session remains named", &shell.TerminalInfo{Name: shell.TerminalIterm2}, map[string]string{"HERDR_ENV": "1"}, "linux", &named},
		{"zellij remains named", &shell.TerminalInfo{Name: shell.TerminalIterm2}, map[string]string{"ZELLIJ": "1"}, "linux", &named},
		{"screen term remains named", &shell.TerminalInfo{Name: shell.TerminalIterm2}, map[string]string{"TERM": "screen-256color"}, "linux", &named},
		{"ssh client remains named", &shell.TerminalInfo{Name: shell.TerminalIterm2}, map[string]string{"SSH_CLIENT": "client"}, "linux", &named},
		{"ssh tty remains named", &shell.TerminalInfo{Name: shell.TerminalIterm2}, map[string]string{"SSH_TTY": "pts"}, "linux", &named},
		{"ssh connection remains named", &shell.TerminalInfo{Name: shell.TerminalIterm2}, map[string]string{"SSH_CONNECTION": "conn"}, "linux", &named},
		{"mosh suppresses links", &shell.TerminalInfo{Name: shell.TerminalIterm2}, map[string]string{"MOSH_IP": "x"}, "linux", nil},
		{"wezterm mac fallback", &shell.TerminalInfo{Name: shell.TerminalWezTerm}, map[string]string{"TERM_PROGRAM": "WezTerm"}, "darwin", nil},
		{"wezterm linux remains named", &shell.TerminalInfo{Name: shell.TerminalWezTerm}, map[string]string{"TERM_PROGRAM": "WezTerm"}, "linux", &named},
		{"unknown wezterm env mac fallback", &shell.TerminalInfo{Name: shell.TerminalUnknown}, map[string]string{"WEZTERM_PANE": "1"}, "darwin", nil},
		{"ghostty old mac fallback", ghosttyOld, map[string]string{"TERM_PROGRAM": "ghostty", "TERM_PROGRAM_VERSION": "1.3.1"}, "darwin", nil},
		{"ghostty rc mac fallback", ghosttyRC, map[string]string{"TERM_PROGRAM": "ghostty", "TERM_PROGRAM_VERSION": "1.4.0-rc.1"}, "darwin", nil},
		{"ghostty safe mac named", ghosttySafe, map[string]string{"TERM_PROGRAM": "ghostty", "TERM_PROGRAM_VERSION": "1.4.0"}, "darwin", &named},
		{"ghostty safe build mac named", ghosttyBuild, map[string]string{"TERM_PROGRAM": "ghostty", "TERM_PROGRAM_VERSION": "1.4.0+build"}, "darwin", &named},
		{"ghostty ssh fallback", ghosttyOld, map[string]string{"TERM_PROGRAM": "ghostty", "TERM_PROGRAM_VERSION": "1.3.1", "SSH_TTY": "pts"}, "linux", nil},
		{"ghostty ssh safe named", ghosttySafe, map[string]string{"TERM_PROGRAM": "ghostty", "TERM_PROGRAM_VERSION": "1.4.0", "SSH_TTY": "pts"}, "linux", &named},
		{"wsl suppresses", &shell.TerminalInfo{Name: shell.TerminalIterm2}, map[string]string{"WSL_INTEROP": "x"}, "linux", nil},
		{"vscode container suppresses", &shell.TerminalInfo{Name: shell.TerminalVSCode}, map[string]string{"REMOTE_CONTAINERS": "true"}, "linux", nil},
		{"rex missing block suppresses", &shell.TerminalInfo{Name: shell.TerminalRex}, map[string]string{"REX_SERVER": "x"}, "linux", nil},
		{"rex empty block suppresses", &shell.TerminalInfo{Name: shell.TerminalRex}, map[string]string{"REX_BLOCK": ""}, "linux", nil},
		{"rex block direct pane", &shell.TerminalInfo{Name: shell.TerminalRex}, map[string]string{"REX_BLOCK": "b"}, "linux", &pane},
		{"windows direct pane", &shell.TerminalInfo{Name: shell.TerminalIterm2}, nil, "windows", &pane},
	}
	for _, tc := range cases {
		got, ok := fileLinkHostFor(tc.terminal, fileLinkTestEnv(tc.env), true, tc.goos, host)
		if ok != (tc.want != nil) || (ok && *tc.want != got) {
			t.Fatalf("%s: got (%+v,%v), want %+v", tc.name, got, ok, tc.want)
		}
	}
}

func TestTerminalFileLinksRejectRevealAndOversizedURLsLikeRust(t *testing.T) {
	host := FileLinkHost{Named: "build-host"}
	for _, path := range []string{"/workspace/build.zip", "/workspace/installer.msi", "/workspace/tool.tar.xz"} {
		if !IsTerminalRevealFileLink(path) {
			t.Fatalf("%q was not classified as reveal", path)
		}
	}
	for _, path := range []string{"/workspace/report.html", "/workspace/report.pdf", "/workspace/main.go"} {
		if IsTerminalRevealFileLink(path) {
			t.Fatalf("%q was unexpectedly classified as reveal", path)
		}
	}
	target := "/workspace/" + strings.Repeat("a", 9000) + ".pdf"
	if url, ok := FileLinkURL("/workspace", target, host); ok || url != "" {
		t.Fatalf("oversized URL = %q, %v; want rejected", url, ok)
	}
}
