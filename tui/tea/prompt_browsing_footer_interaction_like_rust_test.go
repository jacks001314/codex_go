package tea

// Rust #65156: the prompt-browsing footer uses the same interaction check as key
// routing, so opening the pager find bar leaves the find hints on screen and
// closing it brings the browsing footer back.

import (
	"strings"
	"testing"

	"codex_go/tui/keymsg"
	"codex_go/utils"
)

func TestPromptBrowsingFooterYieldsToFindLikeRust(t *testing.T) {
	model := browsingTestModel(t)
	_ = model.viewString()
	startOwnedPromptBrowsing(t, model)

	before := utils.StripANSI(model.viewString())
	if !strings.Contains(before, "Browsing") {
		t.Fatalf("browsing footer missing:\n%s", before)
	}

	model.Update(key(keymsg.KeyF3))
	if model.overlay == nil || !model.overlay.FindActive() {
		t.Fatal("f3 did not open the pager find bar")
	}
	during := utils.StripANSI(model.viewString())
	if strings.Contains(during, "Browsing") {
		t.Fatalf("browsing footer stayed under the find bar:\n%s", during)
	}
	if !strings.Contains(during, "to scroll") {
		t.Fatalf("pager hints did not return under the find bar:\n%s", during)
	}

	model.Update(key(keymsg.KeyEsc))
	if model.overlay == nil || model.overlay.FindActive() {
		t.Fatal("escape did not close the find bar")
	}
	after := utils.StripANSI(model.viewString())
	if !strings.Contains(after, "Browsing") {
		t.Fatalf("browsing footer did not return after find closed:\n%s", after)
	}
}
