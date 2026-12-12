package appserver

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/config"
	"codex_go/session"
	"codex_go/turn"
)

const (
	orderingAgentsMD   = "Use concise answers."
	orderingAppContext = "project one"
	orderingUserPrompt = "the user prompt"
)

// newOrderingTestRouter builds a router whose CODEX_HOME carries a global
// AGENTS.md, so the applied base instructions really contain project guidance.
func newOrderingTestRouter(t *testing.T) (*RuntimeRouter, *recordingRuntimeAgent, *NotificationBuffer, string) {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "AGENTS.md"), []byte(orderingAgentsMD), 0o600); err != nil {
		t.Fatalf("write AGENTS.md error = %v", err)
	}
	sessionsDir := filepath.Join(home, "sessions")
	store := session.NewStore(sessionsDir)
	sink := NewNotificationBuffer()
	agent := newRecordingRuntimeAgent("ok")
	router := NewRuntimeRouter(RuntimeServices{
		Config:       config.NewConfigService(home),
		ThreadRouter: NewRouter(store),
		Turns:        turn.NewTurnService(),
		Agent:        agent,
		ThreadStatus: NewThreadStatusManager(),
	})
	router.SetNotificationSink(sink)
	return router, agent, sink, sessionsDir
}

// orderingRolloutMessages returns the text of every persisted message item.
func orderingRolloutMessages(t *testing.T, sessionsDir string) []string {
	t.Helper()
	var messages []string
	err := filepath.Walk(sessionsDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var record struct {
				Type    string `json:"type"`
				Payload struct {
					Type    string `json:"type"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"payload"`
			}
			if jsonErr := json.Unmarshal([]byte(line), &record); jsonErr != nil {
				continue
			}
			if record.Type != "response_item" || record.Payload.Type != "message" {
				continue
			}
			var text strings.Builder
			for _, content := range record.Payload.Content {
				text.WriteString(content.Text)
			}
			messages = append(messages, text.String())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk sessions error = %v", err)
	}
	return messages
}

// Rust #67353 records the accepted submission's additional context before the
// AGENTS.md instructions and keeps the user prompt after both. Go folds
// AGENTS.md into the applied base instructions and prepends developer-role
// additional context to that same string, so the ordering is decided by the
// composition order instead of a world-state section render. This gate pins the
// contract end to end: the model request and the durable transcript both carry
// the context first, and the user prompt stays last.
func TestAdditionalContextPrecedesAgentsMDLikeRust(t *testing.T) {
	router, agent, sink, sessionsDir := newOrderingTestRouter(t)

	threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{
		CWD:    t.TempDir(),
		Prompt: "warm up the thread",
	}))
	if threadStart.Error != nil {
		t.Fatalf("thread start error: %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID

	start := router.Handle(requestWithParams(t, IntID(2), MethodTurnStart, turn.TurnStartParams{
		ThreadID: threadID,
		Prompt:   orderingUserPrompt,
		AdditionalContext: map[string]turn.AdditionalContextEntry{
			"workspace_info": {Value: orderingAppContext, Kind: turn.AdditionalContextApplication},
			"browser_info":   {Value: "tab one", Kind: turn.AdditionalContextUntrusted},
		},
	}))
	if start.Error != nil {
		t.Fatalf("turn start error: %+v", start.Error)
	}
	request := waitForRuntimeAgentRequest(t, agent)
	waitForTurnCompletedStatus(t, sink, start.Result.(*turn.TurnStartResponse).Turn.ID, TurnStatusCompleted)

	// AGENTS.md guidance reaches the model through the applied instructions.
	if !strings.Contains(request.Instructions, orderingAgentsMD) {
		t.Fatalf("instructions dropped AGENTS.md guidance: %q", request.Instructions)
	}
	contextIndex := strings.Index(request.Instructions, orderingAppContext)
	instructionsIndex := strings.Index(request.Instructions, orderingAgentsMD)
	if contextIndex < 0 {
		t.Fatalf("instructions dropped the accepted additional context: %q", request.Instructions)
	}
	if contextIndex > instructionsIndex {
		t.Fatalf("additional context at %d must precede AGENTS.md at %d: %q", contextIndex, instructionsIndex, request.Instructions)
	}

	// The user prompt stays a separate submission after the world-state items.
	if request.Prompt != orderingUserPrompt {
		t.Fatalf("prompt = %q, want %q", request.Prompt, orderingUserPrompt)
	}
	if outputs := additionalContextToolOutputs(t, request.InputItems); len(outputs) != 1 {
		t.Fatalf("untrusted context tool outputs = %#v, want one", outputs)
	}

	// The durable transcript keeps the same order inside the recorded item.
	messages := orderingRolloutMessages(t, sessionsDir)
	recorded := ""
	for _, message := range messages {
		if strings.Contains(message, orderingAgentsMD) && strings.Contains(message, orderingAppContext) {
			recorded = message
			break
		}
	}
	if recorded == "" {
		t.Fatalf("no persisted message carried both the context and AGENTS.md: %#v", messages)
	}
	if strings.Index(recorded, orderingAppContext) > strings.Index(recorded, orderingAgentsMD) {
		t.Fatalf("persisted transcript recorded AGENTS.md before the additional context: %q", recorded)
	}
}
