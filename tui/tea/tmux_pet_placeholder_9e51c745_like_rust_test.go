package tea

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
	pets "codex_go/tui/pets"
	"codex_go/utils"
)

const virtualPetPlaceholder = "\U0010EEEE"

type virtualPetFenceProbeMsg struct{}

type virtualPetFenceProbeModel struct {
	owner   *Model
	changed bool
}

func (m *virtualPetFenceProbeModel) Init() bubbletea.Cmd { return nil }

func (m *virtualPetFenceProbeModel) Update(message bubbletea.Msg) (bubbletea.Model, bubbletea.Cmd) {
	if _, ok := message.(virtualPetFenceProbeMsg); ok {
		m.changed = true
	}
	return m, nil
}

func (m *virtualPetFenceProbeModel) View() bubbletea.View {
	m.owner.storePetDrawRequest()
	area, _, ok := m.owner.petRuntime.pendingVirtualDraw()
	lines := make([]string, m.owner.height)
	if ok && int(area.y) < len(lines) {
		if m.changed {
			lines[area.y] = "changed"
		} else {
			lines[area.y] = strings.Repeat("x", m.owner.width)
		}
	}
	view := bubbletea.NewView(m.owner.preserveVirtualPetPlaceholders(strings.Join(lines, "\n")))
	view.AltScreen = true
	return view
}

func virtualPetPlaceholderModel(t *testing.T) *Model {
	t.Helper()
	frame := filepath.Join(t.TempDir(), "frame.png")
	if err := os.WriteFile(frame, []byte("png"), 0o600); err != nil {
		t.Fatal(err)
	}
	model := NewModel(codextui.NewState(nil), Options{Width: 36, Height: 16})
	model.tmuxImageProbe = &pets.TmuxProbe{
		AllowPassthrough:   "all",
		ClientTermname:     "xterm-kitty",
		ClientTermfeatures: "RGB",
		PaneID:             "%4",
	}
	model.petRuntime.install(pets.NewAmbientPetState(
		pets.Pet{ID: "test", FrameWidth: 64, FrameHeight: 64},
		[]string{frame},
		"",
		pets.PetImageSupport{Protocol: pets.ImageProtocolKitty},
		false,
		time.Unix(1_000, 0),
	))
	return model
}

// Rust #64069 marks the virtual pet rectangle as skipped during an owned-screen
// text pass. Bubble Tea has no skipped-cell API, so the terminal-only View must
// carry stable Kitty placeholder cells while the logical frame remains plain.
func TestOwnedTmuxViewPreservesVirtualPetPlaceholdersLikeRust(t *testing.T) {
	model := virtualPetPlaceholderModel(t)
	logical := model.frameOutput()
	if strings.Contains(logical, virtualPetPlaceholder) {
		t.Fatalf("logical frame contains Kitty placeholders: %q", logical)
	}

	terminal := model.View().Content
	if got := strings.Count(terminal, virtualPetPlaceholder); got == 0 {
		t.Fatalf("terminal frame contains %d Kitty placeholders, want the pet grid", got)
	}
	if strings.Contains(logical, virtualPetPlaceholder) {
		t.Fatal("protecting the terminal frame mutated the logical frame")
	}
}

