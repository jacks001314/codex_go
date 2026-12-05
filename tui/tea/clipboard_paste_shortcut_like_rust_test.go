package tea

import (
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
)

type csiSequenceMsg string

func (m csiSequenceMsg) String() string { return string(m) }

func stubClipboardShortcut(t *testing.T, text string, readErr error) {
	t.Helper()
	previousText, previousImage := readClipboardTextForPaste, readClipboardImageForPaste
	readClipboardTextForPaste = func() (string, error) { return text, readErr }
	// The platform clipboard reader reports "no image" with the typed error, so
	// the Linux dispatch falls through to text exactly like Rust's
	// PasteImageError::NoImage arm.
	readClipboardImageForPaste = func() (string, error) {
		return "", codextui.PasteImageError{Kind: codextui.PasteImageNoImage, Message: "no image on the clipboard"}
	}
	t.Cleanup(func() {
		readClipboardTextForPaste, readClipboardImageForPaste = previousText, previousImage
	})
}

func clipboardShortcutModel(t *testing.T) *Model {
	t.Helper()
	return NewModel(codextui.NewState(nil), Options{Width: 100, Height: 30})
}

// Rust #53224: Ctrl+V falls back to clipboard text when the clipboard holds no
// image, including multiline Unicode text.
func TestCtrlVPastesClipboardTextLikeRust(t *testing.T) {
	stubClipboardShortcut(t, "hello\nwörld", nil)
	model := clipboardShortcutModel(t)

	model.Update(key(keymsg.KeyCtrlV))

	if got := model.composerText(); got != "hello\nwörld" {
		t.Fatalf("composer after Ctrl+V = %q", got)
	}
	if strings.Contains(model.notice, "Paste failed") {
		t.Fatalf("text fallback reported a paste failure: %q", model.notice)
	}
}

func TestCtrlVImageUsesStableDisplayBasenameLikeRust(t *testing.T) {
	previousText, previousImage := readClipboardTextForPaste, readClipboardImageForPaste
	readClipboardImageForPaste = func() (string, error) { return filepath.Join(t.TempDir(), "private-123.png"), nil }
	t.Cleanup(func() { readClipboardTextForPaste, readClipboardImageForPaste = previousText, previousImage })
	model := clipboardShortcutModel(t)

	model.Update(key(keymsg.KeyCtrlV))

	if len(model.attachments) != 1 || model.attachments[0].DisplayName != "image.png" || model.attachments[0].Label() != "image.png" {
		t.Fatalf("clipboard image attachment = %#v, want stable image.png display name", model.attachments)
	}
}

// Rust #53224: explicit paste fills an active composer selection.
func TestCtrlVPasteReplacesComposerSelectionLikeRust(t *testing.T) {
	stubClipboardShortcut(t, "gamma", nil)
	model := clipboardShortcutModel(t)
	model.composer.SetValue("alpha beta")
	model.composerSelection = composerTextSelection{active: true, anchorRune: 0, focusRune: 5}

	model.Update(key(keymsg.KeyCtrlV))

	if got := model.composerText(); got != "gamma beta" {
		t.Fatalf("composer after pasting into selection = %q", got)
	}
	if model.composerSelection.active {
		t.Fatal("paste left the composer selection active")
	}
}

// Rust #53224: explicit paste feeds the active history search query.
func TestCtrlVPasteFeedsHistorySearchLikeRust(t *testing.T) {
	stubClipboardShortcut(t, "git", nil)
	model := clipboardShortcutModel(t)
	model.inputHistory = []string{"git status", "git log"}
	model.Update(key(keymsg.KeyCtrlR))
	if model.historySearch == nil || !model.historySearch.Active {
		t.Fatalf("Ctrl+R did not open history search: %#v", model.historySearch)
	}

	model.Update(key(keymsg.KeyCtrlV))

	if model.historySearch == nil || model.historySearch.Query != "git" {
		t.Fatalf("history search query after Ctrl+V = %#v", model.historySearch)
	}
}

// Rust #53224: on Windows, Shift+Insert shares the explicit paste shortcut.
func TestWindowsShiftInsertPastesLikeRust(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Shift+Insert paste shortcut is Windows-only")
	}
	stubClipboardShortcut(t, "shift insert", nil)
	model := clipboardShortcutModel(t)

	model.Update(csiSequenceMsg(windowsShiftInsertCSI))

	if got := model.composerText(); got != "shift insert" {
		t.Fatalf("composer after Shift+Insert = %q", got)
	}
}

// Rust #53224: Bubble Tea v2 decodes Shift+Insert into a key press, so the
// Windows paste shortcut must recognize that decoded key as well.
func TestWindowsShiftInsertPastesDecodedV2KeyLikeRust(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Shift+Insert paste shortcut is Windows-only")
	}
	stubClipboardShortcut(t, "shift insert v2", nil)
	model := clipboardShortcutModel(t)

	model.Update(keymsg.KeyMsg{Type: keymsg.KeyInsert, Mod: tea.ModShift})

	if got := model.composerText(); got != "shift insert v2" {
		t.Fatalf("composer after decoded Shift+Insert = %q", got)
	}
}

// Rust #51411: Alt+V shares the image-paste shortcut and its repeat window.
func TestAltVPastesImageAndSuppressesRepeatsLikeRust(t *testing.T) {
	stubClipboardShortcut(t, "alt v", nil)
	model := clipboardShortcutModel(t)
	now := time.Unix(0, 0)
	model.now = func() time.Time { return now }
	altV := keymsg.KeyMsg{Type: keymsg.KeyRunes, Runes: []rune{'v'}, Alt: true}

	model.Update(altV)
	model.Update(altV)

	if got := model.composerText(); got != "alt v" {
		t.Fatalf("composer after repeated Alt+V = %q, want a single paste", got)
	}
}

// Rust #53224: clipboard access errors stay distinct from an empty clipboard.
func TestCtrlVPasteFailureNoticeLikeRust(t *testing.T) {
	stubClipboardShortcut(t, "", errors.New("clipboard unavailable"))
	model := clipboardShortcutModel(t)

	model.Update(key(keymsg.KeyCtrlV))

	if model.notice != "Paste failed: clipboard unavailable" {
		t.Fatalf("paste failure notice = %q", model.notice)
	}
}
