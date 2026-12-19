package tui

import (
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
