package cli

import (
	"strings"
	"testing"
)

func TestGenerateCompletionBash(t *testing.T) {
	script, err := GenerateCompletion("bash", "codex")
	if err != nil {
		t.Fatalf("GenerateCompletion returned error: %v", err)
	}
	if !strings.Contains(script, "complete -F") || !strings.Contains(script, "--bearer-token-env-var") || !strings.Contains(script, "generate-json-schema") {
		t.Fatalf("bash completion = %q", script)
	}
}

func TestGenerateCompletionRejectsUnknownShell(t *testing.T) {
	_, err := GenerateCompletion("tcsh", "codex")
	if err == nil {
		t.Fatal("GenerateCompletion returned nil error, want failure")
	}
}

func TestCompletionSpecMatchesRustVisibleSurface(t *testing.T) {
	words := flattenedCompletionWords(codexCompletionSpec())
	for _, want := range []string{
		"exec", "e", "review", "mcp", "plugin", "app-server", "remote-control",
		"completion", "update", "doctor", "sandbox", "resume",
		"archive", "delete", "unarchive", "fork", "exec-server",
		"features", "generate-json-schema", "enable-remote-control",
		"--ws-shared-secret-file", "--sandbox-state-readable-root", "--cyber-access-program",
	} {
		if !hasCompletionWord(words, want) {
			t.Fatalf("completion words missing %q in %#v", want, words)
		}
	}
	for _, hidden := range []string{
		"execpolicy",
		"responses-api-proxy",
		"stdio-to-uds",
		"generate-internal-json-schema",
		"pid-update-loop",
		"--history-mode",
		"--last-n",
		"--last-turn-id",
	} {
		if hasCompletionWord(words, hidden) {
			t.Fatalf("completion words include hidden Rust command %q in %#v", hidden, words)
		}
	}
}

func TestGenerateCompletionAllShellsIncludeNestedSurface(t *testing.T) {
	for _, shell := range []string{"bash", "zsh", "fish", "powershell", "elvish"} {
		t.Run(shell, func(t *testing.T) {
			script, err := GenerateCompletion(shell, "codex")
			if err != nil {
				t.Fatalf("GenerateCompletion returned error: %v", err)
			}
			// Flag spellings differ per shell (fish writes `-l oauth-client-id`),
			// so the assertions stick to names every generator emits verbatim.
			for _, want := range []string{"exec-server", "mcp", "add", "oauth-client-id", "marketplace", "daemon", "bootstrap", "remote-control", "migrate-nfs-db"} {
				if !strings.Contains(script, want) {
					t.Fatalf("%s completion missing %q", shell, want)
				}
			}
			// clap_complete emits every subcommand, hidden ones included, so the
			// reference scripts must mention them too.
			for _, hidden := range []string{"execpolicy", "responses-api-proxy", "stdio-to-uds"} {
				if !strings.Contains(script, hidden) {
					t.Fatalf("%s completion missing hidden command %q", shell, hidden)
				}
			}
		})
	}
}

// TestCompletionScriptsOmitRetiredCommandsLikeRust pins #65173: the embedded
// clap_complete artefacts no longer offer apply, a, cloud or cloud-tasks.
func TestCompletionScriptsOmitRetiredCommandsLikeRust(t *testing.T) {
	retired := map[string][]string{
		"bash": {
			"codex,a)", "codex,apply)", "codex,cloud)", "cmd=\"codex__apply\"",
			"codex__apply)", "codex__cloud)",
		},
		"zsh": {
			"(apply)", "(cloud)", "_codex__apply_commands", "_codex__cloud_commands",
			"'apply:", "'cloud:",
		},
		"fish": {
			`-a "apply"`, `-a "cloud"`, "__fish_codex_using_subcommand apply",
			"__fish_codex_using_subcommand cloud",
		},
		"powershell": {
			"'codex;apply'", "'codex;cloud'", "new('apply', 'apply'", "new('cloud', 'cloud'",
		},
		"elvish": {
			"&'codex;apply'", "&'codex;cloud'", "cand apply ", "cand cloud ",
		},
	}
	for shell, needles := range retired {
		script, err := GenerateCompletion(shell, "codex")
		if err != nil {
			t.Fatalf("GenerateCompletion(%s) error = %v", shell, err)
		}
		for _, needle := range needles {
			if strings.Contains(script, needle) {
				t.Fatalf("%s completion still offers retired command fragment %q", shell, needle)
			}
		}
	}
}

func hasCompletionWord(words []string, want string) bool {
	for _, word := range words {
		if word == want {
			return true
		}
	}
	return false
}

// TestGenerateCompletionServesReferenceScript pins the embedded clap_complete
// artefacts: every supported shell is served verbatim from completiondata, with
// the wrapper, the full command tree and the final `complete` registration that
// codex-cli 0.166.0 emits.
func TestGenerateCompletionServesReferenceScript(t *testing.T) {
	for _, shell := range completionShellValues {
		script, ok := completionScript(shell, "codex")
		if !ok {
			t.Fatalf("%s: no embedded script", shell)
		}
		if generated, err := GenerateCompletion(shell, "codex"); err != nil || generated != script {
			t.Fatalf("%s: GenerateCompletion error = %v, served embedded script = %v", shell, err, generated == script)
		}
		if !strings.Contains(script, "codex") || !strings.Contains(script, "migrate-nfs-db") || !strings.Contains(script, "execpolicy") {
			t.Fatalf("%s: script missing the full command surface", shell)
		}
		if strings.HasSuffix(script, "\r\n") || strings.Contains(script, "\r\n") {
			t.Fatalf("%s: script is not LF-terminated", shell)
		}
	}
	if _, ok := completionScript("tcsh", "codex"); ok {
		t.Fatalf("tcsh must not have an embedded script")
	}
	if _, ok := completionScript("bash", "gcode"); ok {
		t.Fatalf("custom binary names must fall back to the generated scripts")
	}
	custom, err := GenerateCompletion("bash", "gcode")
	if err != nil {
		t.Fatalf("GenerateCompletion(gcode) error = %v", err)
	}
	if !strings.Contains(custom, "_gcode") {
		t.Fatalf("custom-name completion does not mention gcode")
	}
}

func TestExecOutputSchemaCompletionDocumentsReviewRestrictionLikeRust(t *testing.T) {
	const restriction = "Not supported with review"
	for _, shell := range []string{"elvish", "fish", "powershell", "zsh"} {
		script, ok := completionScript(shell, "codex")
		if !ok {
			t.Fatalf("%s: no embedded script", shell)
		}
		got := 0
		for _, line := range strings.Split(script, "\n") {
			if strings.Contains(line, "output-schema") && strings.Contains(line, restriction) {
				got++
			}
		}
		if got != 8 {
			t.Fatalf("%s: output-schema restriction count = %d, want 8", shell, got)
		}
	}
}
