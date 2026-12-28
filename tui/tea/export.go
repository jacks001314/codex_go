package tea

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	bottompane "codex_go/tui/bottom_pane"
	chatwidget "codex_go/tui/chatwidget"
)

// TranscriptExportFunc renders the active conversation as Markdown for /export
// (Rust transcript_export.rs). A nil hook leaves /export unavailable.
type TranscriptExportFunc func(threadID string) (string, error)

const transcriptExportFailedPrefix = "Export failed: "

// applyExportCommand implements Rust's /export dispatch (#70205): `/export
// <path>` writes directly, while a bare `/export` opens the destination picker
// with loaded-only wording when a turn is running.
func (m *Model) applyExportCommand(args string) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	loadedOnly := m.isUserTurnPendingOrRunning()
	if destination := strings.TrimSpace(args); destination != "" {
		return m.runTranscriptExport(destination, loadedOnly)
	}
	m.openSelectionViewModal(ModalKindGeneric, chatwidget.NewTranscriptExportViewWithLoadedOnly(loadedOnly))
	if m.modal != nil && m.modal.id == chatwidget.TranscriptExportPickerViewID {
		m.modal.transcriptExportLoadedOnly = loadedOnly
	}
	return nil
}

// applyTranscriptExportModalOption runs the destination chosen in the /export
// picker using the current turn state. Modal responses use the captured flag
// from when the picker opened so a turn ending in between stays loaded-only.
func (m *Model) applyTranscriptExportModalOption(optionID string) bubbletea.Cmd {
	return m.applyTranscriptExportModalOptionWithLoadedOnly(optionID, m.isUserTurnPendingOrRunning())
}

func (m *Model) applyTranscriptExportModalOptionWithLoadedOnly(optionID string, loadedOnly bool) bubbletea.Cmd {
	switch strings.TrimSpace(optionID) {
	case chatwidget.TranscriptExportOptionClipboard:
		return m.runTranscriptExport("", loadedOnly)
	case chatwidget.TranscriptExportOptionFile:
		m.openTranscriptExportFilePrompt(loadedOnly)
		return nil
	default:
		return nil
	}
}

// openTranscriptExportFilePrompt asks for the export filename, defaulting to
// codex-session-<thread>.md (Rust show_transcript_export_file_prompt).
func (m *Model) openTranscriptExportFilePrompt(loadedOnly bool) {
	if m == nil {
		return
	}
	filename := "codex-session.md"
	if threadID := strings.TrimSpace(m.currentThreadID()); threadID != "" {
		filename = "codex-session-" + threadID + ".md"
	}
	prompt := bottompane.NewCustomPromptView("Save conversation", "Type a filename and press Enter", filename, "")
	prompt.SetVimEnabled(m.vimMode)
	m.replaceModal(&modalState{
		id:           chatwidget.TranscriptExportPickerViewID + "-file",
		kind:         ModalKindGeneric,
		customPrompt: prompt,
		customPromptSubmit: func(name string) bubbletea.Cmd {
			return m.runTranscriptExport(name, loadedOnly)
		},
	})
	m.notice = ""
}

// runTranscriptExport renders the transcript and delivers it to the clipboard
// (empty destination) or a new file (Rust export_transcript). A loaded-only
// export is captured from the current transcript without fetching older pages.
func (m *Model) runTranscriptExport(destination string, loadedOnly bool) bubbletea.Cmd {
	if m == nil {
		return nil
	}
	if !loadedOnly && m.isUserTurnPendingOrRunning() {
		m.reportTranscriptExportError(errors.New("A turn started. Wait for it to finish to export the full conversation."))
		return nil
	}
	var markdown string
	var err error
	if loadedOnly {
		markdown, err = m.loadedTranscriptMarkdown()
	} else {
		if m.onExportTranscript == nil {
			m.reportTranscriptExportError(errors.New("export is unavailable"))
			return nil
		}
		markdown, err = m.onExportTranscript(m.currentThreadID())
	}
	if err != nil {
		m.reportTranscriptExportError(err)
		return nil
	}
	if strings.TrimSpace(destination) == "" {
		if m.clipboardWrite == nil {
			m.reportTranscriptExportError(errors.New("clipboard is unavailable"))
			return nil
		}
		if err := m.clipboardWrite(markdown); err != nil {
			m.reportTranscriptExportError(err)
			return nil
		}
		if loadedOnly && m.isUserTurnPendingOrRunning() {
			// Rust #70205 routes the running-turn export through the selection
			// copy footer flash instead of inserting a history row mid-stream.
			m.notice = "Copied selection to clipboard"
			m.refreshTranscript()
			return nil
		}
		m.addInfoHistoryMessage("Copied conversation to clipboard")
		m.refreshTranscript()
		return nil
	}
	written, err := writeTranscriptFile(m.exportBaseDir(), destination, markdown)
	if err != nil {
		m.reportTranscriptExportError(err)
		return nil
	}
	label := "conversation"
	if loadedOnly {
		label = "loaded conversation"
	}
	if loadedOnly && m.isUserTurnPendingOrRunning() {
		m.notice = "Saved " + label + " to " + written
		m.refreshTranscript()
		return nil
	}
	m.addInfoHistoryMessage("Saved " + label + " to " + written)
	m.refreshTranscript()
	return nil
}

