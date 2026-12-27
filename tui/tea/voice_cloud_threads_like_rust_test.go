package tea

import (
	"strings"
	"testing"

	bubbletea "charm.land/bubbletea/v2"

	"codex_go/protocol"
	codextui "codex_go/tui"
	"codex_go/tui/chatwidget"
)

// withTestVoiceRuntime lets the toggle reach its start path on hosts without
// the packaged helper installed.
func withTestVoiceRuntime(t *testing.T) {
	t.Helper()
	previousSupported := voicePlatformSupported
	previousMessage := voicePlatformMessage
	voicePlatformSupported = func() bool { return true }
	voicePlatformMessage = func() string { return "" }
	t.Cleanup(func() {
		voicePlatformSupported = previousSupported
		voicePlatformMessage = previousMessage
	})
}

// TestCloudVoiceToggleUsesCoreManagedSessionLikeRust pins the Cloud path after
// #67747: Cloud threads may start voice, and their session is marked Cloud so
// Core manages handoffs instead of local appendSpeech (#70431).
func TestCloudVoiceToggleUsesCoreManagedSessionLikeRust(t *testing.T) {
	withTestVoiceRuntime(t)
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
	if !model.VoiceConversation.Inactive() {
		t.Fatal("voice is active before the toggle")
	}
	if cmd := model.applyVoiceCommand(""); cmd == nil {
		t.Fatal("Cloud voice toggle did not start a voice attempt")
	}
	if started != 1 {
		t.Fatalf("voice helper started %d times in a Cloud conversation", started)
	}
	if !model.VoiceConversation.CloudCall {
		t.Fatalf("voice state = %#v, want CloudCall", model.VoiceConversation)
	}
	if model.VoiceConversation.Phase != chatwidget.VoicePhaseStarting {
		t.Fatalf("voice phase = %q, want starting", model.VoiceConversation.Phase)
	}
	if strings.Contains(model.viewString(), "Voice mode is unavailable in Cloud threads.") {
		t.Fatalf("Cloud voice reported the obsolete guard:\n%s", model.viewString())
	}
}

// A conversation whose settings are client-owned keeps its local voice path.
func TestLocalVoiceToggleKeepsClientSpeakableSessionLikeRust(t *testing.T) {
	withTestVoiceRuntime(t)
	started := 0
	state := codextui.NewState(nil)
	state.SetThreadID("thread-local")
	model := NewModel(state, Options{
		Width:  100,
		Height: 30,
		OnVoiceConversationStart: func(string, uint64) bubbletea.Cmd {
			started++
			return nil
		},
	})
	if cmd := model.applyVoiceCommand(""); cmd == nil {
		t.Fatal("local voice toggle did not start an attempt")
	}
	if started != 1 || model.VoiceConversation.CloudCall {
		t.Fatalf("started=%d voice=%#v", started, model.VoiceConversation)
	}
	if !model.VoiceConversation.MarkVoiceDelegatedTurn() {
		t.Fatal("a local voice session did not accept a delegated turn")
	}
}

// A Cloud call leaves the delegated turn's private reasoning and final answer
// visible instead of filtering them for local speech (#67747).
func TestCloudVoiceDelegatedAnswerStaysVisibleLikeRust(t *testing.T) {
	withTestVoiceRuntime(t)
	state := codextui.NewState(nil)
	state.SetThreadID("thread-cloud")
	model := NewModel(state, Options{Width: 100, Height: 30, ServerOwnedSettings: true})
	model.VoiceConversation.BeginCloudVoiceConversation("thread-cloud", 1)
	model.VoiceConversation.MarkVoiceBackendStarted()
	model.VoiceConversation.MarkVoiceWebRTCConnected()
	model.currentTurnID = "turn-voice"
	model.observeRealtimeItem(&protocol.ThreadItem{
		Type: "userMessage",
		Text: "<realtime_delegation><input>check status</input></realtime_delegation>",
	})
	if !model.turnIsDelegated("turn-voice") {
		t.Fatal("the delegation turn was not recorded")
	}
	if model.suppressRealtimeDelta("reasoning-cloud") {
		t.Fatal("a Cloud reasoning delta was suppressed")
	}
	if model.suppressPrivateRealtimeItem(&protocol.ThreadItem{
		Type: "reasoning", Phase: "commentary", Text: "checking",
	}) {
		t.Fatal("a Cloud reasoning item was hidden")
	}
	if _, ok := model.VoiceConversation.TakeVoiceSpeech("item-cloud", "answer"); ok {
		t.Fatal("a Cloud final answer was queued for local appendSpeech")
	}
}
