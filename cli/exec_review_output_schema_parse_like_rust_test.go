package cli

import (
	"strings"
	"testing"
)

// TestParseExecReviewOutputSchemaPositionsLikeRust pins the two argv shapes the
// Rust regression exercises. Both must reach the runtime guard with the schema
// path recorded, independently of where the global flag appears.
func TestParseExecReviewOutputSchemaPositionsLikeRust(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "after review", args: []string{"exec", "review", "--commit", "HEAD", "--output-schema", "missing.json"}},
		{name: "before review", args: []string{"exec", "--output-schema", "missing.json", "review", "--commit", "HEAD"}},
		{name: "equals form", args: []string{"exec", "review", "--commit", "HEAD", "--output-schema=missing.json"}},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			parsed, err := Parse(testCase.args)
			if err != nil {
				t.Fatalf("Parse(%v) error = %v", testCase.args, err)
			}
			if parsed.Command != CommandExec || parsed.Exec.Subcommand != "review" {
				t.Fatalf("command = %q subcommand = %q, want exec review", parsed.Command, parsed.Exec.Subcommand)
			}
			if parsed.Exec.OutputSchema != "missing.json" {
				t.Fatalf("OutputSchema = %q, want missing.json", parsed.Exec.OutputSchema)
			}
		})
	}
}

func TestParseExecOutputSchemaRejectsEmptyValueLikeClap(t *testing.T) {
	for _, args := range [][]string{
		{"exec", "review", "--output-schema", ""},
		{"exec", "--output-schema", "", "review"},
		{"exec", "review", "--output-schema="},
	} {
		if _, err := Parse(args); err == nil || !strings.Contains(err.Error(), "value is required") {
			t.Fatalf("Parse(%#v) error = %v, want value-required", args, err)
		}
	}
}

// TestExecHelpDocumentsOutputSchemaReviewRestrictionLikeRust freezes the clap
// doc-comment change: every exec help page advertises that --output-schema is
// not supported with review, wrapped exactly like clap renders the joined
// two-line comment (100 columns).
func TestExecHelpDocumentsOutputSchemaReviewRestrictionLikeRust(t *testing.T) {
	want := "      --output-schema <FILE>\n" +
		"          Path to a JSON Schema file describing the model's final response shape. Not supported with\n" +
		"          review."
	for _, kind := range []ExecHelpKind{ExecHelpExec, ExecHelpResume, ExecHelpFork, ExecHelpReview} {
		for _, short := range []bool{false, true} {
			text := ExecHelpText(kind, short)
			if !strings.Contains(text, want) {
				t.Fatalf("ExecHelpText(%q, short=%v) missing wrapped restriction block", kind, short)
			}
		}
	}
}