// Exercise Bubble Tea's real ultraviolet diff renderer. Starting with a full
// row and then shrinking it normally selects clear-to-end-of-line; the text
// portion of the second frame must leave the previously visible pet cell in
// place until the subsequent image payload arrives.
func TestOwnedTmuxRendererDoesNotClearVisiblePetBeforeImagePassLikeRust(t *testing.T) {
	owner := virtualPetPlaceholderModel(t)
	area, _, ok := func() (petDrawArea, uint32, bool) {
		owner.storePetDrawRequest()
		return owner.petRuntime.pendingVirtualDraw()
	}()
	if !ok {
		t.Fatal("virtual pet draw request was not available")
	}
	output := &lockedProgramOutput{}
	input, inputWriter := io.Pipe()
	defer input.Close()
	defer inputWriter.Close()
	owner.petRuntime.setOutput(output)
	program := bubbletea.NewProgram(
		&virtualPetFenceProbeModel{owner: owner},
		bubbletea.WithContext(context.Background()),
		bubbletea.WithInput(input),
		bubbletea.WithOutput(&petOutputWriter{runtime: owner.petRuntime}),
		bubbletea.WithWindowSize(owner.width, owner.height),
	)
	done := make(chan error, 1)
	go func() {
		_, err := program.Run()
		done <- err
	}()
	waitForProgramOutput(t, output, "\x1b8")
	before := output.String()
	program.Send(virtualPetFenceProbeMsg{})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		current := output.String()
		if strings.Contains(utils.StripANSI(current), "changed") && strings.Count(current, "\x1b8") >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if current := output.String(); !strings.Contains(utils.StripANSI(current), "changed") || strings.Count(current, "\x1b8") < 2 {
		program.Quit()
		_ = inputWriter.Close()
		<-done
		t.Fatalf("second text/image pass did not finish: %q", current)
	}
	after := output.String()[len(before):]
	separator := strings.Index(after, "\x1b7")
	if separator < 0 {
		program.Quit()
		_ = inputWriter.Close()
		<-done
		t.Fatalf("second frame has no following pet image pass: %q", after)
	}

	terminal := newTestVirtualTerminal(owner.width, owner.height)
	terminal.WriteString(before)
	if got := terminal.rows[area.y][area.x]; got != []rune(virtualPetPlaceholder)[0] {
		t.Fatalf("initial pet cell = %U, want placeholder", got)
	}
	terminal.WriteString(after[:separator])
	if got := terminal.rows[area.y][area.x]; got != []rune(virtualPetPlaceholder)[0] {
		t.Fatalf("text pass cleared visible pet cell to %U before image pass; output=%q", got, after[:separator])
	}

	program.Quit()
	_ = inputWriter.Close()
	if err := <-done; err != nil {
		t.Fatalf("run program: %v", err)
	}
}

// Cursor-placed pets do not need the tmux placeholder fence. Keeping their
// Content byte-for-byte unchanged also avoids contaminating inline scrollback.
func TestDirectTerminalPetViewContentStaysLogicalLikeRust(t *testing.T) {
	model := virtualPetPlaceholderModel(t)
	model.tmuxImageProbe = nil
	want := model.frameOutput()
	if got := model.View().Content; got != want {
		t.Fatalf("direct-terminal View content changed\n--- got ---\n%q\n--- want ---\n%q", got, want)
	}
}

// The locked-view fork progress frame is rendered without a following pet
// image pass upstream. It must remain visible rather than reserving an invisible
// rectangle for placeholders.
func TestForkProgressDoesNotReserveVirtualPetCellsLikeRust(t *testing.T) {
	model := virtualPetPlaceholderModel(t)
	model.readOnlyThread = true
	model.forkInProgress = true
	view := model.View().Content
	if !strings.Contains(utils.StripANSI(view), forkInProgressNotice) {
		t.Fatalf("fork progress is missing:\n%s", utils.StripANSI(view))
	}
	if strings.Contains(view, virtualPetPlaceholder) {
		t.Fatalf("fork progress retained virtual pet cells: %q", view)
	}
	if _, _, ok := model.petRuntime.pendingVirtualDraw(); ok {
		t.Fatal("fork progress retained a pending pet image pass")
	}
}

// A visible shortcut HUD owns the same bottom-right cells as the ambient pet.
// The frame therefore has no pet pass and must not retain placeholder cells.
func TestShortcutHUDDoesNotReserveVirtualPetCellsLikeRust(t *testing.T) {
	model := virtualPetPlaceholderModel(t)
	now := time.Unix(2_000, 0)
	model.now = func() time.Time { return now }
	updated, cmd := model.Update(key(keymsg.KeyCtrlX))
	model = updated.(*Model)
	runTeaCmd(t, model, cmd)
	now = now.Add(keyChordRevealDelay)

	view := model.View().Content
	if model.shortcutHUDArea.width == 0 || model.shortcutHUDArea.height == 0 {
		t.Fatalf("shortcut HUD did not render:\n%s", utils.StripANSI(view))
	}
	if strings.Contains(view, virtualPetPlaceholder) {
		t.Fatalf("shortcut HUD retained virtual pet cells: %q", view)
	}
	if _, _, ok := model.petRuntime.pendingVirtualDraw(); ok {
		t.Fatal("shortcut HUD retained a pending pet image pass")
	}
}
