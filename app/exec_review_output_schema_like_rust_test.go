package app

import (
	"context"
	"strings"
	"testing"

	"codex_go/cli"
)

// rejectExecReviewOutputSchemaMessage is the exact anyhow message Rust #65650
// bails with in exec::run_main.
const rejectExecReviewOutputSchemaMessage = "--output-schema is not supported with `codex exec review`. Use `codex exec --output-schema` with a review prompt instead."

// TestExecReviewRejectsOutputSchemaLikeRust mirrors the Rust regression in
// exec/tests/suite/output_schema.rs: the global --output-schema flag is
// rejected with `codex exec review` whether it appears before or after the
// subcommand, before any cloud, remote or local transport work starts.
func TestExecReviewRejectsOutputSchemaLikeRust(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{
			name: "after review",
			args: []string{"exec", "review", "--commit", "HEAD", "--output-schema", "missing.json"},
		},
		{
			name: "before review",
			args: []string{"exec", "--output-schema", "missing.json", "review", "--commit", "HEAD"},
		},
		{
			name: "before cloud transport",
			args: []string{"exec", "review", "--cloud", "--commit", "HEAD", "--output-schema", "missing.json"},
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			err := Run(context.Background(), testCase.args, strings.NewReader(""), &stdout, &stderr)
			if err == nil {
				t.Fatalf("Run(%v) succeeded, want the --output-schema rejection", testCase.args)
			}
			if err.Error() != rejectExecReviewOutputSchemaMessage {
				t.Fatalf("error = %q, want %q", err.Error(), rejectExecReviewOutputSchemaMessage)
			}
			if stdout.String() != "" {
				t.Fatalf("stdout = %q, want no output before the rejection", stdout.String())
			}
		})
	}
}

// TestExecReviewOutputSchemaHelpWinsLikeRust: clap answers --help during
// parsing, so the documented restriction is printed instead of the runtime
// rejection.
func TestExecReviewOutputSchemaHelpWinsLikeRust(t *testing.T) {
	var stdout, stderr strings.Builder
	err := Run(context.Background(), []string{"exec", "review", "--output-schema", "missing.json", "--help"}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("exec review --output-schema missing.json --help error = %v, want help output", err)
	}
	for _, want := range []string{
		"      --output-schema <FILE>",
		"          Path to a JSON Schema file describing the model's final response shape. Not supported with",
		"          review.",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("review help missing %q", want)
		}
	}
}

// TestExecNonReviewOutputSchemaStillAllowedLikeRust keeps the guard scoped to
// the review subcommand: resume still parses the flag for its own run.
func TestExecNonReviewOutputSchemaStillAllowedLikeRust(t *testing.T) {
	if err := rejectExecReviewOutputSchema(nil); err != nil {
		t.Fatalf("nil parsed error = %v", err)
	}
	parsed := &cli.Parsed{Command: cli.CommandExec, Exec: cli.ExecOptions{OutputSchema: "missing.json"}}
	if err := rejectExecReviewOutputSchema(parsed); err != nil {
		t.Fatalf("plain exec error = %v", err)
	}
	parsed.Exec.Subcommand = "resume"
	if err := rejectExecReviewOutputSchema(parsed); err != nil {
		t.Fatalf("exec resume error = %v", err)
	}
}