// transcriptExportFeedbackLine mirrors the footer feedback rows Rust's
// render_markdown_transcript skips so repeated loaded exports do not include
// their own save/copy notices.
func transcriptExportFeedbackLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	for _, prefix := range []string{
		"• Saved conversation to ",
		"• Saved loaded conversation to ",
		"• Copied conversation to clipboard",
		"■ Export failed: ",
		"■ Copy failed: ",
	} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return strings.TrimPrefix(trimmed, "• ") == "Try pasting. If the text isn’t there, use /export to save the chat."
}

// loadedTranscriptMarkdown renders the currently loaded messages as Markdown
// using the same User / Assistant / Plan / Reasoning / Activity sections as
// Rust's render_markdown_transcript (#70205). Streamed assistant Markdown is
// already present in State.Messages, so the snapshot includes live replies.
func (m *Model) loadedTranscriptMarkdown() (string, error) {
	if m == nil || m.State == nil {
		return "", errors.New("No active conversation to export.")
	}
	var builder strings.Builder
	builder.WriteString("# Codex conversation\n")
	for _, message := range m.State.Messages {
		if message.StartupTip {
			continue
		}
		heading := ""
		text := firstNonEmpty(message.RawText, message.Text)
		if strings.TrimSpace(text) == "" {
			text = message.Text
		}
		indent := false
		switch {
		case message.ProposedPlan:
			heading = "Plan"
		case message.TranscriptOnly:
			heading = "Reasoning"
		case message.Role == codextui.RoleUser:
			heading = "User"
		case message.Role == codextui.RoleAssistant:
			heading = "Assistant"
		case message.Role == codextui.RoleHistory:
			if message.Recap {
				continue
			}
			if strings.TrimSpace(text) == "" {
				continue
			}
			heading = "Activity"
			indent = true
		default:
			continue
		}
		if heading == "" || strings.TrimSpace(text) == "" {
			continue
		}
		lines := strings.Split(strings.TrimRight(text, "\r\n"), "\n")
		if heading == "Activity" {
			filtered := lines[:0]
			for _, line := range lines {
				if transcriptExportFeedbackLine(line) {
					continue
				}
				filtered = append(filtered, line)
			}
			lines = filtered
			if len(lines) == 0 || strings.TrimSpace(strings.Join(lines, "")) == "" {
				continue
			}
		}
		builder.WriteString("\n## ")
		builder.WriteString(heading)
		builder.WriteString("\n\n")
		for _, line := range lines {
			if indent {
				builder.WriteString("    ")
			}
			builder.WriteString(line)
			builder.WriteByte('\n')
		}
	}
	if builder.String() == "# Codex conversation\n" {
		return "", errors.New("No conversation content to export.")
	}
	return builder.String(), nil
}

func (m *Model) reportTranscriptExportError(err error) {
	if m == nil || err == nil {
		return
	}
	message := transcriptExportFailedPrefix + err.Error()
	m.notice = message
	if m.isUserTurnPendingOrRunning() {
		// Rust add_command_feedback avoids committing a history cell into the
		// active stream; Go keeps the error in the footer notice while running.
		m.refreshTranscript()
		return
	}
	m.addErrorHistoryMessage(message)
	m.refreshTranscript()
}

// exportBaseDir resolves a relative export path against the session cwd, like
// Rust's export_transcript cwd choice.
func (m *Model) exportBaseDir() string {
	if m == nil {
		return ""
	}
	if cwd := strings.TrimSpace(m.sessionCWD); cwd != "" {
		return cwd
	}
	if m.State != nil {
		return strings.TrimSpace(m.State.CWD)
	}
	return ""
}

// writeTranscriptFile mirrors Rust write_transcript: `~` expands to the home
// directory, relative paths resolve against the session cwd, and the destination
// is created exclusively so an existing conversation is never clobbered.
func writeTranscriptFile(baseDir string, requested string, markdown string) (string, error) {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return "", errors.New("a filename is required")
	}
	path := requested
	if strings.HasPrefix(path, "~") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", errors.New("could not determine the home directory")
		}
		rest := strings.TrimPrefix(path, "~")
		rest = strings.TrimPrefix(rest, string(filepath.Separator))
		rest = strings.TrimPrefix(rest, "/")
		path = filepath.Join(home, rest)
	} else if !filepath.IsAbs(path) {
		path = filepath.Join(baseDir, path)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("could not create %s: %w", path, err)
	}
	if _, err := file.WriteString(markdown); err != nil {
		_ = file.Close()
		return "", fmt.Errorf("could not write %s: %w", path, err)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("could not write %s: %w", path, err)
	}
	return path, nil
}
