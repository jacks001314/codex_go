package applypatch

import (
	"errors"
	"strings"
)

// applyPatchCommandNames are the executable names exec intercepts (Rust
// `APPLY_PATCH_COMMANDS`).
var applyPatchCommandNames = []string{"apply_patch", "applypatch"}

// InterceptsCommand reports whether exec intercepts argv as an apply_patch
// invocation, without reading any patch target files (Rust #57573
// `MaybeApplyPatch::intercepts_command`). The recognized forms are the explicit
// two-argument invocation, a shell heredoc whose body is malformed or valid, and
// an implicitly passed raw patch body.
func InterceptsCommand(argv []string, cwd string) bool {
	if isImplicitPatchInvocation(argv, cwd) {
		return true
	}
	return isExplicitApplyPatchInvocation(argv, cwd)
}

// InterceptedCommand is one exec command that applies a patch directly instead
// of running the shell (Rust `MaybeApplyPatch::Body`). Workdir is the `cd`
// prefix of a shell script and stays unresolved, so the caller joins it with the
// command's own working directory.
type InterceptedCommand struct {
	Patch         string
	Workdir       string
	EnvironmentID string
}

// ParseInterceptedCommand returns the patch an exec command passes to
// apply_patch, mirroring the interception surface Rust builds on top of
// `maybe_parse_apply_patch` (#57573, #65077). intercepted is false when the
// command is not an apply_patch invocation. A non-nil error is the model-visible
// failure an interception must report instead of running the shell.
func ParseInterceptedCommand(argv []string, cwd string) (*InterceptedCommand, bool, error) {
	if isImplicitPatchInvocation(argv, cwd) {
		return nil, false, errors.New(implicitInvocationMessage)
	}
	if len(argv) == 2 && isApplyPatchCommandName(argv[0]) {
		return parseInterceptedPatchBody(argv[1], "")
	}
	script, ok := parseApplyPatchShellScript(argv, cwd)
	if !ok {
		return nil, false, nil
	}
	heredocBody, workdir, status := extractApplyPatchHeredocBody(script)
	switch status {
	case heredocUnsupported:
		// Rust #66440: an apply_patch whose inline `cd` cannot be read as a
		// literal path is rejected instead of falling back to shell execution.
		return nil, false, errors.New(unsupportedInvocationMessage)
	case heredocNotApplyPatch:
		return nil, false, nil
	}
	return parseInterceptedPatchBody(heredocBody, workdir)
}

// unsupportedInvocationMessage is Rust's MaybeApplyPatch rejection text.
const unsupportedInvocationMessage = "Unsupported apply_patch invocation."

func parseInterceptedPatchBody(body string, workdir string) (*InterceptedCommand, bool, error) {
	action, err := Parse(body)
	if err != nil {
		return nil, false, err
	}
	return &InterceptedCommand{Patch: body, Workdir: workdir, EnvironmentID: action.EnvironmentID}, true, nil
}

// implicitInvocationMessage is Rust's ApplyPatchError::ImplicitInvocation text.
const implicitInvocationMessage = `patch detected without explicit call to apply_patch. Rerun as ["apply_patch", "<patch>"]`

func isImplicitPatchInvocation(argv []string, cwd string) bool {
	var body string
	switch {
	case len(argv) == 1:
		body = argv[0]
	default:
		script, ok := parseApplyPatchShellScript(argv, cwd)
		if !ok {
			return false
		}
		body = script
	}
	_, err := Parse(body)
	return err == nil
}

func isExplicitApplyPatchInvocation(argv []string, cwd string) bool {
	// `apply_patch <body>`: even a malformed body is an intercepted invocation,
	// because exec owns the tool's error surface.
	if len(argv) == 2 && isApplyPatchCommandName(argv[0]) {
		return true
	}
	script, ok := parseApplyPatchShellScript(argv, cwd)
	if !ok {
		return false
	}
	_, _, status := extractApplyPatchHeredocBody(script)
	return status != heredocNotApplyPatch
}

func isApplyPatchCommandName(name string) bool {
	for _, candidate := range applyPatchCommandNames {
		if name == candidate {
			return true
		}
	}
	return false
}

type applyPatchShellKind int

