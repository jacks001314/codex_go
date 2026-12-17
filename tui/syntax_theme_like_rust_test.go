package tui

import (
	"strings"
	"testing"
)

// TestBashHighlightSkipsLongTokensLikeRust pins Rust #68748: shell text with a
// token over 256 bytes is returned unchanged to avoid pathological grammar
// backtracking, while ordinary commands still receive ANSI highlighting.
func TestBashHighlightSkipsLongTokensLikeRust(t *testing.T) {
	token := strings.Repeat("eHh4", 128)
	script := "printf '%s' '" + token + "' | base64 -d | git apply --whitespace=nowarn\n\necho done\n"
	if got := HighlightBashANSI(script, "catppuccin-mocha"); got != script {
		t.Fatalf("long-token command was not returned unchanged")
	}

	ordinary := `echo "hello world" && ls -la | grep foo`
	highlighted := HighlightBashANSI(ordinary, "catppuccin-mocha")
	if highlighted == ordinary || !strings.Contains(highlighted, "hello world") {
		t.Fatalf("ordinary command did not receive syntax highlighting")
	}
}
