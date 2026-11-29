package tea

import (
	"strings"
	"testing"
	"time"

	codextui "codex_go/tui"
	"codex_go/tui/keymsg"
	mousemsg "codex_go/tui/mousemsg"
	"github.com/charmbracelet/x/ansi"
)

// Rust 2a3f7da445 keeps shortcut-HUD hit testing ahead of sidebar pointer
// routing. A press on the floating guide must not reach a chooser row painted
// underneath it or leave a sidebar press capture behind.
func TestSidebarShortcutHUDRejectsPointerThroughLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	now := time.Unix(1_000, 0)
	model.now = func() time.Time { return now }
	updated, cmd := model.Update(key(keymsg.KeyCtrlX))
	model = updated.(*Model)
	runTeaCmd(t, model, cmd)
	if cmd := model.focusSidebarContent(); cmd != nil {
		runTeaCmd(t, model, cmd)
	}
	for index := 0; index < 24; index++ {
		model.sidebarChoices = append(model.sidebarChoices, SideChatChoice{
			ThreadID: "saved-" + string(rune('a'+index)),
		})
	}
	now = now.Add(keyChordRevealDelay)

	frame := strings.Split(ansi.Strip(model.viewString()), "\n")
	title := codextui.ModifierLabelPrefix(codextui.ControlKeyLabel()) + "x · Sidebar"
	titleRow, titleColumn := -1, -1
	for row, line := range frame {
		if byteColumn := strings.Index(line, title); byteColumn >= 0 {
			titleRow = row
			titleColumn = codextui.DisplayWidth(line[:byteColumn])
			break
		}
	}
	if titleRow < 0 {
		t.Fatalf("sidebar shortcut HUD title missing:\n%s", strings.Join(frame, "\n"))
	}

	// Rust paints the workspace HUD over the whole terminal, so its right edge
	// stays two cells from the terminal edge even when the sidebar is open.
	// This also makes the panel overlap the sidebar rather than anchoring it to
	// the focused conversation column.
	panelLeft := max(titleColumn-2, 0)
	panelWidth := (model.width + 1) / 2
	panelWidth = min(max(panelWidth, 32), model.width-2)
	if panelLeft+panelWidth != model.width-2 {
		t.Fatalf("shortcut HUD right edge = %d, want terminal edge %d", panelLeft+panelWidth, model.width-2)
	}
	pointX, pointY := -1, -1
	for row := titleRow; row < len(frame)-1 && pointX < 0; row++ {
		for column := panelLeft; column < panelLeft+panelWidth; column++ {
			target, ok := model.sidebarTargetAt(mousemsg.MouseMsg{X: column, Y: row})
			if ok && target.kind == sidebarTargetChooserRow {
				pointX, pointY = column, row
				break
			}
		}
	}
	if pointX < 0 {
		t.Fatalf("shortcut HUD did not overlap a chooser row: title=(%d,%d)", titleColumn, titleRow)
	}
	beforeScroll := model.sidebarChooserScroll
	model.sidebarPress = &sidebarPress{}
	updated, wheelCmd := model.Update(mousemsg.MouseMsg{
		Action: mousemsg.MouseActionPress,
		Button: mousemsg.MouseButtonWheelDown,
		X:      pointX,
		Y:      pointY,
	})
	model = updated.(*Model)
	runTeaCmd(t, model, wheelCmd)
	if model.sidebarChooserScroll != beforeScroll {
		t.Fatalf("shortcut HUD wheel scrolled chooser: %#v -> %#v", beforeScroll, model.sidebarChooserScroll)
	}
	if model.sidebarPress != nil {
		t.Fatalf("shortcut HUD wheel retained sidebar press: %#v", model.sidebarPress)
	}
	if !model.leaderChordPending {
		t.Fatal("shortcut HUD wheel dismissed the workspace leader")
	}

	updated, cmd = model.Update(mousemsg.MouseMsg{
		Action: mousemsg.MouseActionPress,
		Button: mousemsg.MouseButtonLeft,
		X:      pointX,
		Y:      pointY,
	})
	model = updated.(*Model)
	runTeaCmd(t, model, cmd)
	if model.sidebarPress != nil {
		t.Fatalf("shortcut HUD press leaked to sidebar target: %#v", model.sidebarPress)
	}
}

func TestHiddenShortcutHUDLeavesNoPointerShieldLikeRust(t *testing.T) {
	model, _ := newSidebarTabsModel(t)
	now := time.Unix(1_100, 0)
	model.now = func() time.Time { return now }
	updated, cmd := model.Update(key(keymsg.KeyCtrlX))
	model = updated.(*Model)
	runTeaCmd(t, model, cmd)
	now = now.Add(keyChordRevealDelay)
	_ = model.viewString()
	if model.shortcutHUDArea.width == 0 || model.shortcutHUDArea.height == 0 {
		t.Fatal("visible shortcut HUD did not publish a hit area")
	}

	model.clearLeaderChord()
	_ = model.viewString()
	if model.shortcutHUDArea.width != 0 || model.shortcutHUDArea.height != 0 {
		t.Fatalf("hidden shortcut HUD retained hit area: %#v", model.shortcutHUDArea)
	}
}
