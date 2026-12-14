package tea

import (
	"strings"
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	codextui "codex_go/tui"
)

// TestCloudVoiceUnavailableLikeRust pins Rust #67743: toggling voice in a Cloud
// conversation reports that voice mode is unavailable instead of negotiating a
// local call, and the transcript carries the error line.
func TestCloudVoiceUnavailableLikeRust(t *testing.T) {
	started := 0
	state := codextui.NewState(nil)
	state.SetThreadID("thread-cloud")
	model := NewModel(state, Options{
		Width:               100,
		Height:              30,
		ServerOwnedSettings: true,
		OnVoiceConversationStart: func(string, uint64) bubbletea.Cmd {
			started++
			return nil
		},
	})
	if strings.Contains(model.viewString(), cloudVoiceUnavailableMessage) {
		t.Fatal("the Cloud voice notice is present before the toggle")
	}

	if cmd := model.applyVoiceCommand(""); cmd != nil {
		t.Fatalf("Cloud voice toggle returned a command: %#v", cmd)
	}
	if started != 0 {
		t.Fatalf("voice helper started %d times in a Cloud conversation", started)
	}
	if !model.VoiceConversation.Inactive() {
		t.Fatalf("voice phase = %q, want inactive", model.VoiceConversation.Phase)
	}
	if !strings.Contains(model.viewString(), "\u25a0 "+cloudVoiceUnavailableMessage) {
		t.Fatalf("transcript is missing the Cloud voice error line:\n%s", model.viewString())
	}
}

// A conversation whose settings are client-owned keeps its own start path and
// never reports the Cloud-only notice.
func TestLocalVoiceToggleSkipsCloudNoticeLikeRust(t *testing.T) {
	state := codextui.NewState(nil)
	state.SetThreadID("thread-local")
	model := NewModel(state, Options{Width: 100, Height: 30})
	model.applyVoiceCommand("")
	if strings.Contains(model.viewString(), cloudVoiceUnavailableMessage) {
		t.Fatalf("a local conversation reported the Cloud voice notice:\n%s", model.viewString())
	}
}
