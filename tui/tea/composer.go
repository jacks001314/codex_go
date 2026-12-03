package tea

import (
	"strings"
	"time"

	"charm.land/bubbles/v2/textarea"
	"charm.land/lipgloss/v2"

	bottompane "codex_go/tui/bottom_pane"
)

// ComposerComponent manages the user input area: the textarea widget,
// slash/skill popups, input history, submission queue, paste handling,
// and file/image attachments.
type ComposerComponent struct {
	textarea        textarea.Model
	attachments     []bottompane.ComposerAttachment
	mentionBindings []string

	// Inline popups
	slashPopup slashCommandPopup
	skillPopup skillPopupState

	// Input history
	inputHistory       []string
	inputHistoryIndex  int
	inputHistoryDraft  string
	inputHistoryActive bool

	// Submission queue
	submitted      []string
	submitRequests []SubmitRequest
	queued         []queuedSubmission
	editorActive   bool

	// Paste burst handling
	pasteEnterUntil *time.Time
}

// SideComposerPlaceholder mirrors Rust's SIDE_PLACEHOLDER
// (chatwidget.rs): a side conversation asks for follow-ups instead of new
// work, so the composer advertises that while the side chat owns it.
const SideComposerPlaceholder = "Ask a follow-up question"

// activeComposerPlaceholder returns the placeholder the focused composer
// shows. Rust swaps the bottom pane's placeholder text on
// set_side_conversation_active and restores the normal one when the side
// conversation closes.
func (m *Model) activeComposerPlaceholder() string {
	if m == nil {
		return ""
	}
	if m.inSideConversation() {
		return SideComposerPlaceholder
	}
	return m.composerPlaceholder
}

// newComposerComponent initializes the composer sub-component.
func newComposerComponent(placeholder string) ComposerComponent {
	composer := textarea.New()
	composer.Prompt = "\u203a "
	if placeholder != "" {
		composer.Placeholder = placeholder
	} else {
		composer.Placeholder = "Ask Codex to do anything"
	}
	composer.ShowLineNumbers = false
	composer.CharLimit = 0
	applyComposerTextareaStyles(&composer)
	composer.SetHeight(1)
	composer.SetWidth(defaultWidth)
	composer.Focus()
	return ComposerComponent{textarea: composer}
}

// Textarea returns the underlying textarea for Bubble Tea Update delegation.
func (c *ComposerComponent) Textarea() *textarea.Model {
	if c == nil {
		return nil
	}
	return &c.textarea
}

// Value returns the current composer text.
func (c *ComposerComponent) Value() string {
	if c == nil {
		return ""
	}
	return strings.TrimSpace(c.textarea.Value())
}

// SubmittedPrompts returns all submitted prompts in order.
func (c *ComposerComponent) SubmittedPrompts() []string {
	if c == nil {
		return nil
	}
	out := make([]string, len(c.submitted))
	copy(out, c.submitted)
	return out
}

// SubmittedRequests returns all submitted request objects in order.
func (c *ComposerComponent) SubmittedRequests() []SubmitRequest {
	if c == nil {
		return nil
	}
	out := make([]SubmitRequest, len(c.submitRequests))
	copy(out, c.submitRequests)
	return out
}

// QueuedRequests returns the current submission queue.
func (c *ComposerComponent) QueuedRequests() []SubmitRequest {
	if c == nil || len(c.queued) == 0 {
		return nil
	}
	out := make([]SubmitRequest, len(c.queued))
	for i, q := range c.queued {
		out[i] = q.Request
	}
	return out
}

// Attachments returns the current file/image attachments.
func (c *ComposerComponent) Attachments() []bottompane.ComposerAttachment {
	if c == nil {
		return nil
	}
	return c.attachments
}

// ClearAttachments removes all pending attachments.
func (c *ComposerComponent) ClearAttachments() {
	if c != nil {
		c.attachments = nil
		c.mentionBindings = nil
	}
}

// IsEditorActive returns whether the external editor is open.
func (c *ComposerComponent) IsEditorActive() bool {
	if c == nil {
		return false
	}
	return c.editorActive
}

// SetEditorActive sets the external editor activity state.
func (c *ComposerComponent) SetEditorActive(active bool) {
	if c != nil {
		c.editorActive = active
	}
}

// SlashPopup returns the current slash command popup state.
func (c *ComposerComponent) SlashPopup() *slashCommandPopup {
	if c == nil {
		return nil
	}
	return &c.slashPopup
}

// SkillPopup returns the current skill popup state.
func (c *ComposerComponent) SkillPopup() *skillPopupState {
	if c == nil {
		return nil
	}
	return &c.skillPopup
}

// Reset resets the composer textarea value.
func (c *ComposerComponent) Reset() {
	if c != nil {
		c.textarea.Reset()
		c.textarea.Focus()
	}
}

// SetValue sets the composer text.
func (c *ComposerComponent) SetValue(value string) {
	if c != nil {
		c.textarea.SetValue(value)
	}
}

// applyComposerTextareaStyles drops Bubbles' cursor-line background and its
// reverse-video virtual cursor. Rust paints the composer draft on the shaded
// user-message block with no per-row highlight, and it lets the terminal draw
// a thin bar instead of coloring the whole character cell under the caret.
func composerPromptStyle() lipgloss.Style {
	return lipgloss.NewStyle().Transform(func(prompt string) string {
		icon, rest, found := strings.Cut(prompt, " ")
		if !found {
			return prompt
		}
		return "\x1b[1m" + icon + "\x1b[0m " + rest
	})
}

func applyComposerTextareaStyles(composer *textarea.Model) {
	if composer == nil {
		return
	}
	styles := composer.Styles()
	styles.Focused.CursorLine = lipgloss.NewStyle()
	styles.Blurred.CursorLine = lipgloss.NewStyle()
	styles.Focused.Prompt = composerPromptStyle()
	styles.Blurred.Prompt = composerPromptStyle()
	styles.Focused.Placeholder = lipgloss.NewStyle().Faint(true)
	styles.Blurred.Placeholder = lipgloss.NewStyle().Faint(true)
	composer.SetStyles(styles)
	composer.SetVirtualCursor(false)
}
