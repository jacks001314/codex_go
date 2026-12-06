package tea

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"unicode"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
)

var (
	errExternalEditorMissing = errors.New("neither VISUAL nor EDITOR is set")
	errExternalEditorEmpty   = errors.New("editor command is empty")
	errExternalEditorParse   = errors.New("failed to parse editor command")
)

func (m *Model) openExternalEditor() bubbletea.Cmd {
	if m == nil || m.editorActive {
		return nil
	}
	runner := m.onExternalEditor
	var cmd bubbletea.Cmd
	if runner == nil {
		cmd = m.defaultExternalEditor()
	} else {
		m.editorActive = true
		m.notice = ""
		seed := m.composerText()
		cmd = runner(seed)
	}
	if cmd == nil {
		m.editorActive = false
		m.notice = "Failed to open editor: editor command did not start"
		return nil
	}
	// Rust AlternateScreen::release_input restores the terminal's initial
	// alternate-scroll mode before an editor takes over the input modes
	// (#61697). applyExternalEditorFinished reapplies this TUI's mode.
	m.restoreAlternateScroll()
	// Rust #52725 clears the terminal program status before handing the
	// terminal to an external program. Bubble Tea sequences the clear write
	// before entering its Exec command, while the completion message is handled
	// after return where the normal update path re-emits the current status.
	// Rust #65221 releases the live color subscription before the editor owns the
	// terminal, so its reports cannot be read as this screen's input.
	return bubbletea.Sequence(m.livePaletteHandoffCmd(), m.clearTerminalProgramStatusCmd(), cmd)
}

// defaultExternalEditor resolves a protected editor directory (Rust #38830)
// and runs the configured editor against a buffer file inside it.
func (m *Model) defaultExternalEditor() bubbletea.Cmd {
	m.editorActive = true
	m.notice = ""
	seed := m.composerText()
	editorDir := ""
	if m.externalEditorDirectory != nil {
		dir, err := m.externalEditorDirectory(m.sessionCWD)
		if err != nil {
			m.editorActive = false
			return func() bubbletea.Msg {
				return ExternalEditorFinishedMsg{Err: fmt.Errorf("cannot open editor: %w", err)}
			}
		}
		if strings.TrimSpace(dir) != "" {
			editorDir = dir
		}
	}
	editor, err := resolveExternalEditorCommand()
	if err != nil {
		return func() bubbletea.Msg {
			return ExternalEditorFinishedMsg{Err: err}
		}
	}
	command := newExternalEditorCommand(seed, editor, editorDir)
	return bubbletea.Exec(command, func(err error) bubbletea.Msg {
		if err != nil {
			return ExternalEditorFinishedMsg{Err: err}
		}
		return ExternalEditorFinishedMsg{Text: command.EditedText()}
	})
}

func (m *Model) applyExternalEditorFinished(message ExternalEditorFinishedMsg) {
	if m == nil {
		return
	}
	m.editorActive = false
	m.configureAlternateScrollForSurface()
	if message.Err != nil {
		text := "Failed to open editor: " + message.Err.Error()
		if errors.Is(message.Err, errExternalEditorMissing) {
			text = "Cannot open external editor: set $VISUAL or $EDITOR before starting Codex."
		}
		m.notice = text
		m.State.AddMessage(codextui.RoleSystem, text)
		m.refreshTranscript()
		return
	}
	m.setComposerPrompt(strings.TrimRightFunc(message.Text, unicode.IsSpace))
	m.notice = ""
}

func resolveExternalEditorCommand() ([]string, error) {
	raw, ok := os.LookupEnv("VISUAL")
	if !ok {
		raw, ok = os.LookupEnv("EDITOR")
	}
	if !ok {
		return nil, errExternalEditorMissing
	}
	parts, err := splitEditorCommandLine(raw)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return nil, errExternalEditorEmpty
	}
	return parts, nil
}

func newExternalEditorCommand(seed string, editor []string, directory string) *externalEditorCommand {
	return &externalEditorCommand{
		seed:      seed,
		editor:    append([]string(nil), editor...),
		directory: directory,
	}
}

type externalEditorCommand struct {
	seed      string
	editor    []string
	directory string

	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer

	edited string
}

func (c *externalEditorCommand) SetStdin(reader io.Reader) {
	c.stdin = reader
}

func (c *externalEditorCommand) SetStdout(writer io.Writer) {
	c.stdout = writer
}

func (c *externalEditorCommand) SetStderr(writer io.Writer) {
	c.stderr = writer
}

func (c *externalEditorCommand) Run() error {
	if c == nil || len(c.editor) == 0 {
		return errExternalEditorEmpty
	}
	file, err := os.CreateTemp(c.directory, "codex-editor-*.md")
	if err != nil {
		return err
	}
	path := file.Name()
	if _, err := file.WriteString(c.seed); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	defer os.Remove(path)

	program := resolveExternalEditorProgram(c.editor[0])
	cmd := exec.Command(program, append(c.editor[1:], path)...)
	cmd.Stdin = c.stdin
	cmd.Stdout = c.stdout
	cmd.Stderr = c.stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	c.edited = string(data)
	return nil
}

func (c *externalEditorCommand) EditedText() string {
	if c == nil {
		return ""
	}
	return c.edited
}

func resolveExternalEditorProgram(program string) string {
	if runtime.GOOS != "windows" {
		return program
	}
	if resolved, err := exec.LookPath(program); err == nil {
		return resolved
	}
	return program
}

func splitEditorCommandLine(value string) ([]string, error) {
	var args []string
	var builder strings.Builder
	var quote rune
	escaped := false
	escapeBackslash := runtime.GOOS != "windows"
	argStarted := false

	isQuote := func(r rune) bool {
		if runtime.GOOS == "windows" {
			return r == '"'
		}
		return r == '\'' || r == '"'
	}

	flush := func() {
		if !argStarted {
			return
		}
		args = append(args, builder.String())
		builder.Reset()
		argStarted = false
	}

	for _, r := range value {
		if escaped {
			argStarted = true
			builder.WriteRune(r)
			escaped = false
			continue
		}
		if escapeBackslash && r == '\\' && quote != '\'' {
			argStarted = true
			escaped = true
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				argStarted = true
				builder.WriteRune(r)
			}
			continue
		}
		switch {
		case unicode.IsSpace(r):
			flush()
		case isQuote(r):
			argStarted = true
			quote = r
		default:
			argStarted = true
			builder.WriteRune(r)
		}
	}
	if escaped {
		argStarted = true
		builder.WriteRune('\\')
	}
	if quote != 0 && runtime.GOOS != "windows" {
		return nil, errExternalEditorParse
	}
	flush()
	if len(args) == 0 {
		return nil, errExternalEditorEmpty
	}
	return args, nil
}