const (
	applyPatchShellNone applyPatchShellKind = iota
	applyPatchShellUnix
	applyPatchShellPowerShell
	applyPatchShellCmd
)

// parseApplyPatchShellScript unwraps the shell forms Rust's `parse_shell_script`
// accepts: `bash|zsh|sh -c|-lc <script>`, `pwsh|powershell [-NoProfile]
// -Command <script>`, and `cmd /c <script>`.
func parseApplyPatchShellScript(argv []string, _ string) (string, bool) {
	switch len(argv) {
	case 3:
		if classifyApplyPatchShell(argv[0], argv[1]) == applyPatchShellNone {
			return "", false
		}
		return argv[2], true
	case 4:
		if !shellSupportsNoProfileFlag(argv[0]) || !strings.EqualFold(argv[1], "-noprofile") {
			return "", false
		}
		if classifyApplyPatchShell(argv[0], argv[2]) == applyPatchShellNone {
			return "", false
		}
		return argv[3], true
	default:
		return "", false
	}
}

func classifyApplyPatchShell(shell string, flag string) applyPatchShellKind {
	switch name := shellBasename(shell); {
	case (name == "bash" || name == "zsh" || name == "sh") && (flag == "-lc" || flag == "-c"):
		return applyPatchShellUnix
	case (name == "pwsh" || name == "powershell") && strings.EqualFold(flag, "-command"):
		return applyPatchShellPowerShell
	case name == "cmd" && strings.EqualFold(flag, "/c"):
		return applyPatchShellCmd
	default:
		return applyPatchShellNone
	}
}

func shellSupportsNoProfileFlag(shell string) bool {
	name := shellBasename(shell)
	return name == "pwsh" || name == "powershell"
}

// shellBasename mirrors Rust `classify_shell_name`: the final path segment with
// a non-empty extension stem, lowercased.
func shellBasename(shell string) string {
	base := strings.TrimSpace(shell)
	if index := strings.LastIndexAny(base, `/\\`); index >= 0 {
		base = base[index+1:]
	}
	if dot := strings.LastIndex(base, "."); dot > 0 {
		base = base[:dot]
	}
	return strings.ToLower(base)
}

// extractApplyPatchHeredocBody recognizes the two conservative forms Rust's
// tree-sitter query matches:
//
//	apply_patch <<'EOF'\n...\nEOF
//	cd <path> && apply_patch <<'EOF'\n...\nEOF
//
// The heredoc must be the only top-level statement; trailing commands make the
// script ineligible.
func extractApplyPatchHeredocBody(script string) (string, string, heredocStatus) {
	rest := strings.TrimLeft(script, " \t\r\n")
	workdir := ""
	if hasShellWordPrefix(rest, "cd") {
		// Rust #66440: the inline `cd` must be a supported literal path. Anything
		// else (expansion, globbing, a leading dash, extra arguments, or a
		// missing `&&`) is an unsupported invocation rather than a command that
		// quietly runs through the shell.
		afterCD := strings.TrimLeft(rest[len("cd"):], " \t\r\n")
		if afterCD == "" || afterCD[0] == ';' || afterCD[0] == '|' || afterCD[0] == '&' {
			return "", "", heredocUnsupported
		}
		word, remaining, ok := shellWord(afterCD)
		rawWord := afterCD
		if ok {
			rawWord = afterCD[:len(afterCD)-len(remaining)]
		}
		if !ok || !literalShellCDPath(rawWord, word) {
			return "", "", heredocUnsupported
		}
		remaining = strings.TrimLeft(remaining, " \t")
		if !strings.HasPrefix(remaining, "&&") {
			return "", "", heredocUnsupported
		}
		workdir = word
		rest = strings.TrimLeft(remaining[len("&&"):], " \t")
		// A second `cd` before the patch cannot be validated statically
		// (Rust #66440 rejects a `cd` with a preceding sibling command).
		if hasShellWordPrefix(rest, "cd") {
			return "", "", heredocUnsupported
		}
	}
	command, remaining, ok := shellWord(rest)
	if !ok || !isApplyPatchCommandName(command) {
		return "", "", heredocNotApplyPatch
	}
	remaining = strings.TrimLeft(remaining, " \t")
	if !strings.HasPrefix(remaining, "<<") {
		return "", "", heredocNotApplyPatch
	}
	stripTabs := strings.HasPrefix(remaining, "<<-")
	remaining = strings.TrimPrefix(remaining, "<<")
	remaining = strings.TrimPrefix(remaining, "-")
	remaining = strings.TrimLeft(remaining, " \t")
	delimiter, remaining, ok := heredocDelimiter(remaining)
	if !ok || delimiter == "" {
		return "", "", heredocNotApplyPatch
	}
	if !strings.HasPrefix(remaining, "\n") {
		return "", "", heredocNotApplyPatch
	}
	lines := strings.Split(remaining[1:], "\n")
	body := make([]string, 0, len(lines))
	for index, line := range lines {
		candidate := strings.TrimSuffix(line, "\r")
		comparison := candidate
		if stripTabs {
			comparison = strings.TrimLeft(comparison, "\t")
		}
		if comparison == delimiter {
			if strings.TrimSpace(strings.Join(lines[index+1:], "\n")) != "" {
				return "", "", heredocNotApplyPatch
			}
			return strings.Join(body, "\n"), workdir, heredocOK
		}
		body = append(body, candidate)
	}
	return "", "", heredocNotApplyPatch
}

