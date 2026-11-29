package tea

import (
	"strings"
	"testing"

	"codex_go/protocol"
	codextui "codex_go/tui"
)

func TestWhitespaceOnlyAssistantDeltaKeepsWorkingRowLikeRust(t *testing.T) {
	model := newRunningStatusModel(t)
	model.Update(ThreadEventMsg{Event: protocol.AgentMessageDelta("msg-whitespace", "\u3000\n")})
	if !model.statusRowVisible() {
		t.Fatalf("whitespace-only delta hid the working row:\n%s", model.viewString())
	}
}

func TestStreamingFooterShowsConfiguredInterruptHintLikeRust(t *testing.T) {
	cfg := codextui.NewKeymapConfig()
	if err := cfg.Set("chat", "interrupt_turn", []string{"ctrl-x"}); err != nil {
		t.Fatal(err)
	}
	state := codextui.NewState(nil)
	state.SetStatus("running")
	model := NewModel(state, Options{Width: 80, Height: 24, KeymapConfig: cfg})
	model.Update(ThreadEventMsg{Event: protocol.AgentMessageDelta("msg-stream", "Checking the workbook.")})

	line, _ := model.footerHelpLine()
	if strings.TrimSpace(line) != "ctrl-x to interrupt" {
		t.Fatalf("empty streaming footer = %q", line)
	}
	model.setComposerPrompt("Follow up")
	line, _ = model.footerHelpLine()
	if !strings.Contains(line, "tab to queue message") || !strings.Contains(line, "ctrl-x to interrupt") {
		t.Fatalf("draft streaming footer = %q", line)
	}
	model.width = 26
	model.height = 12
	rendered := utilsStripANSI(model.renderFooterHelpSection(line, false))
	if !strings.Contains(rendered, "tab to queue message") || strings.Contains(rendered, "interrupt") {
		t.Fatalf("narrow streaming footer did not preserve the queue hint first: %q", rendered)
	}
}

func TestStreamingFooterUsesVimEscapeGuidanceAndSuppressesAgentsCommandLikeRust(t *testing.T) {
	model := newRunningStatusModel(t)
	model.vimMode = true
	model.vimInsert = true
	model.Update(ThreadEventMsg{Event: protocol.AgentMessageDelta("msg-stream", "Still working.")})

	line, _ := model.footerHelpLine()
	if !strings.Contains(line, "esc twice to interrupt") {
		t.Fatalf("Vim insert streaming footer = %q", line)
	}
	model.vimInsert = false
	line, _ = model.footerHelpLine()
	if !strings.Contains(line, "esc to interrupt") || strings.Contains(line, "twice") {
		t.Fatalf("Vim normal streaming footer = %q", line)
	}
	model.vimInsert = true
	model.setComposerPrompt("/agents")
	line, _ = model.footerHelpLine()
	if strings.Contains(line, "interrupt") {
		t.Fatalf("agent command claimed Escape as interrupt: %q", line)
	}
}

func TestUnphasedAssistantCompletionRestoresWorkingRowLikeRust(t *testing.T) {
	model := newRunningStatusModel(t)
	model.Update(ThreadEventMsg{Event: protocol.AgentMessageDelta("msg-unphased", "Checking the workbook.")})
	if model.statusRowVisible() {
		t.Fatal("text stream did not hide the working row")
	}
	model.Update(ThreadEventMsg{Event: protocol.ItemCompleted(protocol.ThreadItem{
		ID: "msg-unphased", Type: "agent_message", Text: "Checking the workbook.",
	})})
	if !model.statusRowVisible() {
		t.Fatalf("unphased completion did not restore the working row:\n%s", model.viewString())
	}
}

func TestStreamingFooterInterruptHintRequiresInterruptibleStreamLikeRust(t *testing.T) {
	model := newRunningStatusModel(t)
	model.Update(ThreadEventMsg{Event: protocol.AgentMessageDelta("msg-stream", "Still working.")})
	if line, _ := model.footerHelpLine(); !strings.Contains(line, "interrupt") {
		t.Fatalf("test setup did not show the streaming interrupt hint: %q", line)
	}

	model.pendingSteers = []pendingSteerSubmission{{ID: "steer-1"}}
	if line, _ := model.footerHelpLine(); strings.Contains(line, "interrupt") {
		t.Fatalf("pending steer kept the streaming interrupt hint: %q", line)
	}
	model.pendingSteers = nil
	model.appServerDisconnected = true
	if line, _ := model.footerHelpLine(); strings.Contains(line, "interrupt") {
		t.Fatalf("offline stream kept the interrupt hint: %q", line)
	}
}
