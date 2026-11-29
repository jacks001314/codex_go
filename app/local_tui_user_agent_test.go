package app

import (
	"runtime"
	"strings"
	"testing"

	"codex_go/doctor"
	"codex_go/shell"
)

func TestInteractiveTUIUserAgentUsesRustShape(t *testing.T) {
	userAgent := interactiveTUIUserAgent()
	if !strings.HasPrefix(userAgent, tuiClientName+"/") {
		t.Fatalf("User-Agent = %q, want codex-tui prefix", userAgent)
	}
	if !strings.Contains(userAgent, " "+shell.UserAgent()+" ") {
		t.Fatalf("User-Agent = %q, want terminal identity", userAgent)
	}
	if !strings.HasSuffix(userAgent, "("+tuiClientName+"; "+doctor.Version()+")") {
		t.Fatalf("User-Agent = %q, want TUI suffix", userAgent)
	}
	wantArch := runtime.GOARCH
	if wantArch == "amd64" {
		wantArch = "x86_64"
	} else if wantArch == "arm64" {
		wantArch = "aarch64"
	}
	if !strings.Contains(userAgent, "; "+wantArch+")") {
		t.Fatalf("User-Agent = %q, want architecture %q", userAgent, wantArch)
	}
}