// heredocStatus mirrors Rust's `ExtractHeredocError` split: a command that is
// simply not an apply_patch invocation is ignored, while an apply_patch whose
// inline `cd` cannot be read literally is a rejected invocation (Rust #66440).
type heredocStatus int

const (
	heredocNotApplyPatch heredocStatus = iota
	heredocOK
	heredocUnsupported
)

// literalShellCDPath reports whether a `cd` target can be used without shell
// expansion (Rust #66440 `parse_literal_shell_word`): no leading dash or tilde, no
// expansion or globbing characters, and no embedded line breaks.
func literalShellCDPath(raw, word string) bool {
	if word == "" || strings.ContainsAny(word, "\t\n\r") {
		return false
	}
	// A single-quoted word is literal by construction.
	if strings.HasPrefix(raw, "'") {
		return true
	}
	// Double quotes keep most punctuation literal but still expand `$` and
	// backticks, so `cd "src$"` stays supported while `cd "packages/$PKG"` does not.
	if strings.HasPrefix(raw, `"`) {
		if strings.ContainsRune(word, '`') {
			return false
		}
		for index := 0; index < len(word); index++ {
			if word[index] != '$' || index+1 >= len(word) {
				continue
			}
			next := word[index+1]
			switch {
			case next == '$', next == '{', next == '(':
				return false
			case next == '_',
				next >= 'a' && next <= 'z',
				next >= 'A' && next <= 'Z',
				next >= '0' && next <= '9':
				return false
			}
		}
		return true
	}
	if strings.HasPrefix(word, "-") || strings.HasPrefix(word, "~") {
		return false
	}
	return !strings.ContainsAny(word, "$`%!*?[]")
}

func hasShellWordPrefix(input string, word string) bool {
	if !strings.HasPrefix(input, word) {
		return false
	}
	if len(input) == len(word) {
		return true
	}
	switch input[len(word)] {
	case ' ', '\t', '\r', '\n':
		return true
	default:
		return false
	}
}

// shellWord reads one unquoted or quoted shell word and returns it with the
// remainder of the input.
func shellWord(input string) (string, string, bool) {
	if input == "" {
		return "", "", false
	}
	switch input[0] {
	case '\'':
		if end := strings.IndexByte(input[1:], '\''); end >= 0 {
			return input[1 : 1+end], input[1+end+1:], true
		}
		return "", "", false
	case '"':
		if end := strings.IndexByte(input[1:], '"'); end >= 0 {
			return input[1 : 1+end], input[1+end+1:], true
		}
		return "", "", false
	}
	end := strings.IndexAny(input, " \t\r\n;&|<>")
	if end < 0 {
		return input, "", true
	}
	if end == 0 {
		return "", "", false
	}
	return input[:end], input[end:], true
}

// heredocDelimiter reads the delimiter word, accepting the quoted forms bash
// allows (`'EOF'`, `"EOF"`) and backslash escaping.
func heredocDelimiter(input string) (string, string, bool) {
	word, remaining, ok := shellWord(input)
	if !ok {
		return "", "", false
	}
	word = strings.TrimPrefix(word, `\`)
	return word, remaining, true
}
