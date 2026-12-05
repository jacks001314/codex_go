package app

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

// TestRetiredCommandsAreRejectedLikeRust pins Rust #65173 end to end: the
// removed cloud/apply commands and their aliases fail as clap subcommand
// errors instead of starting an interactive session.
func TestRetiredCommandsAreRejectedLikeRust(t *testing.T) {
	for _, name := range []string{"cloud", "cloud-tasks", "apply", "a"} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := Run(context.Background(), []string{name}, strings.NewReader(""), &stdout, &stderr)
			var exitErr *ExitError
			if !errors.As(err, &exitErr) || exitErr.Code != 2 {
				t.Fatalf("Run(%s) error = %v, want exit status 2", name, err)
			}
			diagnostic := stderr.String()
			if !strings.Contains(diagnostic, "error: unrecognized subcommand '"+name+"'") ||
				!strings.Contains(diagnostic, "Usage: codex [OPTIONS] [PROMPT]") {
				t.Fatalf("Run(%s) stderr = %q", name, diagnostic)
			}
			if stdout.Len() != 0 {
				t.Fatalf("Run(%s) stdout = %q", name, stdout.String())
			}
		})
	}
}
