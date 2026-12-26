package exec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex_go/agent"
	"codex_go/auth"
	"codex_go/cli"
	"codex_go/codexapi"
	"codex_go/compact"
	"codex_go/config"
	contextfrag "codex_go/context"
	"codex_go/mcp"
	"codex_go/model"
	promptctx "codex_go/prompt"
	"codex_go/protocol"
	"codex_go/review"
	"codex_go/rollout"
	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/shell"
	"codex_go/tool"
	"codex_go/turn"

	"github.com/google/uuid"
)

type execTerminalBuffer struct {
	bytes.Buffer
}

func (b *execTerminalBuffer) IsTerminal() bool {
	return true
}

func TestRunJSONAndLastMessage(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	lastMessage := filepath.Join(t.TempDir(), "last.txt")
	var stdout, stderr bytes.Buffer
	result, err := NewLocalRunner(home).Run(Request{
		Exec: cli.ExecOptions{
			Prompt:          "hello",
			JSON:            true,
			LastMessageFile: lastMessage,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if result.LastMessage == "" {
		t.Fatal("LastMessage is empty")
	}
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("json lines = %d, want 5: %q", len(lines), stdout.String())
	}
	var first protocol.ThreadEvent
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("Unmarshal first event returned error: %v", err)
	}
	if first.Type != "thread.started" || first.ThreadID == "" {
		t.Fatalf("first event = %#v", first)
	}
	var warning protocol.ThreadEvent
	if err := json.Unmarshal([]byte(lines[2]), &warning); err != nil {
		t.Fatalf("Unmarshal warning event returned error: %v", err)
	}
	if warning.Item == nil || warning.Item.Type != "error" || !strings.Contains(warning.Item.Message, "Code Mode is unavailable") {
		t.Fatalf("warning event = %#v", warning)
	}
	data, err := os.ReadFile(lastMessage)
	if err != nil {
		t.Fatalf("ReadFile last message returned error: %v", err)
	}
	if strings.TrimSpace(string(data)) != result.LastMessage {
		t.Fatalf("last message file = %q, want %q", string(data), result.LastMessage)
	}
	record := loadSessionRecord(t, home, result.ThreadID)
	if got := record.Items; len(got) != 3 || got[0].Role != "user" || got[2].Role != "assistant" {
		t.Fatalf("session items = %#v", got)
	}
	// The turn records its harness-authored reasoning configuration between the
	// user item and the answer (Rust's retained ConfigurationUpdate).
	if update := record.Items[1]; update.Type != "configuration_update" || update.Metadata["kind"] != "configuration_update" {
		t.Fatalf("recorded configuration update = %#v", update)
	}
	if record.Items[2].Metadata["timingProfile"] == nil || record.Items[2].Metadata["timing_profile"] == nil {
		t.Fatalf("assistant timing profile metadata = %#v", record.Items[2].Metadata)
	}
	if record.Metadata.Source != "exec" || record.Metadata.ThreadSource != "user" {
		t.Fatalf("session metadata = %#v", record.Metadata)
	}
	if result.TokenUsage == nil || result.TokenUsage.Total.TotalTokens <= 0 || result.TokenUsage.Last.TotalTokens <= 0 || result.TokenUsage.ModelContextWindow == nil || *result.TokenUsage.ModelContextWindow <= 0 {
		t.Fatalf("result token usage = %#v", result.TokenUsage)
	}
	stored := execStoredTokenUsage(record.Metadata.Extra)
	if stored.Total.TotalTokens != result.TokenUsage.Total.TotalTokens || stored.Last.TotalTokens != result.TokenUsage.Last.TotalTokens || stored.ModelContextWindow == nil {
		t.Fatalf("stored token usage = %#v, result = %#v", stored, result.TokenUsage)
	}
}

func TestRunResumeCompactsBeforeTurnAndEmitsActivity(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte("model = \"gpt-5.4\"\nmodel_auto_compact_token_limit = 1\n"), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}
	record := &session.Record{
		ID:        "thread-long",
		SessionID: "thread-long",
		CreatedAt: fixedExecTime(),
		UpdatedAt: fixedExecTime(),
		RecencyAt: fixedExecTime(),
		Metadata:  session.Metadata{Model: "gpt-5.4", ModelProvider: model.OpenAIProviderID},
		Items: []session.Item{
			{ID: "user-old", Type: "message", Role: "user", Text: strings.Repeat("很长的历史上下文", 20), CreatedAt: fixedExecTime()},
			{ID: "assistant-old", Type: "message", Role: "assistant", Text: "旧回复", CreatedAt: fixedExecTime()},
		},
	}
	if err := session.NewStore(filepath.Join(home, "sessions")).Save(record); err != nil {
		t.Fatalf("Save session returned error: %v", err)
	}
	recorder, err := rollout.NewRecorder(&rollout.CreateParams{
		CodexHome:     home,
		SessionID:     "thread-long",
		ThreadID:      "thread-long",
		Source:        "cli",
		ThreadSource:  string(model.AgentTaskRegular),
		Model:         "gpt-5.4",
		ModelProvider: model.OpenAIProviderID,
		HistoryMode:   "legacy",
		Now:           fixedExecTime(),
	})
	if err != nil {
		t.Fatalf("NewRecorder error = %v", err)
	}
	if err := recorder.Close(); err != nil {
		t.Fatalf("Close recorder error = %v", err)
	}
	agent := &preTurnCompactAgent{}
	runner := NewRunner(home)
	runner.Agent = agent
	runner.Now = fixedExecTime
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{Exec: cli.ExecOptions{
		Subcommand: "resume",
		Resume:     cli.ExecResumeOptions{SessionID: "thread-long", Prompt: "继续"},
		JSON:       true,
	}}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q", err, stderr.String())
	}
	events := decodeExecJSONLines(t, stdout.String())
	types := execEventTypes(events)
	if slices.Contains(types, "turn.compacting") || slices.Contains(types, "turn.compacted") {
		t.Fatalf("Rust exec JSON does not emit compaction lifecycle events: %#v", types)
	}
	agentIndex, completedIndex := -1, -1
	warningIndex := -1
	for i := range events {
		switch {
		case events[i].Type == "item.completed" && events[i].Item != nil && events[i].Item.Type == "agent_message":
			agentIndex = i
		case events[i].Type == "item.completed" && events[i].Item != nil && events[i].Item.Type == "error" && strings.Contains(events[i].Item.Message, "Heads up: Long threads"):
			warningIndex = i
		case events[i].Type == "turn.completed":
			completedIndex = i
		}
	}
	if agentIndex < 0 || completedIndex <= agentIndex {
		t.Fatalf("expected agent message before turn.completed: %#v", types)
	}
	if warningIndex >= 0 {
		t.Fatalf("compaction must not emit the long-thread warning: %#v", types)
	}
	hasCompactedContext := agentRequestInputItemsContainText(&agent.requests[1], compact.SummaryPrefix) || agentRequestInputItemsContainText(&agent.requests[1], "opaque-checkpoint")
	for _, input := range agent.requests[1].InputItems {
		if object, ok := input.(map[string]any); ok && object["type"] == "compaction" {
			hasCompactedContext = true
			break
		}
	}
	if len(agent.requests) != 2 || !hasCompactedContext {
		t.Fatalf("agent requests after compaction = %#v", agent.requests)
	}
	if result.TokenUsage == nil || result.TokenUsage.Total.TotalTokens <= result.TokenUsage.Last.TotalTokens {
		t.Fatalf("token usage should include compaction and resumed turn: %#v", result.TokenUsage)
	}
	reloaded := loadSessionRecord(t, home, "thread-long")
	if reloaded.Metadata.Extra["compaction_phase"] != string(compact.PhasePreTurn) {
		t.Fatalf("compaction metadata = %#v", reloaded.Metadata.Extra)
	}
	path, err := rollout.FindThreadPath(home, "thread-long", false)
	if err != nil {
		t.Fatalf("FindThreadPath error = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile rollout error = %v", err)
	}
	sawCompacted := false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry rollout.Line
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("Unmarshal rollout line error = %v", err)
		}
		if entry.Type == "compacted" {
			sawCompacted = true
		}
	}
	if !sawCompacted {
		t.Fatalf("rollout has no compacted marker: %s", data)
	}
}

func TestRunPersistedHistoryModeUsesPaginatedForFreshPersistentThread(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &staticResponseAgent{response: &model.AgentResponse{
		Message: "ok",
		Items:   []model.AgentItem{{ID: "msg-1", Type: "agent_message", Text: "ok"}},
		Usage:   model.AgentUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
	}}
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{Exec: cli.ExecOptions{Prompt: "hello", JSON: true}}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q", err, stderr.String())
	}
	record := loadSessionRecord(t, home, result.ThreadID)
	if record.Metadata.HistoryMode != "paginated" {
		t.Fatalf("history mode = %q, want paginated (Rust #38774)", record.Metadata.HistoryMode)
	}
	path, err := rollout.FindThreadPath(home, result.ThreadID, false)
	if err != nil {
		t.Fatalf("FindThreadPath error = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile rollout error = %v", err)
	}
	foundMeta := false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry rollout.Line
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		if entry.Type == "session_meta" && entry.Meta != nil {
			if entry.Meta.HistoryMode != "paginated" {
				t.Fatalf("rollout session_meta history mode = %q, want paginated", entry.Meta.HistoryMode)
			}
			foundMeta = true
			break
		}
		if entry.Type == "session_meta" && len(entry.Payload) > 0 {
			var meta rollout.SessionMeta
			if err := json.Unmarshal(entry.Payload, &meta); err == nil {
				if meta.HistoryMode != "paginated" {
					t.Fatalf("rollout session_meta history mode = %q, want paginated", meta.HistoryMode)
				}
				foundMeta = true
				break
			}
		}
	}
	if !foundMeta {
		t.Fatalf("rollout has no session_meta line: %s", data)
	}
}

func TestRunPersistsRustShapedTurnContextBeforeUserInput(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte("model = \"gpt-5.6-sol\"\napproval_policy = \"never\"\nmodel_reasoning_effort = \"medium\"\n[features]\nmulti_agent_v2 = true\n"), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &staticResponseAgent{response: &model.AgentResponse{
		Message: "ok",
		Items:   []model.AgentItem{{ID: "msg-1", Type: "agent_message", Text: "ok"}},
		Usage:   model.AgentUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
	}}
	runner.Now = fixedExecTime
	req := Request{
		Exec: cli.ExecOptions{Prompt: "hello", JSON: true},
		CollaborationMode: map[string]any{
			"mode": "default",
			"settings": map[string]any{
				"model":                  "gpt-5.6-sol",
				"reasoning_effort":       "medium",
				"developer_instructions": "default instructions",
			},
		},
	}
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(req, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q", err, stderr.String())
	}
	path, err := rollout.FindThreadPath(home, result.ThreadID, false)
	if err != nil {
		t.Fatalf("FindThreadPath error = %v", err)
	}
	lines, parseErrors, err := rollout.Load(path)
	if err != nil || parseErrors != 0 {
		t.Fatalf("Load = %v, parse errors = %d", err, parseErrors)
	}
	contextIndex, settingsIndex, userIndex := -1, -1, -1
	var contextRecord rollout.TurnContextRecord
	for index := range lines {
		if len(lines[index].TurnContext) > 0 {
			contextIndex = index
			if err := json.Unmarshal(lines[index].TurnContext, &contextRecord); err != nil {
				t.Fatalf("Unmarshal turn context error = %v", err)
			}
		}
		if lines[index].Type == "event_msg" && strings.Contains(string(lines[index].Payload), `"type":"thread_settings_applied"`) {
			settingsIndex = index
		}
		if lines[index].Type == "item" && strings.Contains(string(lines[index].Item), `"role":"user"`) {
			userIndex = index
			break
		}
	}
	if contextIndex < 0 || settingsIndex <= contextIndex || userIndex <= settingsIndex {
		t.Fatalf("turn context/settings/user indexes = %d/%d/%d; lines = %#v", contextIndex, settingsIndex, userIndex, lines)
	}
	if contextRecord.TurnID == "" || contextRecord.RootTurnID != contextRecord.TurnID ||
		contextRecord.CWD == "" || contextRecord.ApprovalPolicy != "never" ||
		contextRecord.ApprovalsReviewer != "user" || contextRecord.Model != "gpt-5.6-sol" ||
		contextRecord.Effort != "medium" || contextRecord.MultiAgentVersion != "v2" ||
		contextRecord.RealtimeActive == nil || *contextRecord.RealtimeActive ||
		contextRecord.DisabledPluginIDs == nil || len(*contextRecord.DisabledPluginIDs) != 0 ||
		len(contextRecord.PermissionProfile) == 0 || len(contextRecord.CollaborationMode) == 0 ||
		contextRecord.Summary != rollout.TurnContextSummaryPlaceholder {
		t.Fatalf("turn context = %#v", contextRecord)
	}
	settings, ok := rollout.LatestPersistedOwnedThreadSettingsApplied(result.ThreadID, lines)
	if !ok {
		t.Fatal("turn recorded no owned thread settings")
	}
	if settings.Model != "gpt-5.6-sol" || settings.ModelProviderID == "" ||
		settings.ServiceTier == nil || *settings.ServiceTier != "default" ||
		settings.ApprovalPolicy != "never" || settings.ApprovalsReviewer != "user" ||
		settings.RequestedApprovalsReviewer == nil || *settings.RequestedApprovalsReviewer != "user" ||
		len(settings.PermissionProfile) == 0 || settings.CWD == "" ||
		settings.RuntimeWorkspaceRoots == nil || len(*settings.RuntimeWorkspaceRoots) != 1 ||
		settings.ReasoningEffort == nil || *settings.ReasoningEffort != "medium" ||
		len(settings.CollaborationMode) == 0 || settings.DisabledPluginIDs == nil ||
		len(*settings.DisabledPluginIDs) != 0 {
		t.Fatalf("thread settings = %#v", settings)
	}
}

func TestRunPersistsPreparedStartupPrefixBeforeTurnContextLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte("model = \"gpt-5.6-sol\"\napproval_policy = \"never\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}
	var requestInput []any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []any `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("Decode request returned error: %v", err)
		}
		requestInput = body.Input
		w.Header().Set("Content-Type", "text/event-stream")
		writeExecResponseSSE(w, `{"type":"response.created","response":{"id":"resp-1"}}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.done","item":{"id":"msg-1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}}`)
		writeExecResponseSSE(w, `{"type":"response.completed","response":{"id":"resp-1","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
	}))
	defer server.Close()

	runner := NewRunner(home)
	runner.Agent = model.NewResponsesAgentRunner(&model.ResponsesAgentOptions{Provider: &model.APIProvider{BaseURL: server.URL + "/v1"}})
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{Exec: cli.ExecOptions{Prompt: "hello", JSON: true}}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q", err, stderr.String())
	}
	path, err := rollout.FindThreadPath(home, result.ThreadID, false)
	if err != nil {
		t.Fatalf("FindThreadPath error = %v", err)
	}
	lines, parseErrors, err := rollout.Load(path)
	if err != nil || parseErrors != 0 {
		t.Fatalf("Load = %v, parse errors = %d", err, parseErrors)
	}
	var persisted []any
	contextIndex, worldStateIndex, lastStartupIndex, promptUserIndex, usageIndex, countIndex, completeIndex := -1, -1, -1, -1, -1, -1, -1
	var worldState map[string]json.RawMessage
	for index := range lines {
		if lines[index].Type == "item" {
			var item map[string]any
			if json.Unmarshal(lines[index].Item, &item) == nil {
				text := execTextFromInputItemContent(item["content"])
				isEnvironment := item["role"] == "user" && strings.HasPrefix(strings.TrimSpace(text), "<environment_context>")
				if item["type"] == "additional_tools" || item["role"] == "developer" || isEnvironment {
					persisted = append(persisted, item)
					lastStartupIndex = index
				}
				if item["role"] == "user" && !isEnvironment {
					promptUserIndex = index
				}
			}
		}
		if lines[index].Type == "turn_context" {
			contextIndex = index
		}
		if lines[index].Type == "world_state" {
			worldStateIndex = index
			var checkpoint struct {
				Full  bool                       `json:"full"`
				State map[string]json.RawMessage `json:"state"`
			}
			if err := json.Unmarshal(lines[index].WorldState, &checkpoint); err != nil {
				t.Fatalf("Unmarshal world state error = %v", err)
			}
			if !checkpoint.Full {
				t.Fatalf("world state checkpoint is not full: %s", lines[index].WorldState)
			}
			worldState = checkpoint.State
		}
		if lines[index].Type == "token_usage_record" {
			usageIndex = index
		}
		if lines[index].Type == "event_msg" && strings.Contains(string(lines[index].Payload), `"type":"token_count"`) {
			countIndex = index
		}
		if lines[index].Type == "event_msg" && strings.Contains(string(lines[index].Payload), `"type":"task_complete"`) {
			completeIndex = index
		}
	}
	var expected []any
	for _, item := range requestInput {
		object, _ := item.(map[string]any)
		text := execTextFromInputItemContent(object["content"])
		isEnvironment := object["role"] == "user" && strings.HasPrefix(strings.TrimSpace(text), "<environment_context>")
		if object["type"] == "additional_tools" || object["role"] == "developer" || isEnvironment {
			expected = append(expected, object)
		}
	}
	if !reflect.DeepEqual(persisted, expected) {
		t.Fatalf("persisted startup prefix = %#v, want request prefix %#v", persisted, expected)
	}
	if len(persisted) == 0 || worldStateIndex <= lastStartupIndex || contextIndex != worldStateIndex+1 || promptUserIndex <= contextIndex {
		t.Fatalf("startup/world-state/context/user order invalid: prefix=%d last=%d world=%d context=%d user=%d", len(persisted), lastStartupIndex, worldStateIndex, contextIndex, promptUserIndex)
	}
	wantSections := []string{
		"agents_md", "apps_instructions", "collaboration_mode", "context_window_guidance", "environments",
		"environments_instructions", "git_attribution", "managed_developer_instructions", "model", "model_catalog",
		"multi_agent_mode", "multi_agent_usage_hint", "permissions", "persistent_mode", "plugins_instructions", "realtime",
		"skills", "top_level_tools",
	}
	for _, section := range wantSections {
		if _, ok := worldState[section]; !ok {
			t.Fatalf("world state missing %q: %s", section, lines[worldStateIndex].WorldState)
		}
	}
	if len(worldState) != len(wantSections) {
		t.Fatalf("world state section count = %d, want %d: %s", len(worldState), len(wantSections), lines[worldStateIndex].WorldState)
	}
	var modelState struct {
		Model        string `json:"model"`
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal(worldState["model"], &modelState); err != nil {
		t.Fatalf("Unmarshal model world state error = %v", err)
	}
	selectedModelInfo := model.NewBundledModelsManager().GetModelInfo("gpt-5.6-sol", nil)
	if modelState.Model != "gpt-5.6-sol" || modelState.Instructions != session.BaseInstructionsHash(selectedModelInfo.ModelInstructions("")) {
		t.Fatalf("model world state = %#v", modelState)
	}
	var environmentState execEnvironmentWorldState
	if err := json.Unmarshal(worldState["environments"], &environmentState); err != nil {
		t.Fatalf("Unmarshal environment world state error = %v", err)
	}
	if environmentState.Environments["local"].Status != "available" || environmentState.Environments["local"].CWD == "" || environmentState.Filesystem == "" {
		t.Fatalf("environment world state = %#v", environmentState)
	}
	var permissions struct {
		Instructions            string     `json:"instructions"`
		ApprovedCommandPrefixes [][]string `json:"approved_command_prefixes"`
	}
	if err := json.Unmarshal(worldState["permissions"], &permissions); err != nil || permissions.Instructions == "" || permissions.ApprovedCommandPrefixes == nil {
		t.Fatalf("permissions world state = %#v, error = %v", permissions, err)
	}
	usageRecords := rollout.TokenUsageRecords(lines)
	if len(usageRecords) != 1 || usageRecords[0].ThreadID != result.ThreadID ||
		usageRecords[0].TurnID == "" || usageRecords[0].RootTurnID != usageRecords[0].TurnID ||
		usageRecords[0].ResponseID != "resp-1" || usageIndex <= promptUserIndex || countIndex <= usageIndex || completeIndex != countIndex+1 {
		t.Fatalf("token usage record/order = %#v at %d/%d before task complete %d", usageRecords, usageIndex, countIndex, completeIndex)
	}
	wantUsage := protocol.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2}
	if got := execProtocolUsageFromAny(usageRecords[0].Usage); got != wantUsage {
		t.Fatalf("response token usage = %#v, want %#v", got, wantUsage)
	}
	if got := execProtocolUsageFromAny(usageRecords[0].TurnTokenUsage); got != wantUsage {
		t.Fatalf("turn token usage = %#v, want %#v", got, wantUsage)
	}
	if got := execProtocolUsageFromAny(usageRecords[0].ThreadTokenUsage); got != wantUsage {
		t.Fatalf("thread token usage = %#v, want %#v", got, wantUsage)
	}
}

func TestExecInitialWorldStateStoresMarkerFreeHostSkillsBodyLikeRust(t *testing.T) {
	body := "\n## Skills\n### Available skills\n- helper: Helps. (file: skills/helper/SKILL.md)\n"
	raw, err := execInitialWorldState(&Request{}, "gpt-5.6-sol", fixedExecTime(), execWorldStateOptions{
		Instructions: model.BaseInstructions,
		HostSkills:   body,
	})
	if err != nil {
		t.Fatalf("execInitialWorldState() error = %v", err)
	}
	state, err := session.DecodeWorldState(raw)
	if err != nil {
		t.Fatalf("DecodeWorldState() error = %v", err)
	}
	var snapshot struct {
		Body                string `json:"body"`
		IncludeInstructions bool   `json:"includeInstructions"`
	}
	if err := json.Unmarshal(state.HostSkillsCatalog, &snapshot); err != nil {
		t.Fatalf("Unmarshal host skills snapshot error = %v", err)
	}
	if snapshot.Body != body || !snapshot.IncludeInstructions ||
		strings.Contains(snapshot.Body, promptctx.SkillsInstructionsOpenTag) ||
		strings.Contains(snapshot.Body, promptctx.SkillsInstructionsCloseTag) {
		t.Fatalf("host skills snapshot = %#v", snapshot)
	}
}

func TestExecInitialWorldStateStoresPluginInstructionsHashLikeRust(t *testing.T) {
	body := contextfrag.PluginBundledGuidanceBody()
	raw, err := execInitialWorldState(&Request{}, "gpt-5.6-sol", fixedExecTime(), execWorldStateOptions{
		Instructions:       model.BaseInstructions,
		PluginInstructions: body,
	})
	if err != nil {
		t.Fatalf("execInitialWorldState() error = %v", err)
	}
	state, err := session.DecodeWorldState(raw)
	if err != nil {
		t.Fatalf("DecodeWorldState() error = %v", err)
	}
	var snapshot struct {
		Instructions string `json:"instructions"`
		Catalog      bool   `json:"catalog"`
	}
	if err := json.Unmarshal(state.PluginsInstructions, &snapshot); err != nil {
		t.Fatalf("Unmarshal plugin instructions snapshot error = %v", err)
	}
	if snapshot.Instructions != "d3f660b06d428f262fffddce3d2b11f390d8b1da" || snapshot.Catalog {
		t.Fatalf("plugin instructions snapshot = %#v", snapshot)
	}
}

func TestExecInitialWorldStateKeepsEnvironmentClockLocationLikeRust(t *testing.T) {
	local := time.FixedZone("Asia/Hong_Kong", 8*60*60)
	environmentTime := time.Date(2026, 11, 28, 2, 30, 0, 0, local)
	raw, err := execInitialWorldState(&Request{}, "gpt-5.6-sol", environmentTime.UTC(), execWorldStateOptions{
		Instructions:    model.BaseInstructions,
		EnvironmentTime: environmentTime,
	})
	if err != nil {
		t.Fatalf("execInitialWorldState() error = %v", err)
	}
	state, err := session.DecodeWorldState(raw)
	if err != nil {
		t.Fatalf("DecodeWorldState() error = %v", err)
	}
	var snapshot execEnvironmentWorldState
	if err := json.Unmarshal(state.Environments, &snapshot); err != nil {
		t.Fatalf("Unmarshal environment snapshot error = %v", err)
	}
	if snapshot.CurrentDate != "2026-11-28" || snapshot.Timezone != "Asia/Hong_Kong" {
		t.Fatalf("environment snapshot = %#v", snapshot)
	}
}

func TestExecInitialWorldStateSnapshotsApprovedPrefixesOutsideInstructionsHashLikeRust(t *testing.T) {
	baseOptions := execWorldStateOptions{
		Instructions: model.BaseInstructions,
		PermissionOptions: sandbox.PermissionPromptProfileOptions{
			ApprovalPolicy: sandbox.ApprovalOnRequest,
		},
	}
	withoutPrefixes, err := execInitialWorldState(&Request{}, "gpt-5.6-sol", fixedExecTime(), baseOptions)
	if err != nil {
		t.Fatalf("execInitialWorldState() without prefixes error = %v", err)
	}
	baseOptions.PermissionOptions.ApprovedCommandPrefixes = [][]string{{"go", "test"}, {"git", "status"}, {"go", "test"}}
	withPrefixes, err := execInitialWorldState(&Request{}, "gpt-5.6-sol", fixedExecTime(), baseOptions)
	if err != nil {
		t.Fatalf("execInitialWorldState() with prefixes error = %v", err)
	}

	decode := func(raw json.RawMessage) struct {
		Instructions            string     `json:"instructions"`
		ApprovedCommandPrefixes [][]string `json:"approved_command_prefixes"`
	} {
		t.Helper()
		state, decodeErr := session.DecodeWorldState(raw)
		if decodeErr != nil {
			t.Fatalf("DecodeWorldState() error = %v", decodeErr)
		}
		var snapshot struct {
			Instructions            string     `json:"instructions"`
			ApprovedCommandPrefixes [][]string `json:"approved_command_prefixes"`
		}
		if decodeErr := json.Unmarshal(state.PermissionInstructions, &snapshot); decodeErr != nil {
			t.Fatalf("Unmarshal permissions snapshot error = %v", decodeErr)
		}
		return snapshot
	}
	without := decode(withoutPrefixes)
	with := decode(withPrefixes)
	if with.Instructions != without.Instructions {
		t.Fatalf("permissions hash changed with approved prefixes: without=%q with=%q", without.Instructions, with.Instructions)
	}
	want := [][]string{{"git", "status"}, {"go", "test"}}
	if !reflect.DeepEqual(with.ApprovedCommandPrefixes, want) {
		t.Fatalf("approved prefixes = %#v, want %#v", with.ApprovedCommandPrefixes, want)
	}
}

func TestExecEnvironmentAndWorldStateShareRustFilesystemContext(t *testing.T) {
	cwd := t.TempDir()
	profile := sandbox.ReadOnlyPermissionProfile()
	permissions := &config.SandboxPermissionProfileResolution{
		Profile:        &profile,
		WorkspaceRoots: []string{cwd},
	}
	req := &Request{Exec: cli.ExecOptions{Shared: cli.SharedOptions{CWD: cwd}}}
	filesystem, err := execFileSystemContext(req, permissions)
	if err != nil {
		t.Fatalf("execFileSystemContext() error = %v", err)
	}
	for _, want := range []string{
		`<permission_profile type="managed">`,
		`<file_system type="restricted">`,
		`<entry access="read"><special>:root</special></entry>`,
	} {
		if !strings.Contains(filesystem, want) {
			t.Fatalf("filesystem context = %q, want %q", filesystem, want)
		}
	}
	if strings.Contains(filesystem, `permission_profile type="read-only"`) || strings.Contains(filesystem, `network="restricted"`) {
		t.Fatalf("filesystem context kept legacy permission XML: %q", filesystem)
	}

	environmentContext, err := execEnvironmentContext(req, permissions, fixedExecTime(), true, false)
	if err != nil {
		t.Fatalf("execEnvironmentContext() error = %v", err)
	}
	snapshot, err := execEnvironmentWorldStateSnapshot(req, permissions, fixedExecTime(), nil)
	if err != nil {
		t.Fatalf("execEnvironmentWorldStateSnapshot() error = %v", err)
	}
	if snapshot.Filesystem != filesystem {
		t.Fatalf("world-state filesystem = %q, want %q", snapshot.Filesystem, filesystem)
	}
	if !strings.Contains(environmentContext, "  "+filesystem+"\n") {
		t.Fatalf("environment context = %q, want shared filesystem %q", environmentContext, filesystem)
	}
}

func TestExecCollaborationWorldStatePreservesRenderedTrailingNewlineLikeRust(t *testing.T) {
	instructions := "collaborate with the user\n"
	raw := execCollaborationWorldState("gpt-5.6-sol", map[string]any{
		"mode": "default",
		"settings": map[string]any{
			"model":                  "gpt-5.6-sol",
			"developer_instructions": instructions,
		},
	})
	var snapshot struct {
		Mode         string `json:"mode"`
		Model        string `json:"model"`
		Instructions string `json:"instructions"`
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatalf("Unmarshal collaboration snapshot error = %v", err)
	}
	want := session.TextWorldStateFragmentHash(contextfrag.RoleDeveloper, "<collaboration_mode>"+instructions+"</collaboration_mode>")
	if snapshot.Mode != "default" || snapshot.Model != "gpt-5.6-sol" || snapshot.Instructions != want {
		t.Fatalf("collaboration snapshot = %#v, want hash %q", snapshot, want)
	}
}

func TestRunResumeDoesNotRepeatFullWorldStateLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeExecResponseSSE(w, `{"type":"response.created","response":{"id":"resp-1"}}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.done","item":{"id":"msg-1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}}`)
		writeExecResponseSSE(w, `{"type":"response.completed","response":{"id":"resp-1","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
	}))
	defer server.Close()
	runner := NewRunner(home)
	runner.Agent = model.NewResponsesAgentRunner(&model.ResponsesAgentOptions{Provider: &model.APIProvider{BaseURL: server.URL + "/v1"}})
	run := func(request Request) *Result {
		t.Helper()
		var stdout, stderr bytes.Buffer
		result, err := runner.Run(request, strings.NewReader(""), &stdout, &stderr)
		if err != nil {
			t.Fatalf("Run returned error: %v stderr=%q", err, stderr.String())
		}
		return result
	}
	first := run(Request{Exec: cli.ExecOptions{Prompt: "hello", JSON: true}})
	run(Request{Exec: cli.ExecOptions{Subcommand: "resume", Resume: cli.ExecResumeOptions{SessionID: first.ThreadID, Prompt: "again"}, JSON: true}})
	path, err := rollout.FindThreadPath(home, first.ThreadID, false)
	if err != nil {
		t.Fatalf("FindThreadPath error = %v", err)
	}
	lines, parseErrors, err := rollout.Load(path)
	if err != nil || parseErrors != 0 {
		t.Fatalf("Load = %v, parse errors = %d", err, parseErrors)
	}
	fullCount := 0
	for _, line := range lines {
		if line.Type == "world_state" {
			var item struct {
				Full bool `json:"full"`
			}
			if err := json.Unmarshal(line.WorldState, &item); err != nil {
				t.Fatalf("Unmarshal world state error = %v", err)
			}
			if item.Full {
				fullCount++
			}
		}
	}
	if fullCount != 1 {
		t.Fatalf("full world-state checkpoints = %d, want one", fullCount)
	}
	var taskStartedIndexes, settingsIndexes []int
	startupItemsByTurn := map[string]int{}
	for index, line := range lines {
		if line.Type == "event_msg" && strings.Contains(string(line.Payload), `"type":"task_started"`) {
			taskStartedIndexes = append(taskStartedIndexes, index)
		}
		if line.Type == "event_msg" && strings.Contains(string(line.Payload), `"type":"thread_settings_applied"`) {
			settingsIndexes = append(settingsIndexes, index)
		}
		if line.Type == "item" {
			var item map[string]any
			if json.Unmarshal(line.Item, &item) == nil {
				metadata, _ := item["metadata"].(map[string]any)
				turnID := strings.TrimSpace(execStringFromAny(metadata["turnId"]))
				text := execTextFromInputItemContent(item["content"])
				if item["type"] == "additional_tools" || item["role"] == "developer" ||
					(item["role"] == "user" && strings.HasPrefix(strings.TrimSpace(text), "<environment_context>")) {
					startupItemsByTurn[turnID]++
				}
			}
		}
	}
	if len(taskStartedIndexes) != 2 || len(settingsIndexes) != 2 {
		t.Fatalf("task/settings indexes = %#v/%#v, want two of each", taskStartedIndexes, settingsIndexes)
	}
	if settingsIndexes[0] <= taskStartedIndexes[0] || settingsIndexes[0] >= taskStartedIndexes[1] {
		t.Fatalf("fresh settings index = %d, want after first task and before second", settingsIndexes[0])
	}
	if settingsIndexes[1] <= settingsIndexes[0] || settingsIndexes[1] >= taskStartedIndexes[1] {
		t.Fatalf("resume settings/task indexes = %d/%d, want resume settings before second task", settingsIndexes[1], taskStartedIndexes[1])
	}
	var startupCounts []int
	for _, count := range startupItemsByTurn {
		startupCounts = append(startupCounts, count)
	}
	if len(startupCounts) != 1 || startupCounts[0] < 2 {
		t.Fatalf("startup items by turn = %#v, want only the fresh turn", startupItemsByTurn)
	}
}

func TestRunResumeAfterFailedTurnKeepsStartupPrefixOnceLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	fixedNow := time.Date(2026, 11, 28, 12, 34, 56, 0, time.FixedZone("HKT", 8*60*60))
	additionalTools := map[string]any{
		"id": "tools-current", "type": "additional_tools", "role": "developer", "tools": []any{},
	}
	firstAgent := &recordingFailingAgent{err: &model.ResponsesAPIError{
		StatusCode: http.StatusUnauthorized,
		Body:       `{"error":{"message":"Invalid API key provided."}}`,
		URL:        "https://example.test/v1/responses",
	}}
	runner := NewRunner(home)
	runner.Now = func() time.Time { return fixedNow }
	runner.Agent = firstAgent
	firstRequest := Request{
		Root:                   cli.RootOptions{Shared: cli.SharedOptions{Model: "gpt-5.6-sol"}},
		Exec:                   cli.ExecOptions{Prompt: "first prompt", JSON: true},
		AdditionalInstructions: "base developer context",
		HostSkillsInstructions: "\nskill catalog\n",
		CollaborationMode: map[string]any{
			"settings": map[string]any{"developer_instructions": "collaboration context"},
		},
		AdditionalInputItems: []any{additionalTools},
	}
	var firstStdout, firstStderr bytes.Buffer
	_, err := runner.RunContext(context.Background(), &firstRequest, strings.NewReader(""), &firstStdout, &firstStderr)
	if !errors.Is(err, firstAgent.err) {
		t.Fatalf("first RunContext error = %v, want %v", err, firstAgent.err)
	}
	if firstAgent.request == nil {
		t.Fatal("first failed turn did not reach the agent")
	}
	var started protocol.ThreadEvent
	if err := json.Unmarshal(bytes.Split(bytes.TrimSpace(firstStdout.Bytes()), []byte("\n"))[0], &started); err != nil {
		t.Fatalf("decode first thread.started: %v", err)
	}
	if strings.TrimSpace(started.ThreadID) == "" {
		t.Fatalf("thread.started = %#v", started)
	}

	secondAgent := &collectingAgent{message: "second completed"}
	runner.Agent = secondAgent
	secondTools := cloneExecAnyMap(additionalTools)
	secondTools["id"] = "tools-next-turn"
	secondRequest := Request{
		Root: cli.RootOptions{Shared: cli.SharedOptions{Model: "gpt-5.6-sol"}},
		Exec: cli.ExecOptions{
			Subcommand: "resume",
			Resume:     cli.ExecResumeOptions{SessionID: started.ThreadID, Prompt: "second prompt"},
			JSON:       true,
		},
		AdditionalInstructions: "base developer context",
		HostSkillsInstructions: "\nskill catalog\n",
		CollaborationMode: map[string]any{
			"settings": map[string]any{"developer_instructions": "collaboration context"},
		},
		AdditionalInputItems: []any{secondTools},
	}
	var secondStdout, secondStderr bytes.Buffer
	if _, err := runner.RunContext(context.Background(), &secondRequest, strings.NewReader(""), &secondStdout, &secondStderr); err != nil {
		t.Fatalf("resume RunContext returned error: %v stderr=%q", err, secondStderr.String())
	}
	var mainRequest *model.AgentRequest
	for index := range secondAgent.requests {
		candidate := &secondAgent.requests[index]
		if candidate.Prompt == "second prompt" {
			mainRequest = candidate
			break
		}
	}
	if mainRequest == nil {
		t.Fatalf("resume did not reach the agent with the second prompt: %#v", secondAgent.requests)
	}

	counts := map[string]int{"second_user": 1}
	for _, value := range mainRequest.InputItems {
		encoded, marshalErr := json.Marshal(value)
		if marshalErr != nil {
			t.Fatalf("marshal input item: %v", marshalErr)
		}
		var item map[string]any
		if err := json.Unmarshal(encoded, &item); err != nil {
			t.Fatalf("decode input item: %v", err)
		}
		itemType := execStringFromAny(item["type"])
		role := execStringFromAny(item["role"])
		text := execTextFromInputItemContent(item["content"])
		if itemType == "additional_tools" {
			counts["additional_tools"]++
		}
		if role == "developer" && strings.Contains(text, "base developer context") {
			counts["developer_context"]++
		}
		if role == "developer" && strings.Contains(text, "<skills_instructions>") {
			counts["skills"]++
		}
		if role == "developer" && strings.Contains(text, "<permissions instructions>") {
			counts["permissions"]++
		}
		if role == "developer" && strings.Contains(text, "collaboration context") {
			counts["collaboration"]++
		}
		if role == "user" && strings.HasPrefix(strings.TrimSpace(text), "<environment_context>") {
			counts["environment"]++
		}
		if role == "user" && strings.Contains(text, "first prompt") {
			counts["first_user"]++
		}
	}
	want := map[string]int{
		"additional_tools":  1,
		"developer_context": 1,
		"skills":            1,
		"permissions":       1,
		"collaboration":     1,
		"environment":       1,
		"first_user":        1,
		"second_user":       1,
	}
	if !reflect.DeepEqual(counts, want) {
		t.Fatalf("resume input counts = %#v, want %#v\nitems=%#v", counts, want, mainRequest.InputItems)
	}
}

func TestRunResumePersistsWorldStatePatchBeforeTurnContextLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeExecResponseSSE(w, `{"type":"response.created","response":{"id":"resp-1"}}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.done","item":{"id":"msg-1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}}`)
		writeExecResponseSSE(w, `{"type":"response.completed","response":{"id":"resp-1","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
	}))
	defer server.Close()
	runner := NewRunner(home)
	runner.Agent = model.NewResponsesAgentRunner(&model.ResponsesAgentOptions{Provider: &model.APIProvider{BaseURL: server.URL + "/v1"}})
	run := func(request Request) *Result {
		t.Helper()
		var stdout, stderr bytes.Buffer
		result, err := runner.Run(request, strings.NewReader(""), &stdout, &stderr)
		if err != nil {
			t.Fatalf("Run returned error: %v stderr=%q", err, stderr.String())
		}
		return result
	}
	first := run(Request{
		Root: cli.RootOptions{Shared: cli.SharedOptions{Model: "gpt-5.6-sol"}},
		Exec: cli.ExecOptions{Prompt: "hello", JSON: true},
	})
	run(Request{
		Root: cli.RootOptions{Shared: cli.SharedOptions{Model: "gpt-6-astra"}},
		Exec: cli.ExecOptions{Subcommand: "resume", Resume: cli.ExecResumeOptions{SessionID: first.ThreadID, Prompt: "again"}, JSON: true},
	})

	path, err := rollout.FindThreadPath(home, first.ThreadID, false)
	if err != nil {
		t.Fatalf("FindThreadPath error = %v", err)
	}
	lines, parseErrors, err := rollout.Load(path)
	if err != nil || parseErrors != 0 {
		t.Fatalf("Load = %v, parse errors = %d", err, parseErrors)
	}
	var worldIndexes, contextIndexes []int
	var worldItems []struct {
		Full  bool                       `json:"full"`
		State map[string]json.RawMessage `json:"state"`
	}
	for index, line := range lines {
		switch line.Type {
		case "world_state":
			worldIndexes = append(worldIndexes, index)
			var item struct {
				Full  bool                       `json:"full"`
				State map[string]json.RawMessage `json:"state"`
			}
			if err := json.Unmarshal(line.WorldState, &item); err != nil {
				t.Fatalf("Unmarshal world state error = %v", err)
			}
			worldItems = append(worldItems, item)
		case "turn_context":
			contextIndexes = append(contextIndexes, index)
		}
	}
	if len(worldItems) != 2 || !worldItems[0].Full || worldItems[1].Full {
		t.Fatalf("world-state items = %#v, want full then patch", worldItems)
	}
	if len(contextIndexes) != 2 || worldIndexes[0] >= contextIndexes[0] || worldIndexes[1] >= contextIndexes[1] || worldIndexes[1] <= contextIndexes[0] {
		t.Fatalf("world/context indexes = %#v/%#v, want each world state before its turn context", worldIndexes, contextIndexes)
	}
	var modelPatch struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(worldItems[1].State["model"], &modelPatch); err != nil || modelPatch.Model != "gpt-6-astra" {
		t.Fatalf("model patch = %#v, error = %v", modelPatch, err)
	}
	record := loadSessionRecord(t, home, first.ThreadID)
	latest, err := session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		t.Fatalf("DecodeWorldState() error = %v", err)
	}
	var latestModel struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(latest.Model, &latestModel); err != nil || latestModel.Model != "gpt-6-astra" {
		t.Fatalf("latest model baseline = %#v, error = %v", latestModel, err)
	}
}

func TestAppendExecTokenUsageRecordsAccumulatesAndPrecedesTurnComplete(t *testing.T) {
	home := t.TempDir()
	runner := NewRunner(home)
	now := fixedExecTime()
	record := &session.Record{
		ID:        "thread-usage",
		SessionID: "session-usage",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata: session.Metadata{
			CWD:           t.TempDir(),
			Model:         "gpt-5.6-sol",
			ModelProvider: "hlp",
			HistoryMode:   "paginated",
		},
	}
	if err := runner.createExecRollout(record, now); err != nil {
		t.Fatalf("createExecRollout error = %v", err)
	}
	first := &model.AgentResponse{
		ResponseID: "resp-1",
		Usage: model.AgentUsage{
			InputTokens: 10, CachedInputTokens: 4, OutputTokens: 2, ReasoningOutputTokens: 1, TotalTokens: 12,
		},
	}
	second := &model.AgentResponse{
		ResponseID: "resp-2",
		Usage: model.AgentUsage{
			InputTokens: 20, CachedInputTokens: 5, CacheWriteInputTokens: 3, OutputTokens: 4, ReasoningOutputTokens: 2, TotalTokens: 24,
		},
		ReasoningIncluded: boolPointer(true),
		RateLimits: []model.ResponsesRateLimitSnapshot{{
			LimitID: "codex",
			Primary: &model.ResponsesRateLimitWindow{UsedPercent: 12.5},
		}},
	}
	result := &turn.AgentLoopResult{
		Response:  second,
		Responses: []*model.AgentResponse{first, second},
		Usage: model.AgentUsage{
			InputTokens: 30, CachedInputTokens: 9, CacheWriteInputTokens: 3, OutputTokens: 6, ReasoningOutputTokens: 3, TotalTokens: 36,
		},
	}
	threadUsage := &protocol.ThreadTokenUsage{Total: protocol.Usage{
		InputTokens: 130, CachedInputTokens: 39, CacheWriteInputTokens: 13, OutputTokens: 56, ReasoningOutputTokens: 8, TotalTokens: 186,
	}}
	if err := runner.appendExecTokenUsageRecords(record, "turn-usage", result, threadUsage, now); err != nil {
		t.Fatalf("appendExecTokenUsageRecords error = %v", err)
	}
	if err := runner.appendExecTurnComplete(record, "turn-usage", "", false, now); err != nil {
		t.Fatalf("appendExecTurnComplete error = %v", err)
	}
	path, err := rollout.FindThreadPath(home, string(record.ID), false)
	if err != nil {
		t.Fatalf("FindThreadPath error = %v", err)
	}
	lines, parseErrors, err := rollout.Load(path)
	if err != nil || parseErrors != 0 {
		t.Fatalf("Load = %v, parse errors = %d", err, parseErrors)
	}
	records := rollout.TokenUsageRecords(lines)
	if len(records) != 2 {
		t.Fatalf("token usage records = %#v, want two", records)
	}
	assertUsage := func(label string, got map[string]any, want protocol.Usage) {
		t.Helper()
		if parsed := execProtocolUsageFromAny(got); parsed != want {
			t.Fatalf("%s = %#v, want %#v", label, parsed, want)
		}
	}
	assertUsage("first usage", records[0].Usage, protocolUsageFromAgentUsage(first.Usage))
	assertUsage("first turn usage", records[0].TurnTokenUsage, protocolUsageFromAgentUsage(first.Usage))
	assertUsage("first thread usage", records[0].ThreadTokenUsage, protocol.Usage{
		InputTokens: 110, CachedInputTokens: 34, CacheWriteInputTokens: 10, OutputTokens: 52, ReasoningOutputTokens: 6, TotalTokens: 162,
	})
	assertUsage("second turn usage", records[1].TurnTokenUsage, protocolUsageFromAgentUsage(result.Usage))
	assertUsage("second thread usage", records[1].ThreadTokenUsage, threadUsage.Total)
	if records[0].ThreadID != "thread-usage" || records[0].TurnID != "turn-usage" ||
		records[0].SessionID != "session-usage" || records[0].RootTurnID != "turn-usage" ||
		records[0].ResponseID != "resp-1" || records[1].ResponseID != "resp-2" {
		t.Fatalf("token usage attribution = %#v", records)
	}
	usageIndex, countIndex, completeIndex := -1, -1, -1
	countLines := []rollout.Line{}
	for index := range lines {
		if lines[index].Type == "token_usage_record" {
			usageIndex = index
		}
		if lines[index].Type == "event_msg" && strings.Contains(string(lines[index].Payload), `"type":"token_count"`) {
			countIndex = index
			countLines = append(countLines, lines[index])
		}
		if lines[index].Type == "event_msg" && strings.Contains(string(lines[index].Payload), `"type":"task_complete"`) {
			completeIndex = index
		}
	}
	if len(countLines) != 2 || usageIndex < 0 || countIndex <= usageIndex || completeIndex != countIndex+1 {
		t.Fatalf("usage/count/turn-complete indexes = %d/%d/%d; count lines=%d lines=%#v", usageIndex, countIndex, completeIndex, len(countLines), lines)
	}
	var countPayload struct {
		Info       map[string]any `json:"info"`
		RateLimits map[string]any `json:"rate_limits"`
	}
	if err := json.Unmarshal(countLines[1].Payload, &countPayload); err != nil {
		t.Fatalf("Unmarshal token count error = %v", err)
	}
	assertUsage("token count total", countPayload.Info["total_token_usage"].(map[string]any), threadUsage.Total)
	assertUsage("token count last", countPayload.Info["last_token_usage"].(map[string]any), protocolUsageFromAgentUsage(second.Usage))
	if countPayload.Info["last_usage_includes_reasoning"] != true || countPayload.RateLimits["limit_id"] != "codex" {
		t.Fatalf("token count info/rate limits = %#v / %#v", countPayload.Info, countPayload.RateLimits)
	}
}

func TestAppendExecRolloutInterleavesResponseUsageLikeRust(t *testing.T) {
	home := t.TempDir()
	runner := NewRunner(home)
	now := fixedExecTime()
	record := &session.Record{
		ID: "thread-response-usage", SessionID: "session-response-usage", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-5.6-sol", ModelProvider: "hlp", HistoryMode: "paginated"},
	}
	if err := runner.createExecRollout(record, now); err != nil {
		t.Fatal(err)
	}
	responses := []*model.AgentResponse{
		{ResponseID: "resp-tool", Usage: model.AgentUsage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12}},
		{ResponseID: "resp-answer", Usage: model.AgentUsage{InputTokens: 20, OutputTokens: 4, TotalTokens: 24}},
	}
	items := []session.Item{
		{ID: "tool-call", Type: "custom_tool_call", Name: "exec", CallID: "call-1", ResponseID: "resp-tool", Raw: json.RawMessage(`{"id":"tool-call","type":"custom_tool_call","call_id":"call-1","name":"exec","input":"text(r);"}`), Metadata: map[string]any{"turnId": "turn-1"}},
		{ID: "nested-command", Type: "commandExecution", Metadata: map[string]any{"turnId": "turn-1", "outerCallId": "call-1"}},
		{ID: "tool-output", Type: "custom_tool_call_output", CallID: "call-1", Text: "ok", Raw: json.RawMessage(`{"type":"custom_tool_call_output","call_id":"call-1","output":"ok"}`), Metadata: map[string]any{"turnId": "turn-1", "responseId": "resp-tool"}},
		{ID: "answer", Type: "agent_message", Role: "assistant", Text: "done", ResponseID: "resp-answer", Raw: json.RawMessage(`{"id":"answer","type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}`), Metadata: map[string]any{"turnId": "turn-1"}},
	}
	result := &turn.AgentLoopResult{Response: responses[1], Responses: responses}
	threadUsage := &protocol.ThreadTokenUsage{Total: protocol.Usage{InputTokens: 30, OutputTokens: 6, TotalTokens: 36}}
	if err := runner.appendExecRolloutWithTokenUsage(record, "turn-1", items, result, threadUsage, now); err != nil {
		t.Fatal(err)
	}
	path, err := rollout.FindThreadPath(home, string(record.ID), false)
	if err != nil {
		t.Fatal(err)
	}
	lines, parseErrors, err := rollout.Load(path)
	if err != nil || parseErrors != 0 {
		t.Fatalf("Load() error = %v, parse errors = %d", err, parseErrors)
	}
	var got []string
	for i := range lines {
		switch lines[i].Type {
		case "token_usage_record":
			got = append(got, "token_usage_record")
		case "response_item", "event_msg":
			var payload struct {
				Type string `json:"type"`
				Item struct {
					Type string `json:"type"`
				} `json:"item"`
			}
			if json.Unmarshal(lines[i].Payload, &payload) == nil {
				if payload.Type == "item_completed" {
					got = append(got, payload.Item.Type)
				} else if payload.Type == "custom_tool_call" || payload.Type == "custom_tool_call_output" || payload.Type == "message" || payload.Type == "token_count" {
					got = append(got, payload.Type)
				}
			}
		}
	}
	want := []string{"token_usage_record", "CommandExecution", "DynamicToolCall", "token_count", "AgentMessage", "token_usage_record", "token_count"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rollout order = %#v, want %#v", got, want)
	}
}

func TestRunResumePersistsExistingHistoryMode(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	base := &session.Record{
		ID:        "thread-mode",
		SessionID: "thread-mode",
		CreatedAt: fixedExecTime(),
		UpdatedAt: fixedExecTime(),
		RecencyAt: fixedExecTime(),
		Metadata:  session.Metadata{Model: "gpt-5.4", ModelProvider: model.OpenAIProviderID, HistoryMode: "paginated"},
		Items:     []session.Item{{ID: "u", Type: "message", Role: "user", Text: "history", CreatedAt: fixedExecTime()}},
	}
	if err := session.NewStore(filepath.Join(home, "sessions")).Save(base); err != nil {
		t.Fatalf("Save session returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &staticResponseAgent{response: &model.AgentResponse{
		Message: "ok",
		Items:   []model.AgentItem{{ID: "msg-1", Type: "agent_message", Text: "ok"}},
		Usage:   model.AgentUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
	}}
	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{Exec: cli.ExecOptions{
		Subcommand: "resume",
		Resume:     cli.ExecResumeOptions{SessionID: "thread-mode", Prompt: "continue"},
		JSON:       true,
	}}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q", err, stderr.String())
	}
	reloaded := loadSessionRecord(t, home, "thread-mode")
	if reloaded.Metadata.HistoryMode != "paginated" {
		t.Fatalf("history mode = %q, want paginated preserved", reloaded.Metadata.HistoryMode)
	}
}

func TestExecPersistedHistoryModeMatchesRust(t *testing.T) {
	if got := execPersistedHistoryMode(nil, true); got != "paginated" {
		t.Fatalf("fresh session history mode = %q, want paginated (Rust #38774)", got)
	}
	if got := execPersistedHistoryMode(&session.Record{}, false); got != "paginated" {
		t.Fatalf("reserved empty thread history mode = %q, want paginated", got)
	}
	legacy := &session.Record{Items: []session.Item{{ID: "old", Type: "message", Role: "user", Text: "history"}}}
	if got := execPersistedHistoryMode(legacy, false); got != "legacy" {
		t.Fatalf("legacy-imported session history mode = %q, want legacy preserved", got)
	}
	if got := execPersistedHistoryMode(&session.Record{Metadata: session.Metadata{HistoryMode: "paginated"}}, false); got != "paginated" {
		t.Fatalf("existing paginated history mode = %q, want paginated preserved", got)
	}
	if got := execPersistedHistoryMode(&session.Record{Metadata: session.Metadata{HistoryMode: "all"}}, false); got != "legacy" {
		t.Fatalf("invalid history mode = %q, want legacy fallback", got)
	}
}

func TestExecResumeHasDurableHistoryDistinguishesReservedThreadLikeRust(t *testing.T) {
	if execResumeHasDurableHistory(nil) {
		t.Fatal("nil resume reported durable history")
	}
	reserved := &execResumeContext{Record: &session.Record{Metadata: session.Metadata{HistoryMode: "paginated"}}}
	if execResumeHasDurableHistory(reserved) {
		t.Fatal("reserved empty embedded-TUI thread reported durable history")
	}
	withItems := &execResumeContext{Record: &session.Record{Items: []session.Item{{Type: "message", Role: "user", Text: "history"}}}}
	if !execResumeHasDurableHistory(withItems) {
		t.Fatal("resume with persisted items did not report durable history")
	}
	withTurns := &execResumeContext{Record: &session.Record{Metadata: session.Metadata{RolloutTurns: []session.TurnSnapshot{{ID: "turn-1", Status: "completed"}}}}}
	if !execResumeHasDurableHistory(withTurns) {
		t.Fatal("resume with persisted turn did not report durable history")
	}
}

func TestRemoveExecStartupDuplicatesKeepsCurrentPrefixOnceLikeRust(t *testing.T) {
	additionalTools := map[string]any{
		"id": "current-tools", "type": "additional_tools", "role": "developer", "tools": []any{},
	}
	developer := map[string]any{
		"id": "current-developer", "type": "message", "role": "developer",
		"content": []any{map[string]any{"type": "input_text", "text": "current context"}},
	}
	environment := map[string]any{
		"type": "message", "role": "user",
		"content": []any{map[string]any{"type": "input_text", "text": "<environment_context>same</environment_context>"}},
	}
	user := map[string]any{
		"type": "message", "role": "user",
		"content": []any{map[string]any{"type": "input_text", "text": "first prompt"}},
	}
	changed := map[string]any{
		"type": "message", "role": "developer",
		"content": []any{map[string]any{"type": "input_text", "text": "older changed context"}},
	}

	historicalTools := cloneExecAnyMap(additionalTools)
	historicalTools["id"] = "historical-tools"
	historicalDeveloper := cloneExecAnyMap(developer)
	historicalDeveloper["id"] = "historical-developer"
	historicalDeveloper = appendExecDeferredToolsContext([]any{historicalDeveloper}, map[string]string{"mcp__node_repl": "runtime"}, contextfrag.DeferredNamespacesWithDescriptions)[0].(map[string]any)
	got := removeExecStartupDuplicates(
		[]any{additionalTools, developer, environment},
		[]any{historicalTools, historicalDeveloper, environment, user, changed},
	)
	want := []any{user, changed}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("deduplicated history = %#v, want %#v", got, want)
	}
	if got := removeExecHistoricalToolDeclarations([]any{historicalTools, user}); !reflect.DeepEqual(got, []any{user}) {
		t.Fatalf("history without tool declarations = %#v, want user item", got)
	}
	if got := removeExecDeveloperMessageText([]any{historicalDeveloper, user}, "current context"); !reflect.DeepEqual(got, []any{user}) {
		t.Fatalf("history without base developer = %#v, want user item", got)
	}
}

func TestRunContextWindowExceededMarksResumeForNextPreTurnCompact(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	record := &session.Record{ID: "thread-overflow", SessionID: "thread-overflow", CreatedAt: fixedExecTime(), UpdatedAt: fixedExecTime(), RecencyAt: fixedExecTime(), Metadata: session.Metadata{Model: "gpt-5.4", ModelProvider: model.OpenAIProviderID}, Items: []session.Item{{ID: "u", Type: "message", Role: "user", Text: "history", CreatedAt: fixedExecTime()}}}
	if err := session.NewStore(filepath.Join(home, "sessions")).Save(record); err != nil {
		t.Fatalf("Save session returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &failingAgent{err: &codexapi.APIError{Kind: codexapi.ErrorContextWindowExceeded, Status: http.StatusBadRequest}}
	_, err := runner.Run(Request{Exec: cli.ExecOptions{Subcommand: "resume", Resume: cli.ExecResumeOptions{SessionID: "thread-overflow", Prompt: "continue"}}}, strings.NewReader(""), io.Discard, io.Discard)
	if err == nil {
		t.Fatal("Run returned nil error")
	}
	reloaded := loadSessionRecord(t, home, "thread-overflow")
	if !execStoredContextWindowRequired(reloaded.Metadata.Extra) {
		t.Fatalf("token status = %#v", reloaded.Metadata.Extra["token_status"])
	}
}

func TestRunJSONEmitsLegacyFeatureDeprecationBeforeTurnStarted(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte("[features]\nweb_search_request = true\n"), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}
	var stdout, stderr bytes.Buffer
	_, err := NewLocalRunner(home).Run(Request{
		Exec: cli.ExecOptions{Prompt: "hello", JSON: true},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q", err, stderr.String())
	}
	events := decodeExecJSONLines(t, stdout.String())
	wantTypes := "thread.started,item.completed,turn.started,item.completed,item.completed,turn.completed"
	if got := strings.Join(execEventTypes(events), ","); got != wantTypes {
		t.Fatalf("event types = %q, want %q", got, wantTypes)
	}
	if events[1].Item == nil || events[1].Item.ID != "item_0" || events[1].Item.Type != "error" {
		t.Fatalf("deprecation item = %#v", events[1].Item)
	}
	wantMessage := "`[features].web_search_request` is deprecated because web search is enabled by default. (Set `web_search` to `\"live\"`, `\"indexed\"`, `\"cached\"`, or `\"disabled\"` at the top level (or under a profile) in config.toml if you want to override it.)"
	if events[1].Item.Message != wantMessage {
		t.Fatalf("deprecation message = %q, want %q", events[1].Item.Message, wantMessage)
	}
}

func TestRunJSONRustPromptStdinGolden(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	agent := &recordingAgent{message: "fixture hello"}
	runner := NewRunner(home)
	runner.Agent = agent

	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Prompt: "Summarize this concisely",
			JSON:   true,
		},
	}, strings.NewReader("my output\n"), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	wantPrompt := "Summarize this concisely\n\n<stdin>\nmy output\n</stdin>"
	if result.Prompt != wantPrompt || agent.request == nil || agent.request.Prompt != wantPrompt {
		t.Fatalf("prompt result=%q agent=%#v want %q", result.Prompt, agent.request, wantPrompt)
	}
	events := decodeExecJSONLines(t, stdout.String())
	if got := execEventTypes(events); strings.Join(got, ",") != "thread.started,turn.started,item.completed,item.completed,turn.completed" {
		t.Fatalf("event types = %#v stdout=%q", got, stdout.String())
	}
	if events[3].Item == nil || events[3].Item.Type != "agent_message" || events[3].Item.Text != "fixture hello" {
		t.Fatalf("agent message event = %#v", events[3])
	}
	if events[4].Usage == nil || events[4].Usage.InputTokens != 2 || events[4].Usage.OutputTokens != 3 {
		t.Fatalf("turn completed usage = %#v", events[4].Usage)
	}
}

func TestExecDefaultRouterUsesStandaloneCodeModePolicy(t *testing.T) {
	for _, testCase := range []struct {
		name            string
		toolMode        string
		disableFallback bool
		wantExec        bool
		wantDirect      bool
		warningCause    string
		warningBehavior string
	}{
		{name: "optional-falls-back-to-direct", toolMode: model.ToolModeCodeMode, wantDirect: true, warningCause: "code-mode host is disabled", warningBehavior: "Falling back to direct tools"},
		{name: "code-mode-only-fails-closed", toolMode: model.ToolModeCodeModeOnly, wantExec: true, warningCause: "code-mode host is disabled", warningBehavior: "Code mode will fail closed"},
		{name: "disabled-fallback-fails-closed", toolMode: model.ToolModeCodeMode, disableFallback: true, wantExec: true, warningCause: "failed to spawn code-mode host", warningBehavior: "Code mode will fail closed"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			agent := &recordingAgent{message: "done"}
			collector := &execStreamEventCollector{}
			runner := NewRunner(t.TempDir())
			_, err := runner.runAgentTurn(context.Background(), &Request{}, agent, &agentRunConfig{
				Prompt:                  "run",
				Model:                   "test-model",
				ToolMode:                testCase.toolMode,
				DisableCodeModeFallback: testCase.disableFallback,
				StreamEvents:            collector,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := agentRequestToolsContainResponsesTool(agent.request, "custom", tool.CodeModeExecToolName); got != testCase.wantExec {
				t.Fatalf("exec visible = %t, want %t; tools = %#v", got, testCase.wantExec, agent.request.Tools)
			}
			if got := agentRequestToolsContainPlainFunction(agent.request, tool.DefaultShellCommandToolName); got != testCase.wantDirect {
				t.Fatalf("direct shell visible = %t, want %t; tools = %#v", got, testCase.wantDirect, agent.request.Tools)
			}
			events := collector.Events()
			if len(events) != 1 || events[0].Item == nil || events[0].Item.Type != "error" ||
				!strings.Contains(events[0].Item.Message, testCase.warningCause) ||
				!strings.Contains(events[0].Item.Message, testCase.warningBehavior) {
				t.Fatalf("warning events = %#v", events)
			}
		})
	}
}

func TestExecEmptyToolModeResolvesToDirectLikeRust(t *testing.T) {
	// Custom providers such as DeepSeek have no tool_mode in model metadata.
	// The exec path must resolve that to direct mode instead of exposing the
	// code-mode exec freeform tool, which those providers reject with a 400.
	agent := &recordingAgent{message: "done"}
	collector := &execStreamEventCollector{}
	runner := NewRunner(t.TempDir())
	_, err := runner.runAgentTurn(context.Background(), &Request{}, agent, &agentRunConfig{
		Prompt:       "run",
		Model:        "deepseek-v4-flash",
		ToolMode:     "",
		StreamEvents: collector,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := agentRequestToolsContainResponsesTool(agent.request, "custom", tool.CodeModeExecToolName); got {
		t.Fatalf("code-mode exec visible for unset tool mode: %#v", agent.request.Tools)
	}
	if got := agentRequestToolsContainPlainFunction(agent.request, tool.DefaultShellCommandToolName); !got {
		t.Fatalf("direct shell tool missing: %#v", agent.request.Tools)
	}
	if events := collector.Events(); len(events) != 0 {
		t.Fatalf("unexpected warning events for direct mode: %#v", events)
	}
}

// TestReasoningTextMatchesRust mirrors Rust's reasoning_text vectors: the raw
// content is used when enabled and non-empty, otherwise the summary.
func TestReasoningTextMatchesRust(t *testing.T) {
	text, ok := reasoningText([]string{"summary"}, []string{"raw"}, false)
	if !ok || text != "summary" {
		t.Fatalf("hidden raw reasoning = %q, ok=%v, want summary", text, ok)
	}
	text, ok = reasoningText([]string{"summary"}, []string{"raw"}, true)
	if !ok || text != "raw" {
		t.Fatalf("shown raw reasoning = %q, ok=%v, want raw", text, ok)
	}
	text, ok = reasoningText([]string{"a", "b"}, nil, true)
	if !ok || text != "a\nb" {
		t.Fatalf("summary join = %q, ok=%v", text, ok)
	}
	if _, ok := reasoningText(nil, nil, true); ok {
		t.Fatal("empty reasoning must not render")
	}
}

// TestExecHumanRendererRendersReasoningLikeRust covers reasoning item rendering
// and the hide_agent_reasoning gate.
func TestExecHumanRendererRendersReasoningLikeRust(t *testing.T) {
	item := protocol.ThreadItem{ID: "r1", Type: "reasoning", Summary: []string{"thinking"}, Content: []string{"raw thinking"}}

	var hidden bytes.Buffer
	newExecHumanRendererWithReasoning(&hidden, "never", false, false).HandleEvent(protocol.ItemCompleted(item))
	if hidden.String() != "" {
		t.Fatalf("hidden reasoning rendered: %q", hidden.String())
	}

	var dimmed bytes.Buffer
	newExecHumanRendererWithReasoning(&dimmed, "never", true, false).HandleEvent(protocol.ItemCompleted(item))
	if got := dimmed.String(); got != "thinking\n" {
		t.Fatalf("summary reasoning output = %q", got)
	}

	var raw bytes.Buffer
	newExecHumanRendererWithReasoning(&raw, "never", true, true).HandleEvent(protocol.ItemCompleted(item))
	if got := raw.String(); got != "raw thinking\n" {
		t.Fatalf("raw reasoning output = %q", got)
	}

	var empty bytes.Buffer
	newExecHumanRendererWithReasoning(&empty, "never", true, false).HandleEvent(protocol.ItemCompleted(protocol.ThreadItem{ID: "r2", Type: "reasoning"}))
	if empty.String() != "" {
		t.Fatalf("empty reasoning rendered: %q", empty.String())
	}
}

func TestExecHumanRendererRendersRuntimeWarningLikeRust(t *testing.T) {
	var stderr bytes.Buffer
	renderer := newExecHumanRenderer(&stderr, "never")
	renderer.HandleEvent(protocol.ItemCompleted(protocol.ErrorItem("warning-1", "host missing")))
	if got := stderr.String(); got != "warning: host missing\n" {
		t.Fatalf("warning output = %q", got)
	}
}

func TestRunJSONRustToolCallGolden(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "tool says hi"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &toolLoopRecordingAgent{}
	runner.ToolRouter = tool.NewRouter(registry)

	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Prompt: "use echo",
			JSON:   true,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	events := decodeExecJSONLines(t, stdout.String())
	want := []string{"thread.started", "turn.started", "item.completed", "item.completed", "turn.completed"}
	if got := execEventTypes(events); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("event types = %#v, want %#v stdout=%q", got, want, stdout.String())
	}
	if events[2].Item == nil || events[2].Item.Type != "tool_call" || events[2].Item.Tool != "echo" {
		t.Fatalf("tool call completed = %#v", events[2])
	}
	if strings.Contains(stdout.String(), "tool says hi") || strings.Contains(stdout.String(), "call-1") {
		t.Fatalf("JSONL exposed raw tool output or call ID: %s", stdout.String())
	}
}

func TestRunJSONCodeModeLegacyShellCommandEmitsLifecycleBeforeSingleFinal(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{
		Name:     tool.PlainName(tool.DefaultShellCommandToolName),
		Exposure: tool.ExposureHidden,
	}, func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{
			CallID:   invocation.CallID,
			ToolName: invocation.ToolName,
			Success:  false,
			Body:     "curl: (6) Could not resolve host: sdk-weather.invalid",
			Data:     map[string]any{"exit_code": 1},
		}, nil
	})); err != nil {
		t.Fatalf("register shell_command: %v", err)
	}
	codeModeExec, codeModeWait := tool.NewCodeModeExecutors(registry, tool.PlainName(tool.DefaultShellCommandToolName))
	if err := registry.Register(codeModeExec); err != nil {
		t.Fatalf("register code-mode exec: %v", err)
	}
	if err := registry.Register(codeModeWait); err != nil {
		t.Fatalf("register code-mode wait: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &codeModeLegacyShellLoopAgent{}
	runner.ToolRouter = tool.NewRouter(registry)

	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{Prompt: "tell me today's weather in Yunnan", JSON: true},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	events := decodeExecJSONLines(t, stdout.String())
	commandStarted, commandCompleted, finalCompleted, turnCompleted := -1, -1, -1, -1
	codeStarted, codeCompleted := -1, -1
	commandID := ""
	codeID := ""
	commandStarts, commandCompletions, finalCompletions := 0, 0, 0
	for i := range events {
		event := events[i]
		if event.Type == "turn.completed" {
			turnCompleted = i
		}
		if event.Item == nil {
			continue
		}
		switch {
		case event.Item.Type == "tool_call" && event.Item.Tool == "exec" && event.Type == "item.started":
			if codeStarted >= 0 {
				t.Fatal("duplicate Code Mode start")
			}
			codeStarted, codeID = i, event.Item.ID
		case event.Item.Type == "tool_call" && event.Item.Tool == "exec" && event.Type == "item.completed":
			if codeCompleted >= 0 || event.Item.ID != codeID {
				t.Fatalf("Code Mode completion = %#v, started ID = %q", event.Item, codeID)
			}
			codeCompleted = i
		case event.Item.Type == "command_execution" && event.Type == "item.started":
			commandStarts++
			commandStarted = i
			commandID = event.Item.ID
		case event.Item.Type == "command_execution" && event.Type == "item.completed":
			commandCompletions++
			commandCompleted = i
			if event.Item.ID != commandID || event.Item.Status != "failed" || event.Item.ExitCode == nil || *event.Item.ExitCode != 1 {
				t.Fatalf("command completion = %#v, started ID = %q", event.Item, commandID)
			}
		case event.Item.Type == "agent_message" && event.Item.Text == "Weather lookup failed once; no duplicate final.":
			finalCompletions++
			finalCompleted = i
		}
	}
	if commandStarts != 1 || commandCompletions != 1 || finalCompletions != 1 {
		t.Fatalf("lifecycle counts: command started=%d completed=%d final=%d events=%#v", commandStarts, commandCompletions, finalCompletions, events)
	}
	if commandStarted < 0 || commandCompleted <= commandStarted || finalCompleted <= commandCompleted || turnCompleted <= finalCompleted {
		t.Fatalf("event order: command started=%d completed=%d final=%d turn completed=%d events=%#v", commandStarted, commandCompleted, finalCompleted, turnCompleted, events)
	}
	if codeStarted < 0 || codeStarted >= commandStarted || codeCompleted <= commandCompleted || codeCompleted >= finalCompleted {
		t.Fatalf("Code Mode lifecycle did not enclose the delegated command: start=%d end=%d events=%#v", codeStarted, codeCompleted, events)
	}
}

func TestRunJSONCodeModeLegacyShellCommandFailureCanRecoverBeforeSingleFinal(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	registry := tool.NewRegistry()
	var calls int
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{
		Name:     tool.PlainName(tool.DefaultShellCommandToolName),
		Exposure: tool.ExposureHidden,
	}, func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		calls++
		if calls == 1 {
			return &tool.Output{
				CallID: invocation.CallID, ToolName: invocation.ToolName, Success: true,
				Body: "Process exited with code 1\nOutput:\ncontrolled failure",
				Data: map[string]any{"exit_code": 1, "timed_out": false},
			}, nil
		}
		return &tool.Output{
			CallID: invocation.CallID, ToolName: invocation.ToolName, Success: true,
			Body: "Process exited with code 0\nOutput:\nRECOVERY_OK\n",
			Data: map[string]any{"exit_code": 0, "timed_out": false},
		}, nil
	})); err != nil {
		t.Fatalf("register shell_command: %v", err)
	}
	codeModeExec, codeModeWait := tool.NewCodeModeExecutors(registry, tool.PlainName(tool.DefaultShellCommandToolName))
	if err := registry.Register(codeModeExec); err != nil {
		t.Fatalf("register code-mode exec: %v", err)
	}
	if err := registry.Register(codeModeWait); err != nil {
		t.Fatalf("register code-mode wait: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &codeModeLegacyShellRecoveryAgent{}
	runner.ToolRouter = tool.NewRouter(registry)

	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{Prompt: "recover from a failed nested command", JSON: true},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	events := decodeExecJSONLines(t, stdout.String())
	commandIDs := []string{}
	commandStarted := map[string]int{}
	commandCompleted := map[string]int{}
	exitCodes := []int{}
	finalCompletions := 0
	finalIndex, lastCommandIndex, turnCompleted := -1, -1, -1
	for index, event := range events {
		if event.Type == "turn.completed" {
			turnCompleted = index
		}
		if event.Item == nil {
			continue
		}
		switch {
		case event.Item.Type == "command_execution" && event.Type == "item.started":
			commandIDs = append(commandIDs, event.Item.ID)
			commandStarted[event.Item.ID]++
		case event.Item.Type == "command_execution" && event.Type == "item.completed":
			commandCompleted[event.Item.ID]++
			lastCommandIndex = index
			if event.Item.ExitCode == nil {
				t.Fatalf("command completion missing exit code: %#v", event.Item)
			}
			exitCodes = append(exitCodes, *event.Item.ExitCode)
		case event.Item.Type == "agent_message" && event.Item.Text == "CODE_MODE_RECOVERY_DONE":
			finalCompletions++
			finalIndex = index
		}
	}
	if len(commandIDs) != 2 || len(exitCodes) != 2 || exitCodes[0] != 1 || exitCodes[1] != 0 {
		t.Fatalf("commands = %#v exitCodes = %#v events = %#v", commandIDs, exitCodes, events)
	}
	for _, id := range commandIDs {
		if id == "" || commandStarted[id] != 1 || commandCompleted[id] != 1 {
			t.Fatalf("command %q lifecycle started=%d completed=%d events=%#v", id, commandStarted[id], commandCompleted[id], events)
		}
	}
	if finalCompletions != 1 || finalIndex <= lastCommandIndex || turnCompleted <= finalIndex {
		t.Fatalf("final count=%d final=%d last command=%d turn=%d events=%#v", finalCompletions, finalIndex, lastCommandIndex, turnCompleted, events)
	}
}

// isExecWebsocketUpgrade reports whether an httptest request is a Responses
// WebSocket handshake. The built-in OpenAI provider advertises
// supports_websockets, so a plain-HTTP fixture must answer the upgrade with 426
// (UPGRADE_REQUIRED): that is the only handshake status both Rust and Go treat
// as "this endpoint speaks HTTP only" and fall back on. Rust's own exec/app
// fixtures express the same thing by pinning a mock provider with
// `supports_websockets = false`.
func isExecWebsocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket")
}

func TestNewRunnerDefaultsToResponsesAPI(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	type observedRequest struct {
		path          string
		authorization string
		accept        string
	}
	seen := make(chan observedRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isExecWebsocketUpgrade(r) {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		seen <- observedRequest{
			path:          r.URL.Path,
			authorization: r.Header.Get("Authorization"),
			accept:        r.Header.Get("Accept"),
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeExecResponseSSE(w, `{"type":"response.created","response":{"id":"resp-default"}}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.added","item":{"id":"msg-default","type":"message","role":"assistant","content":[{"type":"output_text","text":""}]}}`)
		writeExecResponseSSE(w, `{"type":"response.output_text.delta","item_id":"msg-default","delta":"real default"}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.done","item":{"id":"msg-default","type":"message","role":"assistant","content":[{"type":"output_text","text":"real default"}]}}`)
		writeExecResponseSSE(w, `{"type":"response.completed","response":{"id":"resp-default","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`)
	}))
	defer server.Close()
	if err := os.WriteFile(config.ConfigPath(home), []byte("openai_base_url = \""+server.URL+"/v1\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}

	var stdout, stderr bytes.Buffer
	result, err := NewRunner(home).Run(Request{
		Exec: cli.ExecOptions{
			Prompt:    "hello",
			JSON:      true,
			Ephemeral: true,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	if result.LastMessage != "real default" || strings.Contains(stdout.String(), "Go Codex exec stub received") {
		t.Fatalf("result = %#v stdout = %q", result, stdout.String())
	}
	select {
	case request := <-seen:
		if request.path != "/v1/responses" || request.authorization != "Bearer sk-test" || request.accept != "text/event-stream" {
			t.Fatalf("request = %#v", request)
		}
	default:
		t.Fatal("Responses API server did not receive a request")
	}
}

func TestRunExecForwardsCyberAccessProgramOnResponsesWireLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	seen := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isExecWebsocketUpgrade(r) {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("ReadAll request body returned error: %v", err)
			return
		}
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Errorf("Unmarshal request body returned error: %v", err)
			return
		}
		seen <- payload
		w.Header().Set("Content-Type", "text/event-stream")
		writeExecResponseSSE(w, `{"type":"response.created","response":{"id":"resp-cyber"}}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.added","item":{"id":"msg-cyber","type":"message","role":"assistant","content":[{"type":"output_text","text":""}]}}`)
		writeExecResponseSSE(w, `{"type":"response.output_text.delta","item_id":"msg-cyber","delta":"program selected"}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.done","item":{"id":"msg-cyber","type":"message","role":"assistant","content":[{"type":"output_text","text":"program selected"}]}}`)
		writeExecResponseSSE(w, `{"type":"response.completed","response":{"id":"resp-cyber","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`)
	}))
	defer server.Close()
	configBody := `openai_base_url = "` + server.URL + `/v1"

[features]
api_key_cyber_access_programs = true
`
	if err := os.WriteFile(config.ConfigPath(home), []byte(configBody), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}

	var stdout, stderr bytes.Buffer
	result, err := NewRunner(home).Run(Request{Exec: cli.ExecOptions{
		Prompt:             "select blue",
		JSON:               true,
		Ephemeral:          true,
		CyberAccessProgram: "daybreak_blue",
	}}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	if result.LastMessage != "program selected" {
		t.Fatalf("LastMessage = %q", result.LastMessage)
	}
	select {
	case payload := <-seen:
		programs, ok := payload["access_programs"].(map[string]any)
		if !ok || programs["cyber"] != "daybreak_blue" {
			t.Fatalf("access_programs = %#v", payload["access_programs"])
		}
	default:
		t.Fatal("Responses API server did not receive a request")
	}
}

func TestNewRunnerReadsRustAuthModeAliasAndConfiguredProvider(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"sk-rust"}`), 0o600); err != nil {
		t.Fatalf("WriteFile auth returned error: %v", err)
	}
	type observedRequest struct {
		path          string
		authorization string
	}
	seen := make(chan observedRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- observedRequest{
			path:          r.URL.Path,
			authorization: r.Header.Get("Authorization"),
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeExecResponseSSE(w, `{"type":"response.created","response":{"id":"resp-rust-auth"}}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.added","item":{"id":"msg-rust-auth","type":"message","role":"assistant","content":[{"type":"output_text","text":""}]}}`)
		writeExecResponseSSE(w, `{"type":"response.output_text.delta","item_id":"msg-rust-auth","delta":"configured auth"}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.done","item":{"id":"msg-rust-auth","type":"message","role":"assistant","content":[{"type":"output_text","text":"configured auth"}]}}`)
		writeExecResponseSSE(w, `{"type":"response.completed","response":{"id":"resp-rust-auth","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`)
	}))
	defer server.Close()
	configBody := `
model = "gpt-5.5"
model_provider = "OpenAI"

[model_providers.OpenAI]
name = "OpenAI"
base_url = "` + server.URL + `/v1"
requires_openai_auth = true
wire_api = "responses"
`
	if err := os.WriteFile(config.ConfigPath(home), []byte(configBody), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}

	var stdout, stderr bytes.Buffer
	result, err := NewRunner(home).Run(Request{
		Exec: cli.ExecOptions{
			Prompt:    "hello",
			JSON:      true,
			Ephemeral: true,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	if result.LastMessage != "configured auth" {
		t.Fatalf("LastMessage = %q", result.LastMessage)
	}
	select {
	case request := <-seen:
		if request.path != "/v1/responses" || request.authorization != "Bearer sk-rust" {
			t.Fatalf("request = %#v", request)
		}
	default:
		t.Fatal("Responses API server did not receive a request")
	}
}

func TestNewRunnerFailsBeforeRequestWhenOpenAIAuthMissing(t *testing.T) {
	home := t.TempDir()
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	if err := os.WriteFile(config.ConfigPath(home), []byte("openai_base_url = \""+server.URL+"/v1\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}

	var stdout, stderr bytes.Buffer
	runner := NewRunner(home)
	runner.MCPService = mcp.NewMCPService(&mcp.RuntimeConfig{Servers: map[string]mcp.ServerRegistration{}})
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Prompt:    "hello",
			JSON:      true,
			Ephemeral: true,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "OpenAI authentication is required") {
		t.Fatalf("Run error = %v", err)
	}
	if requests != 0 {
		t.Fatalf("server requests = %d, want 0", requests)
	}
}

func TestRunHumanPrintsTokenUsageToStderr(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &recordingAgent{
		message: "done",
		usage: model.AgentUsage{
			InputTokens:       1234,
			CachedInputTokens: 200,
			OutputTokens:      66,
		},
	}
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{Prompt: "hello"},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if result.LastMessage != "done" || stdout.String() != "done\n" {
		t.Fatalf("stdout = %q, result = %#v", stdout.String(), result)
	}
	for _, want := range []string{
		"gcode v",
		"workdir:",
		"approval: on-request",
		"sandbox: read-only",
		"session id:",
		"user\nhello",
		"tokens used\n1,100\n",
	} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr missing %q: %q", want, stderr.String())
		}
	}
}

func TestRunHumanRecoversFinalMessageFromAgentItemsLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	lastMessage := filepath.Join(t.TempDir(), "last.txt")
	runner := NewRunner(home)
	runner.Agent = &staticResponseAgent{response: &model.AgentResponse{
		Items: []model.AgentItem{{
			ID:   "msg-1",
			Type: "agent_message",
			Text: "item final",
		}},
		Usage: model.AgentUsage{InputTokens: 1, OutputTokens: 2},
	}}
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{Prompt: "hello", LastMessageFile: lastMessage},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	if result.LastMessage != "item final" || stdout.String() != "item final\n" {
		t.Fatalf("result=%#v stdout=%q", result, stdout.String())
	}
	data, err := os.ReadFile(lastMessage)
	if err != nil {
		t.Fatalf("ReadFile last message returned error: %v", err)
	}
	if string(data) != "item final" {
		t.Fatalf("last message file = %q", string(data))
	}
}

func TestFinalMessageForExecTurnOmitsPureProposedPlanLikeRust(t *testing.T) {
	plan := "<proposed_plan>\n# Plan\n- Verify\n</proposed_plan>\n"
	result := &turn.AgentLoopResult{Response: &model.AgentResponse{Message: plan}}
	request := &Request{CollaborationMode: map[string]any{"mode": "plan"}}

	if message, ok := finalMessageForExecTurn(request, result); ok || message != "" {
		t.Fatalf("pure plan final message = %q, %v; want empty, false", message, ok)
	}
	result.Response.Message = "Plan notes.\n" + plan
	if message, ok := finalMessageForExecTurn(request, result); !ok || message != "Plan notes." {
		t.Fatalf("visible plan final message = %q, %v; want %q, true", message, ok, "Plan notes.")
	}
	request.CollaborationMode = map[string]any{"mode": "default"}
	if message, ok := finalMessageForExecTurn(request, result); !ok || message != result.Response.Message {
		t.Fatalf("default-mode final message = %q, %v; want original, true", message, ok)
	}
}

func TestRunHumanMissingFinalMessageWritesEmptyLastMessageLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	lastMessage := filepath.Join(t.TempDir(), "last.txt")
	runner := NewRunner(home)
	runner.Agent = &staticResponseAgent{response: &model.AgentResponse{}}
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{Prompt: "hello", LastMessageFile: lastMessage},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	if result.LastMessage != "" || stdout.String() != "" {
		t.Fatalf("result=%#v stdout=%q", result, stdout.String())
	}
	data, err := os.ReadFile(lastMessage)
	if err != nil {
		t.Fatalf("ReadFile last message returned error: %v", err)
	}
	if string(data) != "" {
		t.Fatalf("last message file = %q, want empty", string(data))
	}
	if !strings.Contains(stderr.String(), "Warning: no last agent message; wrote empty content to "+lastMessage) {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestRunHumanApprovalSummaryPreservesAutoReviewPolicyLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte("approval_policy = \"on-request\"\napprovals_reviewer = \"auto_review\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &recordingAgent{message: "done"}
	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{Prompt: "check approval mode"},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if !strings.Contains(stderr.String(), "approval: on-request") {
		t.Fatalf("stderr = %q, want preserved auto-review approval mode", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	_, err = runner.Run(Request{
		Exec: cli.ExecOptions{
			Prompt: "check bypass approval mode",
			Shared: cli.SharedOptions{DangerouslyBypassApprovalsAndSandbox: true},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run bypass returned error: %v", err)
	}
	if !strings.Contains(stderr.String(), "approval: never") {
		t.Fatalf("stderr = %q, want bypass approval mode", stderr.String())
	}
}

func TestRunStructuredInputItemsAndSessionContent(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	imagePath := filepath.Join(t.TempDir(), "diagram.png")
	if err := os.WriteFile(imagePath, minimalPNGBytes(), 0o600); err != nil {
		t.Fatalf("WriteFile image returned error: %v", err)
	}
	agent := &recordingAgent{message: "done"}
	runner := NewRunner(home)
	runner.Agent = agent

	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{JSON: true},
		Input: []turn.TurnUserInput{{
			Type: "image",
			URL:  "https://example.test/preview.png",
		}, {
			Type: "localImage",
			Path: imagePath,
		}, {
			Type: "text",
			Text: "review these",
		}},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if result.Prompt != "" {
		t.Fatalf("result prompt = %q, want empty structured prompt", result.Prompt)
	}
	if agent.request == nil {
		t.Fatal("agent request was not captured")
	}
	if agent.request.Prompt != "" {
		t.Fatalf("agent prompt = %q, want empty when input items carry user input", agent.request.Prompt)
	}
	item := agentRequestInputItemWithText(agent.request, "review these")
	if item == nil {
		t.Fatalf("input items = %#v", agent.request.InputItems)
	}
	if item["role"] != "user" {
		t.Fatalf("user input item = %#v", item)
	}
	content, ok := item["content"].([]map[string]any)
	if !ok || len(content) != 5 {
		t.Fatalf("content = %#v", item["content"])
	}
	if content[0]["type"] != "input_image" || content[0]["image_url"] != "https://example.test/preview.png" {
		t.Fatalf("remote image content = %#v", content[0])
	}
	if content[2]["type"] != "input_image" || !strings.HasPrefix(fmt.Sprint(content[2]["image_url"]), "data:") {
		t.Fatalf("local image content = %#v", content[2])
	}
	if content[4]["type"] != "input_text" || content[4]["text"] != "review these" {
		t.Fatalf("text content = %#v", content[4])
	}

	record := loadSessionRecord(t, home, result.ThreadID)
	if len(record.Items) == 0 || len(record.Items[0].Content) != 3 {
		t.Fatalf("session user content = %#v", record.Items)
	}
	if record.Items[0].Content[0].Type != "image" || record.Items[0].Content[0].ImageURL != "https://example.test/preview.png" {
		t.Fatalf("session remote image = %#v", record.Items[0].Content[0])
	}
	if record.Items[0].Content[1].Type != "localImage" || record.Items[0].Content[1].ImageURL != imagePath {
		t.Fatalf("session local image = %#v", record.Items[0].Content[1])
	}
	if record.Items[0].Content[2].Type != "input_text" || record.Items[0].Content[2].Text != "review these" {
		t.Fatalf("session text = %#v", record.Items[0].Content[2])
	}
}

func TestLocalImageInputResolvesRelativePathFromRequestCWD(t *testing.T) {
	cwd := t.TempDir()
	imageDir := filepath.Join(filepath.Dir(cwd), "outside-images")
	if err := os.MkdirAll(imageDir, 0o700); err != nil {
		t.Fatalf("MkdirAll image dir: %v", err)
	}
	imagePath := filepath.Join(imageDir, "diagram.png")
	if err := os.WriteFile(imagePath, minimalPNGBytes(), 0o600); err != nil {
		t.Fatalf("WriteFile image: %v", err)
	}
	relativePath, err := filepath.Rel(cwd, imagePath)
	if err != nil {
		t.Fatalf("Rel image path: %v", err)
	}

	content := localImageInputContentBlocks(relativePath, cwd, "high", 1)
	if len(content) != 3 || content[1]["type"] != "input_image" {
		t.Fatalf("content = %#v", content)
	}
	imageURL := fmt.Sprint(content[1]["image_url"])
	if !strings.HasPrefix(imageURL, "data:image/png;base64,") {
		t.Fatalf("image URL = %q", imageURL)
	}
}

func TestLocalImageInputRejectsInvalidImageBeforeRequest(t *testing.T) {
	cwd := t.TempDir()
	path := filepath.Join(cwd, "invalid.png")
	if err := os.WriteFile(path, []byte("not an image"), 0o600); err != nil {
		t.Fatalf("WriteFile invalid image: %v", err)
	}
	content := localImageInputContentBlocks("invalid.png", cwd, "high", 1)
	if len(content) != 1 || content[0]["type"] != "input_text" || !strings.Contains(fmt.Sprint(content[0]["text"]), "could not decode") {
		t.Fatalf("content = %#v", content)
	}
}

func minimalPNGBytes() []byte {
	return []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0d, 0x49, 0x44, 0x41,
		0x54, 0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0xf0, 0x1f,
		0x00, 0x05, 0x00, 0x01, 0xff, 0x89, 0x99, 0x3d, 0x1d,
		0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44,
		0xae, 0x42, 0x60, 0x82,
	}
}

func TestRunAddsStartupEnvironmentContextInputItems(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	project := t.TempDir()
	agent := &recordingAgent{message: "done"}
	runner := NewRunner(home)
	runner.Agent = agent
	runner.Now = func() time.Time {
		return time.Date(2026, 7, 9, 10, 0, 0, 0, time.FixedZone("Asia/Hong_Kong", 8*60*60))
	}

	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Prompt: "hello",
			Shared: cli.SharedOptions{
				CWD:                                  project,
				DangerouslyBypassApprovalsAndSandbox: true,
			},
			Ephemeral: true,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if !agentRequestInputItemsContainText(agent.request, "<permissions instructions>") ||
		!agentRequestInputItemsContainText(agent.request, "danger-full-access") ||
		!agentRequestInputItemsContainText(agent.request, "<environment_context>") ||
		!agentRequestInputItemsContainText(agent.request, "<cwd>"+filepath.Clean(project)+"</cwd>") ||
		!agentRequestInputItemsContainText(agent.request, "<current_date>2026-07-09</current_date>") ||
		!agentRequestInputItemsContainText(agent.request, "<timezone>Asia/Hong_Kong</timezone>") ||
		!agentRequestInputItemsContainText(agent.request, `<permission_profile type="disabled"><file_system type="unrestricted" /></permission_profile>`) {
		t.Fatalf("startup input items = %#v", agent.request.InputItems)
	}
}

func TestExecPermissionsInstructionsForNeverForbidsSandboxOverridesLikeRust(t *testing.T) {
	never := execPermissionsInstructions(nil, nil, sandbox.PermissionPromptProfileOptions{ApprovalPolicy: sandbox.ApprovalNever})
	if !strings.Contains(never, "Approval policy is currently never. Do not provide the `sandbox_permissions` for any reason, commands will be rejected.") {
		t.Fatalf("never permissions instructions = %q", never)
	}
	onRequest := execPermissionsInstructions(nil, nil, sandbox.PermissionPromptProfileOptions{ApprovalPolicy: sandbox.ApprovalOnRequest})
	if strings.Contains(onRequest, "Do not provide the `sandbox_permissions`") {
		t.Fatalf("on-request permissions instructions unexpectedly forbid overrides: %q", onRequest)
	}
}

func TestRunIncludesAdditionalInstructionsAndInputItems(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	agent := &recordingAgent{message: "done"}
	runner := NewRunner(home)
	runner.Agent = agent

	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{
		Exec:                   cli.ExecOptions{Prompt: "use it", Ephemeral: true},
		AdditionalInstructions: "## Skills\n- imagegen: Generate images",
		AdditionalInputItems: []any{map[string]any{
			"type": "message",
			"role": "user",
			"content": []map[string]any{{
				"type": "input_text",
				"text": "<skill>\n<name>imagegen</name>\nUse images.\n</skill>",
			}},
		}},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	defaultModel := model.NewBundledModelsManager().GetDefaultModel("", true, model.RefreshOffline)
	defaultModelInfo := model.NewBundledModelsManager().GetModelInfo(defaultModel, nil)
	wantInstructions := defaultModelInfo.ModelInstructions("")
	wantOpening := strings.SplitN(wantInstructions, "\n", 2)[0]
	if !strings.HasPrefix(agent.request.Instructions, wantOpening) || strings.Contains(agent.request.Instructions, "- imagegen: Generate images") {
		t.Fatalf("base instructions were replaced or polluted by additional instructions: default model=%q request model=%q got prefix=%q want opening=%q", defaultModel, agent.request.Model, agent.request.Instructions[:min(len(agent.request.Instructions), 120)], wantOpening)
	}
	if !agentRequestInputItemsContainText(agent.request, "## Skills\n- imagegen") {
		t.Fatalf("additional developer instructions missing from input items")
	}
	if !agentRequestInputItemsContainText(agent.request, "<name>imagegen</name>") {
		t.Fatalf("selected skill item missing from input items")
	}
}

func TestBaseInstructionsForRequestUsesSelectedModelInstructionsLikeRust(t *testing.T) {
	req := &Request{Exec: cli.ExecOptions{Shared: cli.SharedOptions{Model: "gpt-5.6-sol"}}}

	got, err := baseInstructionsForRequest(req, nil)
	if err != nil {
		t.Fatalf("baseInstructionsForRequest returned error: %v", err)
	}
	modelInfo := model.NewBundledModelsManager().GetModelInfo("gpt-5.6-sol", nil)
	want := modelInfo.ModelInstructions("")
	if got != want {
		t.Fatalf("base instructions do not match selected model instructions\ngot prefix:  %q\nwant prefix: %q", got[:min(len(got), 120)], want[:min(len(want), 120)])
	}
	if got == model.BaseInstructions {
		t.Fatal("gpt-5.6-sol unexpectedly used the generic base-instructions fallback")
	}
}

func TestBaseInstructionsForRequestKeepsExplicitInstructionsOverrideLikeRust(t *testing.T) {
	cfg := &config.Config{Values: map[string]any{"instructions": "explicit instructions"}}
	req := &Request{Exec: cli.ExecOptions{Shared: cli.SharedOptions{Model: "gpt-5.6-sol"}}}

	got, err := baseInstructionsForRequest(req, cfg)
	if err != nil {
		t.Fatalf("baseInstructionsForRequest returned error: %v", err)
	}
	if got != "explicit instructions" {
		t.Fatalf("base instructions = %q, want explicit override", got)
	}
}

func TestRunPersistsAdditionalSkillInputItemsForHistory(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	agent := &recordingAgent{message: "done"}
	runner := NewRunner(home)
	runner.Agent = agent

	skillItem := map[string]any{
		"type": "message",
		"role": "user",
		"content": []map[string]any{{
			"type": "input_text",
			"text": "<skill>\n<name>imagegen</name>\nUse hosted image generation.\n</skill>",
		}},
	}
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec:                 cli.ExecOptions{Prompt: "use it"},
		AdditionalInputItems: []any{skillItem},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	store := session.NewStore(filepath.Join(home, "sessions"))
	record, err := store.Read(session.ThreadID(result.ThreadID), true, true)
	if err != nil {
		t.Fatalf("Read session error = %v", err)
	}
	var found bool
	for i := range record.Items {
		if record.Items[i].Data["kind"] == execSkillInstructionsKind && strings.Contains(record.Items[i].Text, "<name>imagegen</name>") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("record missing persisted skill instructions: %#v", record.Items)
	}
	if !inputItemsContainText(session.InputItemsFromRecord(record, &session.HistoryBuildOptions{IncludeToolOutputs: true}), "Use hosted image generation.") {
		t.Fatalf("history input items missing persisted skill: %#v", record.Items)
	}
}

func TestRunExposesStandaloneImageGenerationByDefaultLikeRust(t *testing.T) {
	t.Setenv(auth.OpenAIAPIKeyEnv, "")
	t.Setenv(auth.CodexAPIKeyEnv, "")
	t.Setenv(auth.CodexAccessTokenEnv, "")
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromChatGPTAuthTokens("access-token", "account-1", nil)); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte(`
model = "gpt-5.5"
`), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}
	agent := &recordingAgent{message: "ok"}
	runner := NewRunner(home)
	runner.Agent = agent
	runner.MCPService = mcp.NewMCPService(&mcp.RuntimeConfig{Servers: map[string]mcp.ServerRegistration{}})

	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Prompt:    "draw a square",
			Ephemeral: true,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	if agent.request == nil {
		t.Fatal("agent request is nil")
	}
	if !agentRequestToolsContainNamespaceFunction(agent.request, turn.ImageGenerationNamespace, turn.ImageGenerationToolName) {
		t.Fatalf("default exec runtime should expose standalone image generation namespace like Rust: %#v", agent.request.Tools)
	}
	if agentRequestToolsContainType(agent.request, "image_generation") {
		t.Fatalf("standalone image generation should suppress hosted image_generation: %#v", agent.request.Tools)
	}
}

func TestRunResponsesRequestIncludesStandaloneImageGenerationByDefaultLikeRust(t *testing.T) {
	t.Setenv(auth.OpenAIAPIKeyEnv, "")
	t.Setenv(auth.CodexAPIKeyEnv, "")
	t.Setenv(auth.CodexAccessTokenEnv, "")
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromChatGPTAuthTokens("access-token", "account-1", nil)); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	var recordedBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isExecWebsocketUpgrade(r) {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		if r.URL.Path != "/v1/responses" {
			t.Fatalf("request path = %q, want /v1/responses", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&recordedBody); err != nil {
			t.Fatalf("Decode request body returned error: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeExecResponseSSE(w, `{"type":"response.created","response":{"id":"resp-image-tools"}}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.added","item":{"id":"msg-image-tools","type":"message","role":"assistant","content":[{"type":"output_text","text":""}]}}`)
		writeExecResponseSSE(w, `{"type":"response.output_text.delta","item_id":"msg-image-tools","delta":"ready"}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.done","item":{"id":"msg-image-tools","type":"message","role":"assistant","content":[{"type":"output_text","text":"ready"}]}}`)
		writeExecResponseSSE(w, `{"type":"response.completed","response":{"id":"resp-image-tools","model":"gpt-5.5","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
	}))
	defer server.Close()
	configBody := "model = \"gpt-5.5\"\nopenai_base_url = \"" + server.URL + "/v1\"\n\n[features]\nenable_request_compression = false\n"
	if err := os.WriteFile(config.ConfigPath(home), []byte(configBody), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}

	var stdout, stderr bytes.Buffer
	runner := NewRunner(home)
	runner.MCPService = mcp.NewMCPService(&mcp.RuntimeConfig{Servers: map[string]mcp.ServerRegistration{}})
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Prompt:    "draw a square",
			JSON:      true,
			Ephemeral: true,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	tools, ok := recordedBody["tools"].([]any)
	if !ok {
		t.Fatalf("tools = %#v, body = %#v", recordedBody["tools"], recordedBody)
	}
	if !responseToolsContainNamespaceFunctionForExecTest(tools, turn.ImageGenerationNamespace, turn.ImageGenerationToolName) {
		t.Fatalf("tools missing standalone image generation namespace: %#v", tools)
	}
	if responseToolsContainTypeForExecTest(tools, "image_generation") {
		t.Fatalf("standalone image generation should suppress hosted image_generation: %#v", tools)
	}
}

func TestRunResponsesReviewRequestDisablesImageGenerationToolsLikeRust(t *testing.T) {
	t.Setenv(auth.OpenAIAPIKeyEnv, "")
	t.Setenv(auth.CodexAPIKeyEnv, "")
	t.Setenv(auth.CodexAccessTokenEnv, "")
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromChatGPTAuthTokens("access-token", "account-1", nil)); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	var recordedBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isExecWebsocketUpgrade(r) {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&recordedBody); err != nil {
			t.Fatalf("Decode request body returned error: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeExecResponseSSE(w, `{"type":"response.created","response":{"id":"resp-review-tools"}}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.added","item":{"id":"msg-review-tools","type":"message","role":"assistant","content":[{"type":"output_text","text":""}]}}`)
		writeExecResponseSSE(w, `{"type":"response.output_text.delta","item_id":"msg-review-tools","delta":"ready"}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.done","item":{"id":"msg-review-tools","type":"message","role":"assistant","content":[{"type":"output_text","text":"ready"}]}}`)
		writeExecResponseSSE(w, `{"type":"response.completed","response":{"id":"resp-review-tools","model":"gpt-5.5","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
	}))
	defer server.Close()
	configBody := "model = \"gpt-5.5\"\nopenai_base_url = \"" + server.URL + "/v1\"\n\n[features]\nenable_request_compression = false\nimage_generation = true\n"
	if err := os.WriteFile(config.ConfigPath(home), []byte(configBody), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}

	var stdout, stderr bytes.Buffer
	runner := NewRunner(home)
	runner.MCPService = mcp.NewMCPService(&mcp.RuntimeConfig{Servers: map[string]mcp.ServerRegistration{}})
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Subcommand: "review",
			Review:     cli.ReviewOptions{Prompt: "check image tools"},
			JSON:       true,
			Ephemeral:  true,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	tools, ok := recordedBody["tools"].([]any)
	if !ok {
		t.Fatalf("tools = %#v, body = %#v", recordedBody["tools"], recordedBody)
	}
	if responseToolsContainTypeForExecTest(tools, "image_generation") ||
		responseToolsContainNamespaceFunctionForExecTest(tools, turn.ImageGenerationNamespace, turn.ImageGenerationToolName) {
		t.Fatalf("review request should disable image generation tools like Rust: %#v", tools)
	}
}

func TestRunResponsesRequestIncludesHostedImageGenerationForOpenAIAPIKeyProvider(t *testing.T) {
	t.Setenv(auth.OpenAIAPIKeyEnv, "")
	t.Setenv(auth.CodexAPIKeyEnv, "")
	t.Setenv(auth.CodexAccessTokenEnv, "")
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	var recordedBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&recordedBody); err != nil {
			t.Fatalf("Decode request body returned error: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeExecResponseSSE(w, `{"type":"response.created","response":{"id":"resp-image-tools"}}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.added","item":{"id":"msg-image-tools","type":"message","role":"assistant","content":[{"type":"output_text","text":""}]}}`)
		writeExecResponseSSE(w, `{"type":"response.output_text.delta","item_id":"msg-image-tools","delta":"ready"}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.done","item":{"id":"msg-image-tools","type":"message","role":"assistant","content":[{"type":"output_text","text":"ready"}]}}`)
		writeExecResponseSSE(w, `{"type":"response.completed","response":{"id":"resp-image-tools","model":"gpt-5.5","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
	}))
	defer server.Close()
	configBody := "model = \"gpt-5.5\"\nmodel_provider = \"OpenAI\"\n\n[model_providers.OpenAI]\nname = \"OpenAI\"\nbase_url = \"" + server.URL + "/v1\"\nwire_api = \"responses\"\nrequires_openai_auth = true\n\n[features]\nenable_request_compression = false\n"
	if err := os.WriteFile(config.ConfigPath(home), []byte(configBody), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}

	var stdout, stderr bytes.Buffer
	_, err := NewRunner(home).Run(Request{
		Exec: cli.ExecOptions{
			Prompt:    "draw a square",
			JSON:      true,
			Ephemeral: true,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	tools, ok := recordedBody["tools"].([]any)
	if !ok {
		t.Fatalf("tools = %#v, body = %#v", recordedBody["tools"], recordedBody)
	}
	if !responseToolsContainTypeForExecTest(tools, "image_generation") {
		t.Fatalf("api-key OpenAI provider tools missing hosted image_generation: %#v", tools)
	}
}

func TestRunExposesStandaloneImageGenerationWhenImageGenerationEnabledLikeRust(t *testing.T) {
	t.Setenv(auth.OpenAIAPIKeyEnv, "")
	t.Setenv(auth.CodexAPIKeyEnv, "")
	t.Setenv(auth.CodexAccessTokenEnv, "")
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromChatGPTAuthTokens("access-token", "account-1", nil)); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte(`
model = "gpt-5.5"

[features]
image_generation = true
`), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}
	agent := &recordingAgent{message: "ok"}
	runner := NewRunner(home)
	runner.Agent = agent
	runner.MCPService = mcp.NewMCPService(&mcp.RuntimeConfig{Servers: map[string]mcp.ServerRegistration{}})

	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Prompt:    "draw a square",
			Ephemeral: true,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	if agent.request == nil {
		t.Fatal("agent request is nil")
	}
	if !agentRequestToolsContainNamespaceFunction(agent.request, turn.ImageGenerationNamespace, turn.ImageGenerationToolName) {
		t.Fatalf("tools missing standalone image generation namespace: %#v", agent.request.Tools)
	}
}

func TestRunHumanPrintsFinalMessageToStderrWhenBothStreamsAreTTY(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &recordingAgent{
		message: "done",
		usage:   model.AgentUsage{InputTokens: 10, OutputTokens: 5},
	}
	var stdout, stderr execTerminalBuffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{Prompt: "hello"},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if result.LastMessage != "done" {
		t.Fatalf("result = %#v", result)
	}
	if stdout.String() != "" {
		t.Fatalf("stdout = %q, want empty", stdout.String())
	}
	// Rust renders the transcript label styled (italic + magenta) and the reply
	// body unstyled, mirroring event_processor_with_human_output.rs.
	for _, want := range []string{
		"gcode v",
		"approval: on-request",
		"tokens used\n15\n",
		"\x1b[3m\x1b[35mcodex\x1b[0m\ndone\n",
	} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr missing %q: %q", want, stderr.String())
		}
	}
}

func TestResolveExecSandboxPermissionProfileUsesCLIOverride(t *testing.T) {
	cfg := &config.Config{Values: map[string]any{"sandbox_mode": "read-only"}}
	req := &Request{Exec: cli.ExecOptions{Shared: cli.SharedOptions{Sandbox: "workspace-write", CWD: t.TempDir()}}}

	resolved, err := resolveExecSandboxPermissionProfile(cfg, req)
	if err != nil {
		t.Fatalf("resolveExecSandboxPermissionProfile() error = %v", err)
	}
	if resolved == nil || resolved.Profile == nil || resolved.Profile.LegacySandboxPolicy().Kind != sandbox.SandboxWorkspaceWrite {
		t.Fatalf("resolved = %#v, want workspace-write", resolved)
	}
}

func TestResolveExecSandboxPermissionProfileBypassUsesFullAccess(t *testing.T) {
	cfg := &config.Config{Values: map[string]any{"sandbox_mode": "read-only"}}
	req := &Request{Root: cli.RootOptions{Shared: cli.SharedOptions{DangerouslyBypassApprovalsAndSandbox: true}}}

	resolved, err := resolveExecSandboxPermissionProfile(cfg, req)
	if err != nil {
		t.Fatalf("resolveExecSandboxPermissionProfile() error = %v", err)
	}
	if resolved == nil || resolved.Profile == nil || !resolved.Profile.Disabled {
		t.Fatalf("resolved = %#v, want full access", resolved)
	}
}

func TestRunRejectsInvalidOutputSchema(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	schema := filepath.Join(t.TempDir(), "schema.json")
	if err := os.WriteFile(schema, []byte("{"), 0o600); err != nil {
		t.Fatalf("WriteFile schema returned error: %v", err)
	}
	var stdout, stderr bytes.Buffer
	_, err := NewRunner(home).Run(Request{
		Exec: cli.ExecOptions{
			Prompt:       "hello",
			OutputSchema: schema,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("Run returned nil error, want failure")
	}
	if !strings.Contains(err.Error(), "Output schema file "+schema+" is not valid JSON") {
		t.Fatalf("error = %v", err)
	}
}

func TestRunPassesOutputSchemaToAgent(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	schema := filepath.Join(t.TempDir(), "schema.json")
	if err := os.WriteFile(schema, []byte(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`), 0o600); err != nil {
		t.Fatalf("WriteFile schema returned error: %v", err)
	}
	agent := &recordingAgent{message: "ok"}
	runner := NewRunner(home)
	runner.Agent = agent
	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Prompt:       "hello",
			OutputSchema: schema,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if agent.request == nil {
		t.Fatal("agent request is nil")
	}
	schemaBody, ok := agent.request.OutputSchema.(map[string]any)
	if !ok || schemaBody["type"] != "object" || schemaBody["additionalProperties"] != false {
		t.Fatalf("OutputSchema = %#v", agent.request.OutputSchema)
	}
}

func TestRunResponsesRequestIncludesOutputSchemaLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	schema := filepath.Join(t.TempDir(), "schema.json")
	schemaJSON := `{
  "type": "object",
  "properties": {
    "answer": { "type": "string" }
  },
  "required": ["answer"],
  "additionalProperties": false
}`
	if err := os.WriteFile(schema, []byte(schemaJSON), 0o600); err != nil {
		t.Fatalf("WriteFile schema returned error: %v", err)
	}

	var recordedBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isExecWebsocketUpgrade(r) {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		if r.URL.Path != "/v1/responses" {
			t.Fatalf("request path = %q, want /v1/responses", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&recordedBody); err != nil {
			t.Fatalf("Decode request body returned error: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeExecResponseSSE(w, `{"type":"response.created","response":{"id":"resp-output-schema"}}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.added","item":{"id":"msg-output-schema","type":"message","role":"assistant","content":[{"type":"output_text","text":""}]}}`)
		writeExecResponseSSE(w, `{"type":"response.output_text.delta","item_id":"msg-output-schema","delta":"fixture hello"}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.done","item":{"id":"msg-output-schema","type":"message","role":"assistant","content":[{"type":"output_text","text":"fixture hello"}]}}`)
		writeExecResponseSSE(w, `{"type":"response.completed","response":{"id":"resp-output-schema","model":"gpt-5.1","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
	}))
	defer server.Close()
	configBody := "model = \"gpt-5.1\"\nopenai_base_url = \"" + server.URL + "/v1\"\n\n[features]\nenable_request_compression = false\n"
	if err := os.WriteFile(config.ConfigPath(home), []byte(configBody), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}

	var stdout, stderr bytes.Buffer
	_, err := NewRunner(home).Run(Request{
		Exec: cli.ExecOptions{
			Prompt:       "tell me a joke",
			OutputSchema: schema,
			JSON:         true,
			Ephemeral:    true,
			Shared:       cli.SharedOptions{CWD: t.TempDir()},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}

	text, ok := recordedBody["text"].(map[string]any)
	if !ok {
		t.Fatalf("request missing text field: %#v", recordedBody)
	}
	format, ok := text["format"].(map[string]any)
	if !ok {
		t.Fatalf("request missing text.format field: %#v", text)
	}
	if format["name"] != "codex_output_schema" || format["type"] != "json_schema" || format["strict"] != true {
		t.Fatalf("text.format metadata = %#v", format)
	}
	schemaBody, ok := format["schema"].(map[string]any)
	if !ok {
		t.Fatalf("text.format.schema = %#v", format["schema"])
	}
	properties, ok := schemaBody["properties"].(map[string]any)
	if !ok {
		t.Fatalf("schema.properties = %#v", schemaBody["properties"])
	}
	answer, ok := properties["answer"].(map[string]any)
	if !ok || answer["type"] != "string" {
		t.Fatalf("schema.properties.answer = %#v", properties["answer"])
	}
	required, ok := schemaBody["required"].([]any)
	if !ok || len(required) != 1 || required[0] != "answer" {
		t.Fatalf("schema.required = %#v", schemaBody["required"])
	}
	if schemaBody["type"] != "object" || schemaBody["additionalProperties"] != false {
		t.Fatalf("schema body = %#v", schemaBody)
	}
}

func TestRunPassesResponsesAPIClientMetadataToAgent(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	configBody := `
[responsesapi_client_metadata]
workspace_kind = "git"
too_long = "` + strings.Repeat("x", 513) + `"
`
	if err := os.WriteFile(config.ConfigPath(home), []byte(configBody), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}
	agent := &recordingAgent{message: "ok"}
	runner := NewRunner(home)
	runner.Agent = agent
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{Prompt: "hello"},
		ResponsesAPIClientMetadata: map[string]string{
			"misalignment_override": `{"timestamp":1}`,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if agent.request == nil {
		t.Fatalf("ClientMetadata = %#v", agent.request)
	}
	if agent.request.PromptCacheKey != result.ThreadID {
		t.Fatalf("PromptCacheKey = %q, want %q", agent.request.PromptCacheKey, result.ThreadID)
	}
	var turnMetadata map[string]any
	if err := json.Unmarshal([]byte(agent.request.ClientMetadata["x-codex-turn-metadata"]), &turnMetadata); err != nil {
		t.Fatalf("turn metadata json error = %v metadata=%#v", err, agent.request.ClientMetadata)
	}
	if turnMetadata["workspace_kind"] != "git" || turnMetadata["thread_id"] == "" || turnMetadata["turn_id"] == "" {
		t.Fatalf("turn metadata = %#v client=%#v", turnMetadata, agent.request.ClientMetadata)
	}
	if turnMetadata["misalignment_override"] != `{"timestamp":1}` {
		t.Fatalf("per-turn metadata = %#v", turnMetadata)
	}
	for _, key := range []string{
		"agent_name", "window_number", "context_window_id", "root_turn_id",
		"sandbox", "sandbox_mode", "history_initialization",
		"turn_started_at_unix_ms", "analytics_enabled", "auto_review_enabled",
	} {
		if _, ok := turnMetadata[key]; !ok {
			t.Fatalf("turn metadata missing %q: %#v", key, turnMetadata)
		}
	}
	if turnMetadata["agent_name"] != "/root" || turnMetadata["root_turn_id"] != turnMetadata["turn_id"] {
		t.Fatalf("root turn metadata = %#v", turnMetadata)
	}
	if _, ok := turnMetadata["codex_version"]; ok {
		t.Fatalf("turn metadata should not include codex_version: %#v", turnMetadata)
	}
	if agent.request.ClientMetadata["workspace_kind"] != "" {
		t.Fatalf("workspace_kind should not be top-level client metadata: %#v", agent.request.ClientMetadata)
	}
	if _, ok := agent.request.ClientMetadata["too_long"]; ok {
		t.Fatalf("too_long metadata should be filtered: %#v", agent.request.ClientMetadata)
	}
}

func TestRunAttributesTurnTriggerLikeRust(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		trigger string
		want    string
	}{
		{name: "standalone exec defaults to exec", want: "exec"},
		{name: "embedded TUI user turn", trigger: "user", want: "user"},
		{name: "goal continuation", trigger: "goal", want: "goal"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			home := t.TempDir()
			if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
				t.Fatalf("Save auth returned error: %v", err)
			}
			agent := &recordingAgent{message: "ok"}
			runner := NewRunner(home)
			runner.Agent = agent
			var stdout, stderr bytes.Buffer
			if _, err := runner.Run(Request{
				Exec:        cli.ExecOptions{Prompt: "hello"},
				TurnTrigger: testCase.trigger,
			}, strings.NewReader(""), &stdout, &stderr); err != nil {
				t.Fatalf("Run returned error: %v", err)
			}
			if agent.request == nil {
				t.Fatalf("ClientMetadata = %#v", agent.request)
			}
			var turnMetadata map[string]any
			if err := json.Unmarshal([]byte(agent.request.ClientMetadata["x-codex-turn-metadata"]), &turnMetadata); err != nil {
				t.Fatalf("turn metadata json error = %v metadata=%#v", err, agent.request.ClientMetadata)
			}
			if turnMetadata["turn_trigger"] != testCase.want {
				t.Fatalf("turn_trigger = %#v, want %q", turnMetadata["turn_trigger"], testCase.want)
			}
		})
	}
}

func TestExecTurnTriggerCanBeExplicitlyOmittedLikeRust(t *testing.T) {
	if got := execTurnTrigger(&Request{OmitTurnTrigger: true}); got != "" {
		t.Fatalf("execTurnTrigger = %q, want omitted", got)
	}
}

func TestFreshRunsWithSamePromptUseDistinctThreadAndPromptCacheKeys(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	var firstThreadID, firstCacheKey string
	for run := 0; run < 2; run++ {
		agent := &recordingAgent{message: "ok"}
		runner := NewRunner(home)
		runner.Agent = agent
		var stdout, stderr bytes.Buffer
		result, err := runner.Run(Request{Exec: cli.ExecOptions{Prompt: "same prompt"}}, strings.NewReader(""), &stdout, &stderr)
		if err != nil {
			t.Fatalf("run %d returned error: %v", run, err)
		}
		if _, err := uuid.Parse(result.ThreadID); err != nil {
			t.Fatalf("run %d ThreadID = %q, want UUID: %v", run, result.ThreadID, err)
		}
		if agent.request.PromptCacheKey != result.ThreadID {
			t.Fatalf("run %d PromptCacheKey = %q, want %q", run, agent.request.PromptCacheKey, result.ThreadID)
		}
		if run == 0 {
			firstThreadID, firstCacheKey = result.ThreadID, agent.request.PromptCacheKey
		} else if result.ThreadID == firstThreadID || agent.request.PromptCacheKey == firstCacheKey {
			t.Fatalf("fresh runs reused identity: first thread/cache=%q/%q second=%q/%q", firstThreadID, firstCacheKey, result.ThreadID, agent.request.PromptCacheKey)
		}
	}
}

// TestToolRouterGatesUtilityToolsFromConfigLikeRust pins the model-visible
// utility surface the standalone exec lane and the embedded TUI share: Rust
// registers update_plan only when [tools.update_plan].enabled is set
// (config/mod.rs resolve_update_plan_enabled, default false) and
// get_context_remaining only with the token_budget feature
// (core/src/tools/spec_plan.rs), so a default config must advertise neither.
func TestToolRouterGatesUtilityToolsFromConfigLikeRust(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		values map[string]any
		want   bool
	}{
		{name: "default config keeps both tools off", values: map[string]any{}},
		{
			name: "explicit config enables both tools",
			values: map[string]any{
				"tools":    map[string]any{"update_plan": map[string]any{"enabled": true}},
				"features": map[string]any{"token_budget": map[string]any{"enabled": true}},
			},
			want: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			runner := NewLocalRunner(t.TempDir())
			req := &Request{Exec: cli.ExecOptions{Prompt: "hello", Shared: cli.SharedOptions{CWD: t.TempDir()}}}
			router, err := runner.toolRouterForRequest(req, &agentRunConfig{
				Config: &config.Config{Values: testCase.values},
			})
			if err != nil {
				t.Fatalf("toolRouterForRequest() error = %v", err)
			}
			visible := map[string]bool{}
			for _, spec := range router.ModelVisibleSpecs() {
				visible[spec.Name.Key()] = true
			}
			for _, name := range []string{"update_plan", "get_context_remaining"} {
				if visible[name] != testCase.want {
					t.Fatalf("visible[%s] = %v, want %v (visible = %#v)", name, visible[name], testCase.want, visible)
				}
			}
		})
	}
}

func TestRunExecReview(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	var stdout, stderr bytes.Buffer
	result, err := NewLocalRunner(home).Run(Request{
		Exec: cli.ExecOptions{
			Subcommand: "review",
			Review: cli.ReviewOptions{
				Prompt: "check concurrency",
			},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if result.Prompt != "check concurrency" {
		t.Fatalf("Prompt = %q", result.Prompt)
	}
	if !strings.Contains(stdout.String(), "check concurrency") {
		t.Fatalf("stdout = %q", stdout.String())
	}
	record := loadSessionRecord(t, home, result.ThreadID)
	if record.Metadata.ThreadSource != "user" {
		t.Fatalf("ThreadSource = %q, want user like Rust exec", record.Metadata.ThreadSource)
	}
}

// TestExecReviewTargetFailureEndsTurnWithGitErrorLikeRust mirrors Rust #66137:
// `codex exec review --json` announces the turn before Git resolves the target,
// so a setup failure must still close the stream with an error and a failed turn
// carrying the same Git message instead of leaving no terminal event.
func TestExecReviewTargetFailureEndsTurnWithGitErrorLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "missing"))
	var stdout, stderr bytes.Buffer
	_, err := NewLocalRunner(home).Run(Request{
		Exec: cli.ExecOptions{
			Subcommand:       "review",
			JSON:             true,
			SkipGitRepoCheck: true,
			Review:           cli.ReviewOptions{Base: "main"},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatalf("Run returned nil error, want the Git target failure")
	}
	var events []struct {
		Type  string         `json:"type"`
		Error map[string]any `json:"error"`
	}
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var event struct {
			Type  string         `json:"type"`
			Error map[string]any `json:"error"`
		}
		if decodeErr := json.Unmarshal([]byte(line), &event); decodeErr != nil {
			t.Fatalf("decode emitted event %q: %v", line, decodeErr)
		}
		events = append(events, event)
	}
	if len(events) < 2 {
		t.Fatalf("events = %#v, want an error and a failed turn", events)
	}
	reported, failed := events[len(events)-2], events[len(events)-1]
	if reported.Type != "error" || failed.Type != "turn.failed" {
		t.Fatalf("terminal event types = %q/%q, want error/turn.failed", reported.Type, failed.Type)
	}
	message, _ := reported.Error["message"].(string)
	failedMessage, _ := failed.Error["message"].(string)
	if message == "" || message != failedMessage {
		t.Fatalf("error messages = %q/%q, want the same Git error", message, failedMessage)
	}
	if !strings.Contains(message, "not a git repository") {
		t.Fatalf("error message = %q, want the Git failure", message)
	}
}
func TestRunExecReviewUsesReviewModelFromConfigLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte("model = \"gpt-session\"\nreview_model = \"gpt-review\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}
	agent := &recordingAgent{message: "done"}
	runner := NewRunner(home)
	runner.Agent = agent
	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Subcommand: "review",
			Shared:     cli.SharedOptions{Model: "gpt-cli"},
			Review:     cli.ReviewOptions{Prompt: "check concurrency"},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if agent.request == nil || agent.request.Model != "gpt-review" {
		t.Fatalf("agent model = %#v, want review_model", agent.request)
	}
}

func TestRunExecReviewFallsBackToSessionModelWhenReviewModelUnsetLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte("model = \"gpt-session\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}
	agent := &recordingAgent{message: "done"}
	runner := NewRunner(home)
	runner.Agent = agent
	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Subcommand: "review",
			Review:     cli.ReviewOptions{Prompt: "check concurrency"},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if agent.request == nil || agent.request.Model != "gpt-session" {
		t.Fatalf("agent model = %#v, want session model", agent.request)
	}
}

func TestRunExecReviewUsesRustReviewRubricInstructions(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	instructionsFile := filepath.Join(t.TempDir(), "instructions.md")
	if err := os.WriteFile(instructionsFile, []byte("project instructions"), 0o600); err != nil {
		t.Fatalf("WriteFile instructions returned error: %v", err)
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte("model_instructions_file = \""+strings.ReplaceAll(instructionsFile, "\\", "\\\\")+"\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile config returned error: %v", err)
	}
	agent := &recordingAgent{message: "done"}
	runner := NewRunner(home)
	runner.Agent = agent
	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Subcommand: "review",
			Review:     cli.ReviewOptions{Prompt: "check concurrency"},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if agent.request == nil {
		t.Fatal("agent request is nil")
	}
	wantRubric := strings.TrimSpace(strings.ReplaceAll(review.ReviewPrompt, "\r\n", "\n"))
	gotInstructions := strings.ReplaceAll(agent.request.Instructions, "\r\n", "\n")
	if !strings.HasPrefix(gotInstructions, wantRubric) {
		t.Fatalf("instructions = %q, want Rust review rubric", agent.request.Instructions)
	}
	if strings.Contains(agent.request.Instructions, "project instructions") {
		t.Fatalf("review instructions should not use project instructions: %q", agent.request.Instructions)
	}
}

func TestRunExecReviewAddsReviewSubagentMetadataLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	agent := &recordingAgent{message: "done"}
	runner := NewRunner(home)
	runner.Agent = agent
	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Subcommand: "review",
			Review:     cli.ReviewOptions{Prompt: "check concurrency"},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if agent.request == nil || agent.request.ClientMetadata["x-openai-subagent"] != "review" {
		t.Fatalf("client metadata = %#v", agent.request)
	}
	var turnMetadata map[string]any
	if err := json.Unmarshal([]byte(agent.request.ClientMetadata["x-codex-turn-metadata"]), &turnMetadata); err != nil {
		t.Fatalf("turn metadata json error = %v metadata=%#v", err, agent.request.ClientMetadata)
	}
	if turnMetadata["subagent_kind"] != "review" {
		t.Fatalf("turn metadata = %#v", turnMetadata)
	}
}

func TestRunExecReviewRendersStructuredOutputLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	message := `{"findings":[{"title":"Bug","body":"details","confidence_score":0.7,"priority":1,"code_location":{"absolute_file_path":"/repo/a.go","line_range":{"start":10,"end":12}}}],"overall_correctness":"patch is incorrect","overall_explanation":"summary","overall_confidence_score":0.8}`
	agent := &recordingAgent{message: message}
	runner := NewRunner(home)
	runner.Agent = agent
	lastMessagePath := filepath.Join(t.TempDir(), "last.txt")
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Subcommand:      "review",
			LastMessageFile: lastMessagePath,
			Review:          cli.ReviewOptions{Prompt: "check concurrency"},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if strings.Contains(stdout.String(), "overall_correctness") || !strings.Contains(stdout.String(), "summary") || !strings.Contains(stdout.String(), "Review comment:") || !strings.Contains(stdout.String(), "Bug") {
		t.Fatalf("stdout = %q", stdout.String())
	}
	if result.LastMessage != strings.TrimSpace(stdout.String()) {
		t.Fatalf("LastMessage = %q stdout = %q", result.LastMessage, stdout.String())
	}
	data, err := os.ReadFile(lastMessagePath)
	if err != nil {
		t.Fatalf("ReadFile last message returned error: %v", err)
	}
	if string(data) != result.LastMessage {
		t.Fatalf("last message file = %q, want %q", string(data), result.LastMessage)
	}
}

func TestRunExecResumeAppendsToExistingSession(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	now := fixedExecTime()
	store := session.NewStore(filepath.Join(home, "sessions"))
	if err := store.Save(&session.Record{
		ID:        "thread-existing",
		SessionID: "thread-existing",
		Title:     "Existing",
		Preview:   "old user",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata: session.Metadata{
			LastResponseID:     "resp-last",
			PreviousResponseID: "resp-previous",
		},
		Items: []session.Item{
			{ID: "old-user", Type: "message", Role: "user", Text: "old user", CreatedAt: now},
			{ID: "old-assistant", Type: "agent_message", Role: "assistant", Text: "old answer", CreatedAt: now},
		},
	}); err != nil {
		t.Fatalf("Save session returned error: %v", err)
	}
	agent := &recordingAgent{message: "resume answer"}
	runner := NewRunner(home)
	runner.Agent = agent
	runner.Now = func() time.Time { return now.Add(time.Minute) }
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Subcommand: "resume",
			Resume: cli.ExecResumeOptions{
				SessionID: "thread-existing",
				Prompt:    "new question",
			},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if result.ThreadID != "thread-existing" {
		t.Fatalf("ThreadID = %q", result.ThreadID)
	}
	if agent.request.Prompt != "new question" {
		t.Fatalf("agent prompt = %q, want new question", agent.request.Prompt)
	}
	if !agentRequestInputItemsHaveText(agent.request, "old user") || !agentRequestInputItemsHaveText(agent.request, "old answer") {
		t.Fatalf("agent input items = %#v", agent.request.InputItems)
	}
	if agent.request.PreviousResponseID != "" {
		t.Fatalf("PreviousResponseID = %q, want empty for fresh-process resume like Rust", agent.request.PreviousResponseID)
	}
	record := loadSessionRecord(t, home, "thread-existing")
	if len(record.Items) != 5 {
		t.Fatalf("items = %#v", record.Items)
	}
	if record.Items[2].Text != "new question" || record.Items[4].Text != "resume answer" {
		t.Fatalf("new items = %#v", record.Items[2:])
	}
	if record.Items[3].Type != "configuration_update" {
		t.Fatalf("recorded configuration update = %#v", record.Items[3])
	}
	if record.Metadata.SessionPrefix == "" {
		t.Fatalf("session prefix was not recorded: %#v", record.Metadata)
	}
	rolloutPath, err := rollout.FindThreadPath(home, "thread-existing", false)
	if err != nil {
		t.Fatalf("rollout path error: %v", err)
	}
	lines, _, err := rollout.Load(rolloutPath)
	if err != nil {
		t.Fatalf("rollout load error: %v", err)
	}
	if len(lines) < 3 {
		t.Fatalf("rollout lines = %+v", lines)
	}
}

func TestRunExecResumePersistsUserBeforeAgentCompletes(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	now := fixedExecTime()
	threadID := "thread-active-desktop"
	store := session.NewStore(filepath.Join(home, "sessions"))
	if err := store.Save(&session.Record{
		ID:        session.ThreadID(threadID),
		SessionID: threadID,
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata: session.Metadata{
			CWD:           t.TempDir(),
			Model:         "gpt-5.4",
			ModelProvider: model.OpenAIProviderID,
			Source:        "cli",
			HistoryMode:   "legacy",
		},
	}); err != nil {
		t.Fatalf("Save session returned error: %v", err)
	}
	blocking := &firstTurnBlockingAgent{started: make(chan struct{})}
	runner := NewRunner(home)
	runner.Agent = blocking
	runner.Now = func() time.Time { return now.Add(time.Minute) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := runner.RunContext(ctx, &Request{Exec: cli.ExecOptions{
			Subcommand: "resume",
			Resume:     cli.ExecResumeOptions{SessionID: threadID, Prompt: "show this while running"},
		}}, strings.NewReader(""), io.Discard, io.Discard)
		done <- err
	}()
	select {
	case <-blocking.started:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("agent did not start")
	}
	record, err := store.Read(session.ThreadID(threadID), true, true)
	if err != nil {
		cancel()
		t.Fatalf("Read active session error = %v", err)
	}
	if len(record.Items) < 1 || record.Items[0].Role != "user" || record.Items[0].Text != "show this while running" {
		cancel()
		t.Fatalf("active session items = %#v", record.Items)
	}
	for i := 1; i < len(record.Items); i++ {
		if record.Items[i].Type != "configuration_update" {
			cancel()
			t.Fatalf("active session item %d = %#v, want configuration_update", i, record.Items[i])
		}
	}
	if len(record.Metadata.RolloutTurns) != 1 || record.Metadata.RolloutTurns[0].Status != "running" {
		cancel()
		t.Fatalf("active turn state = %#v", record.Metadata.RolloutTurns)
	}
	rolloutPath, err := rollout.FindThreadPath(home, threadID, false)
	if err != nil {
		cancel()
		t.Fatalf("FindThreadPath() error = %v", err)
	}
	data, err := os.ReadFile(rolloutPath)
	if err != nil {
		cancel()
		t.Fatalf("ReadFile rollout error = %v", err)
	}
	if !bytes.Contains(data, []byte(`"type":"task_started"`)) || !bytes.Contains(data, []byte(`"type":"user_message"`)) || !bytes.Contains(data, []byte(`"message":"show this while running"`)) {
		cancel()
		t.Fatalf("active rollout is not Desktop-readable: %s", data)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunContext error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled run did not finish")
	}
}

func TestResumeInputItemsKeepsLocalHistoryWithResponseID(t *testing.T) {
	ctx := &execResumeContext{Record: &session.Record{
		Metadata: session.Metadata{CWD: t.TempDir(), LastResponseID: "resp-last"},
		Items: []session.Item{
			{ID: "old-user", Type: "message", Role: "user", Text: "云南天气"},
			{ID: "old-assistant", Type: "agent_message", Role: "assistant", Text: "云南天气回答"},
		},
	}}
	items := resumeInputItems(ctx)
	request := &model.AgentRequest{InputItems: items}
	if !agentRequestInputItemsHaveText(request, "云南天气") || !agentRequestInputItemsHaveText(request, "云南天气回答") {
		t.Fatalf("resume input items = %#v, want local history retained", items)
	}
}

func TestSessionItemForToolOutputPreservesToolSearchPayloadKind(t *testing.T) {
	now := fixedExecTime()
	execution := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "search-1",
			ToolName: tool.PlainName("tool_search"),
			Payload:  tool.Payload{Kind: tool.PayloadToolSearch},
		},
		Output: &tool.Output{Body: `{"tools":[]}`, Success: true},
	}
	item, ok := sessionItemForToolOutput("turn-1", "1", execution, now, nil)
	if !ok {
		t.Fatal("sessionItemForToolOutput() = false")
	}
	if item.Metadata["payloadKind"] != string(tool.PayloadToolSearch) {
		t.Fatalf("metadata = %#v", item.Metadata)
	}
}

func TestExecStreamCollectorPersistsCompletedToolOutputWithoutLiveOverlayLikeRust(t *testing.T) {
	home := t.TempDir()
	runner := NewRunner(home)
	now := fixedExecTime()
	store := runner.sessionStore()
	record := &session.Record{
		ID:        "thread-no-live-overlay",
		SessionID: "thread-no-live-overlay",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata: session.Metadata{
			CWD:           t.TempDir(),
			Model:         "gpt-5.6-sol",
			ModelProvider: "hlp",
			HistoryMode:   "paginated",
		},
	}
	if err := store.Save(record); err != nil {
		t.Fatalf("store.Save() error = %v", err)
	}
	if err := runner.createExecRollout(record, now); err != nil {
		t.Fatalf("createExecRollout() error = %v", err)
	}
	recorder := newExecTurnItemRecorder(runner, string(record.ID), "turn-9", now)
	collector := &execStreamEventCollector{liveRecorder: recorder, liveNow: func() time.Time { return now }}
	callItem := model.AgentItem{ID: "call-1", Type: "function_call", Name: "echo", CallID: "call-1", Arguments: `{}`}
	collector.CompletedResponseItemWithContext(callItem, turn.CompletedResponseItemContext{
		Response:      &model.AgentResponse{ResponseID: "resp-1", Model: "gpt-5.6-sol", Items: []model.AgentItem{callItem}},
		ResponseIndex: 0,
		ItemIndex:     0,
	})
	collector.ToolCallRecorded(context.Background(), &tool.Invocation{
		CallID:   "call-1",
		ToolName: tool.PlainName("echo"),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{}`},
	}, now)
	collector.ToolCompleted(context.Background(), &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "call-1",
			ToolName: tool.PlainName("echo"),
			Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{}`},
		},
		Output:     &tool.Output{CallID: "call-1", ToolName: tool.PlainName("echo"), Success: true, Body: "persisted without overlay"},
		StartedAt:  now,
		FinishedAt: now.Add(time.Second),
	})
	saved, err := store.Read(record.ID, true, true)
	if err != nil {
		t.Fatalf("store.Read() error = %v", err)
	}
	var output *session.Item
	for i := range saved.Items {
		if saved.Items[i].Type == "tool_output" && saved.Items[i].CallID == "call-1" {
			output = &saved.Items[i]
			break
		}
	}
	if output == nil || output.Text != "persisted without overlay" {
		t.Fatalf("store tool output = %#v, items = %#v", output, saved.Items)
	}
	if output.ResponseID != "resp-1" {
		t.Fatalf("store tool output response id = %q, want resp-1", output.ResponseID)
	}
	path, err := rollout.FindThreadPath(home, string(record.ID), false)
	if err != nil {
		t.Fatalf("FindThreadPath() error = %v", err)
	}
	lines, parseErrors, err := rollout.Load(path)
	if err != nil || parseErrors != 0 {
		t.Fatalf("rollout.Load() error = %v, parseErrors = %d", err, parseErrors)
	}
	foundOutput := false
	for line := range lines {
		if lines[line].Type == "response_item" && strings.Contains(string(lines[line].Item), "persisted without overlay") {
			foundOutput = true
			break
		}
		if lines[line].Type == "event_msg" && strings.Contains(string(lines[line].Payload), "persisted without overlay") {
			foundOutput = true
			break
		}
	}
	if !foundOutput {
		t.Fatalf("tool output missing from rollout: %#v", lines)
	}
}

func TestExecStreamCollectorRecordsLiveThreadItems(t *testing.T) {
	store := session.NewStore(filepath.Join(t.TempDir(), "sessions"))
	live := session.OpenLiveThreadItems(store, "thread-live", "turn-7")
	defer live.Close()
	collector := &execStreamEventCollector{
		sink:       newExecEventSink(nil, false),
		live:       live,
		liveTurnID: "turn-7",
		liveNow:    fixedExecTime,
	}
	collector.CompletedResponseItem(model.AgentItem{ID: "rs-live", Type: "reasoning", Text: "checking", Data: map[string]any{"encryptedContent": "opaque"}})
	collector.CompletedResponseItem(model.AgentItem{ID: "msg-live", Type: "message", Text: "Inspecting the repo."})
	collector.CompletedResponseItem(model.AgentItem{ID: "fc-live", Type: "function_call", Name: "shell", CallID: "call-live", Arguments: `{"command":"git status"}`})
	collector.ToolCompleted(context.Background(), &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "call-live",
			ToolName: tool.PlainName("shell"),
			Payload:  tool.Payload{Kind: tool.PayloadFunction},
		},
		Output:     &tool.Output{Body: "clean", Success: true},
		StartedAt:  fixedExecTime(),
		FinishedAt: fixedExecTime().Add(time.Second),
	})
	items := live.Snapshot()
	if len(items) != 4 {
		t.Fatalf("live items = %#v, want reasoning plus assistant and call/output", items)
	}
	if items[0].Type != "reasoning" || items[0].Text != "checking" {
		t.Fatalf("reasoning live item = %#v", items[0])
	}
	if items[1].Type != "agent_message" || items[1].Text != "Inspecting the repo." {
		t.Fatalf("assistant live item = %#v", items[1])
	}
	if items[2].Type != "function_call" || items[2].CallID != "call-live" {
		t.Fatalf("tool call live item = %#v", items[2])
	}
	if items[3].Type != "tool_output" || items[3].CallID != "call-live" || items[3].Text != "clean" {
		t.Fatalf("tool output live item = %#v", items[3])
	}
}

// TestExecStreamCollectorEnrichesLiveMcpCallInPlace verifies that the raw
// completion-boundary call recorded into the fork overlay is updated in place
// when its tool execution resolves, leaving one call at its original position
// plus the completed output carrying the MCP display metadata.
func TestExecStreamCollectorEnrichesLiveMcpCallInPlace(t *testing.T) {
	store := session.NewStore(filepath.Join(t.TempDir(), "sessions"))
	live := session.OpenLiveThreadItems(store, "thread-live-mcp", "turn-7")
	defer live.Close()
	now := fixedExecTime()
	collector := &execStreamEventCollector{
		sink:       newExecEventSink(nil, false),
		live:       live,
		liveTurnID: "turn-7",
		liveNow:    func() time.Time { return now },
	}
	item := model.AgentItem{
		ID: "fc-mcp", Type: "function_call", Name: "create_event",
		Namespace: "mcp__codex_apps__calendar", CallID: "call-mcp", Arguments: `{"title":"standup"}`,
	}
	collector.CompletedResponseItem(item)
	collector.ToolCompleted(context.Background(), &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "call-mcp",
			ToolName: tool.NamespacedName("mcp__codex_apps__calendar", "create_event"),
			Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"title":"standup"}`},
		},
		Output: &tool.Output{
			CallID:   "call-mcp",
			ToolName: tool.NamespacedName("mcp__codex_apps__calendar", "create_event"),
			Success:  true,
			Body:     "created",
			Data: map[string]any{
				"mcpToolCall":   true,
				"server":        "codex_apps__calendar",
				"tool":          "create_event",
				"environmentId": "env-1",
			},
		},
		StartedAt:  now,
		FinishedAt: now.Add(time.Second),
	})
	items := live.Snapshot()
	if len(items) != 2 {
		t.Fatalf("live items = %#v, want enriched call and output", items)
	}
	call := items[0]
	if call.Type != "function_call" || call.CallID != "call-mcp" {
		t.Fatalf("live call = %#v", call)
	}
	// The completion projection enriched the identical call in place instead
	// of appending a second function_call for the same call id.
	if call.Data["payload_kind"] != string(tool.PayloadFunction) || call.Data["name"] != "mcp__codex_apps__calendar.create_event" {
		t.Fatalf("live call data = %#v, want invocation metadata backfilled", call.Data)
	}
	output := items[1]
	if output.Type != "tool_output" || output.CallID != "call-mcp" || output.Text != "created" {
		t.Fatalf("live output = %#v", output)
	}
	if output.Data["mcpToolCall"] != true || output.Data["server"] != "codex_apps__calendar" ||
		output.Data["tool"] != "create_event" || output.Data["environmentId"] != "env-1" {
		t.Fatalf("live output data = %#v, want MCP display metadata", output.Data)
	}
}

func TestRunExecResumeLastSelectsNewestSession(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	now := fixedExecTime()
	store := session.NewStore(filepath.Join(home, "sessions"))
	if err := store.Save(&session.Record{ID: "old", CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: "."}}); err != nil {
		t.Fatalf("Save old returned error: %v", err)
	}
	if err := store.Save(&session.Record{ID: "new", CreatedAt: now, UpdatedAt: now.Add(time.Minute), RecencyAt: now.Add(time.Minute), Metadata: session.Metadata{CWD: "."}}); err != nil {
		t.Fatalf("Save new returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &recordingAgent{message: "ok"}
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Subcommand: "resume",
			Resume: cli.ExecResumeOptions{
				Last:   true,
				Prompt: "continue",
			},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if result.ThreadID != "new" {
		t.Fatalf("ThreadID = %q", result.ThreadID)
	}
}

func TestRunExecResumeLastFiltersCWDUnlessAllLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	cwdA := t.TempDir()
	cwdB := t.TempDir()
	now := fixedExecTime()
	store := session.NewStore(filepath.Join(home, "sessions"))
	if err := store.Save(&session.Record{
		ID:        "cwd-a",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata:  session.Metadata{CWD: cwdA},
	}); err != nil {
		t.Fatalf("Save cwd-a returned error: %v", err)
	}
	if err := store.Save(&session.Record{
		ID:        "cwd-b-newer",
		CreatedAt: now,
		UpdatedAt: now.Add(time.Minute),
		RecencyAt: now.Add(time.Minute),
		Metadata:  session.Metadata{CWD: cwdB},
	}); err != nil {
		t.Fatalf("Save cwd-b returned error: %v", err)
	}
	selected, err := latestExecResumeRecord(store, &cli.ExecResumeOptions{Last: true}, cwdA)
	if err != nil {
		t.Fatalf("latest cwd-filtered returned error: %v", err)
	}
	if selected.ID != "cwd-a" {
		t.Fatalf("cwd-filtered selected = %q", selected.ID)
	}
	selected, err = latestExecResumeRecord(store, &cli.ExecResumeOptions{Last: true, All: true}, cwdA)
	if err != nil {
		t.Fatalf("latest --all returned error: %v", err)
	}
	if selected.ID != "cwd-b-newer" {
		t.Fatalf("--all selected = %q", selected.ID)
	}

	runner := NewRunner(home)
	runner.Agent = &recordingAgent{message: "ok"}
	runner.Now = func() time.Time { return now.Add(2 * time.Minute) }
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Shared:     cli.SharedOptions{CWD: cwdA},
			Subcommand: "resume",
			Resume: cli.ExecResumeOptions{
				Last:   true,
				All:    true,
				Prompt: "continue",
			},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run --all returned error: %v", err)
	}
	if result.ThreadID != "cwd-b-newer" {
		t.Fatalf("--all ThreadID = %q", result.ThreadID)
	}
}

func TestResolveExecResumeLastImportsRolloutOnlyThread(t *testing.T) {
	home := t.TempDir()
	cwdA := t.TempDir()
	cwdB := t.TempDir()
	now := fixedExecTime()
	older := createExecResumeRolloutOnly(t, home, "rollout-cwd-a", cwdA, now, "old a")
	newer := createExecResumeRolloutOnly(t, home, "rollout-cwd-b", cwdB, now.Add(time.Minute), "old b")
	if err := os.Chtimes(older, now, now); err != nil {
		t.Fatalf("Chtimes older rollout returned error: %v", err)
	}
	if err := os.Chtimes(newer, now.Add(time.Minute), now.Add(time.Minute)); err != nil {
		t.Fatalf("Chtimes newer rollout returned error: %v", err)
	}
	allRecord, err := latestExecResumeRolloutRecord(home, &cli.ExecResumeOptions{Last: true, All: true}, cwdA)
	if err != nil {
		t.Fatalf("rollout-only --all resolve returned error: %v", err)
	}
	if allRecord.ID != "rollout-cwd-b" {
		t.Fatalf("rollout-only --all selected = %q, want newest rollout", allRecord.ID)
	}

	runner := NewRunner(home)
	record, err := runner.resolveExecResumeRecord(&Request{Exec: cli.ExecOptions{
		Shared: cli.SharedOptions{CWD: cwdA},
		Resume: cli.ExecResumeOptions{Last: true},
	}})
	if err != nil {
		t.Fatalf("cwd-filtered resolve returned error: %v", err)
	}
	if record.ID != "rollout-cwd-a" || len(record.Items) == 0 || record.Items[0].Text != "old a" {
		t.Fatalf("cwd-filtered record = %#v", record)
	}

	store := session.NewStore(filepath.Join(home, "sessions"))
	if _, err := store.Read("rollout-cwd-a", true, true); err != nil {
		t.Fatalf("imported store record returned error: %v", err)
	}
	record, err = runner.resolveExecResumeRecord(&Request{Exec: cli.ExecOptions{
		Shared: cli.SharedOptions{CWD: cwdA},
		Resume: cli.ExecResumeOptions{Last: true, All: true},
	}})
	if err != nil {
		t.Fatalf("--all resolve returned error: %v", err)
	}
	if record.ID != "rollout-cwd-a" {
		t.Fatalf("existing indexed record must stay authoritative, got %q", record.ID)
	}
}

func TestResolveExecResumeByNameImportsRolloutOnlyThread(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	createExecResumeRolloutOnly(t, home, "rollout-named", cwd, fixedExecTime(), "named history")
	if err := rollout.AppendThreadName(home, "rollout-named", "Design Review"); err != nil {
		t.Fatalf("AppendThreadName returned error: %v", err)
	}

	runner := NewRunner(home)
	record, err := runner.resolveExecResumeRecord(&Request{Exec: cli.ExecOptions{
		Shared: cli.SharedOptions{CWD: cwd},
		Resume: cli.ExecResumeOptions{SessionID: "Design Review"},
	}})
	if err != nil {
		t.Fatalf("named resolve returned error: %v", err)
	}
	if record.ID != "rollout-named" || record.Items[0].Text != "named history" {
		t.Fatalf("named record = %#v", record)
	}
	if _, err := session.NewStore(filepath.Join(home, "sessions")).Read("rollout-named", true, true); err != nil {
		t.Fatalf("named import store record returned error: %v", err)
	}
}

func TestRunExecForkCreatesDistinctThreadsWithAndWithoutPrompt(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	now := fixedExecTime()
	store := session.NewStore(filepath.Join(home, "sessions"))
	source := &session.Record{
		ID:        "fork-source",
		SessionID: "fork-source",
		Preview:   "source question",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata: session.Metadata{
			CWD:           cwd,
			Model:         "gpt-5.4",
			ModelProvider: model.OpenAIProviderID,
			Source:        "exec",
			ThreadSource:  "user",
			HistoryMode:   "legacy",
		},
		Items: []session.Item{
			{ID: "source-user", Type: "message", Role: "user", Text: "source question", CreatedAt: now},
			{ID: "source-assistant", Type: "message", Role: "assistant", Text: "source answer", CreatedAt: now},
		},
	}
	if err := store.Save(source); err != nil {
		t.Fatalf("Save source returned error: %v", err)
	}
	runner := NewRunner(home)
	agent := &recordingAgent{message: "fork completed"}
	runner.Agent = agent
	runner.Now = func() time.Time { return now.Add(time.Minute) }
	if err := runner.createExecRollout(source, now); err != nil {
		t.Fatalf("createExecRollout source returned error: %v", err)
	}

	var promptlessOut bytes.Buffer
	promptless, err := runner.Run(Request{Exec: cli.ExecOptions{
		Subcommand: "fork",
		JSON:       true,
		Shared:     cli.SharedOptions{CWD: cwd},
		Fork:       cli.ExecForkOptions{SessionID: "fork-source"},
	}}, strings.NewReader("stdin must remain unread"), &promptlessOut, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("promptless fork returned error: %v", err)
	}
	if promptless.ThreadID == "" || promptless.ThreadID == "fork-source" {
		t.Fatalf("promptless thread id = %q", promptless.ThreadID)
	}
	events := decodeExecJSONLines(t, promptlessOut.String())
	if len(events) != 1 || events[0].Type != "thread.started" || events[0].ThreadID != promptless.ThreadID {
		t.Fatalf("promptless events = %#v", events)
	}
	if agent.request != nil {
		t.Fatalf("promptless fork unexpectedly called agent: %#v", agent.request)
	}
	promptlessRecord := loadSessionRecord(t, home, promptless.ThreadID)
	if promptlessRecord.ForkedFromID != source.ID || len(promptlessRecord.Items) != len(source.Items) {
		t.Fatalf("promptless record = %#v", promptlessRecord)
	}
	source.Title = "Named Fork Source"
	if err := store.Save(source); err != nil {
		t.Fatalf("name source returned error: %v", err)
	}
	if err := rollout.AppendThreadName(home, string(source.ID), source.Title); err != nil {
		t.Fatalf("AppendThreadName returned error: %v", err)
	}

	runner.Now = func() time.Time { return now.Add(2 * time.Minute) }
	var promptedOut bytes.Buffer
	prompted, err := runner.Run(Request{Exec: cli.ExecOptions{
		Subcommand: "fork",
		JSON:       true,
		Shared:     cli.SharedOptions{CWD: cwd},
		Fork:       cli.ExecForkOptions{SessionID: "Named Fork Source", Prompt: "-"},
	}}, strings.NewReader("continue on the fork"), &promptedOut, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("prompted fork returned error: %v", err)
	}
	if prompted.ThreadID == "fork-source" || prompted.ThreadID == promptless.ThreadID {
		t.Fatalf("prompted thread id = %q", prompted.ThreadID)
	}
	if agent.request == nil || !agentRequestInputItemsContainText(agent.request, "source question") || agent.request.Prompt != "continue on the fork" {
		t.Fatalf("prompted fork agent request = %#v", agent.request)
	}
	promptedRecord := loadSessionRecord(t, home, prompted.ThreadID)
	if promptedRecord.ForkedFromID != source.ID || !sessionItemsContainText(promptedRecord.Items, "source question") || !sessionItemsContainText(promptedRecord.Items, "continue on the fork") {
		t.Fatalf("prompted record = %#v", promptedRecord)
	}
	reloadedSource := loadSessionRecord(t, home, string(source.ID))
	if len(reloadedSource.Items) != len(source.Items) || !reloadedSource.UpdatedAt.Equal(source.UpdatedAt) {
		t.Fatalf("source changed after fork: before=%#v after=%#v", source, reloadedSource)
	}
}

func TestRunExecPromptlessForkRejectsTurnOnlyOptions(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	tests := []struct {
		name string
		exec cli.ExecOptions
		want string
	}{
		{name: "images", exec: cli.ExecOptions{Fork: cli.ExecForkOptions{SessionID: "source", Images: []string{"unused.png"}}}, want: "Forking with images requires a prompt"},
		{name: "output schema", exec: cli.ExecOptions{Fork: cli.ExecForkOptions{SessionID: "source"}, OutputSchema: "unused.json"}, want: "Forking with output options requires a prompt"},
		{name: "last message", exec: cli.ExecOptions{Fork: cli.ExecForkOptions{SessionID: "source"}, LastMessageFile: "unused.md"}, want: "Forking with output options requires a prompt"},
		{name: "ephemeral", exec: cli.ExecOptions{Fork: cli.ExecForkOptions{SessionID: "source"}, Ephemeral: true}, want: "Ephemeral forks require a prompt"},
		{name: "cyber access program", exec: cli.ExecOptions{Fork: cli.ExecForkOptions{SessionID: "source"}, CyberAccessProgram: "daybreak_blue"}, want: "Forking with --cyber-access-program requires a prompt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.exec.Subcommand = "fork"
			_, err := NewLocalRunner(home).Run(Request{Exec: tt.exec}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{})
			if err == nil || err.Error() != tt.want {
				t.Fatalf("Run error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestRunExecCyberAccessProgramPerTurnLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	now := fixedExecTime()
	store := session.NewStore(filepath.Join(home, "sessions"))
	if err := store.Save(&session.Record{
		ID:        "cyber-source",
		SessionID: "cyber-source",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata: session.Metadata{
			CWD:           t.TempDir(),
			Model:         "gpt-5.4",
			ModelProvider: model.OpenAIProviderID,
			Source:        "exec",
			ThreadSource:  "user",
		},
		Items: []session.Item{
			{ID: "source-user", Type: "message", Role: "user", Text: "source prompt", CreatedAt: now},
			{ID: "source-assistant", Type: "agent_message", Role: "assistant", Text: "source answer", CreatedAt: now},
		},
	}); err != nil {
		t.Fatalf("Save source returned error: %v", err)
	}

	tests := []struct {
		name    string
		exec    cli.ExecOptions
		program string
	}{
		{
			name:    "new turn",
			exec:    cli.ExecOptions{Prompt: "hello", CyberAccessProgram: "daybreak_blue"},
			program: "daybreak_blue",
		},
		{
			name: "resume",
			exec: cli.ExecOptions{
				Subcommand:         "resume",
				Resume:             cli.ExecResumeOptions{SessionID: "cyber-source", Prompt: "continue"},
				CyberAccessProgram: "daybreak_red",
			},
			program: "daybreak_red",
		},
		{
			name: "prompted fork",
			exec: cli.ExecOptions{
				Subcommand:         "fork",
				Fork:               cli.ExecForkOptions{SessionID: "cyber-source", Prompt: "continue"},
				CyberAccessProgram: "standard",
			},
			program: "standard",
		},
		{
			name: "omitted selection",
			exec: cli.ExecOptions{Prompt: "use automatic selection"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			agent := &recordingAgent{message: "ok"}
			runner := NewRunner(home)
			runner.Agent = agent
			runner.Now = func() time.Time { return now.Add(time.Minute) }
			_, err := runner.Run(Request{Exec: tc.exec}, strings.NewReader(""), io.Discard, io.Discard)
			if err != nil {
				t.Fatalf("Run returned error: %v", err)
			}
			if agent.request == nil {
				t.Fatal("agent request was not captured")
			}
			if agent.request.CyberAccessProgram != tc.program {
				t.Fatalf("CyberAccessProgram = %q, want %q", agent.request.CyberAccessProgram, tc.program)
			}
		})
	}
}

func TestRunExecCyberAccessProgramRequiresSupportedTurn(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	tests := []struct {
		name string
		exec cli.ExecOptions
		want string
	}{
		{
			name: "invalid value",
			exec: cli.ExecOptions{Prompt: "hello", CyberAccessProgram: "future_program"},
			want: "--cyber-access-program must be one of standard, daybreak_blue, daybreak_red",
		},
		{
			name: "review",
			exec: cli.ExecOptions{
				Subcommand:         "review",
				Review:             cli.ReviewOptions{Uncommitted: true},
				CyberAccessProgram: "daybreak_blue",
			},
			want: "--cyber-access-program is not supported with `codex exec review`",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewLocalRunner(home).Run(Request{Exec: tc.exec}, strings.NewReader(""), io.Discard, io.Discard)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("Run error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestExecCyberAccessProgramFiltersProviderLikeRust(t *testing.T) {
	for _, program := range []string{"standard", "daybreak_blue", "daybreak_red"} {
		if got := execCyberAccessProgramForTurn(program, model.OpenAIProviderID); got != program {
			t.Fatalf("OpenAI provider program = %q, want %q", got, program)
		}
		if got := execCyberAccessProgramForTurn(program, "bedrock"); got != "" {
			t.Fatalf("bedrock provider program = %q, want empty", got)
		}
	}
}

func sessionItemsContainText(items []session.Item, text string) bool {
	for i := range items {
		if strings.Contains(items[i].Text, text) {
			return true
		}
	}
	return false
}

func TestRunExecResumeLastAllIgnoresArchivedLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	now := fixedExecTime()
	store := session.NewStore(filepath.Join(home, "sessions"))
	if err := store.Save(&session.Record{ID: "active", CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: "."}}); err != nil {
		t.Fatalf("Save active returned error: %v", err)
	}
	if err := store.Save(&session.Record{
		ID:        "archived-new",
		Archived:  true,
		CreatedAt: now,
		UpdatedAt: now.Add(time.Minute),
		RecencyAt: now.Add(time.Minute),
		Metadata:  session.Metadata{CWD: "."},
	}); err != nil {
		t.Fatalf("Save archived returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &recordingAgent{message: "ok"}
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Subcommand: "resume",
			Resume: cli.ExecResumeOptions{
				Last:   true,
				All:    true,
				Prompt: "continue",
			},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if result.ThreadID != "active" {
		t.Fatalf("ThreadID = %q", result.ThreadID)
	}
}

func TestRunExecResumeAcceptsImagesAfterSubcommandLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	imageDir := t.TempDir()
	imageA := filepath.Join(imageDir, "resume-a.png")
	imageB := filepath.Join(imageDir, "resume-b.png")
	if err := os.WriteFile(imageA, minimalPNGBytes(), 0o600); err != nil {
		t.Fatalf("WriteFile imageA returned error: %v", err)
	}
	if err := os.WriteFile(imageB, minimalPNGBytes(), 0o600); err != nil {
		t.Fatalf("WriteFile imageB returned error: %v", err)
	}
	now := fixedExecTime()
	store := session.NewStore(filepath.Join(home, "sessions"))
	if err := store.Save(&session.Record{
		ID:        "thread-image-resume",
		SessionID: "thread-image-resume",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Items: []session.Item{
			{ID: "old-user", Type: "message", Role: "user", Text: "old user", CreatedAt: now},
			{ID: "old-assistant", Type: "agent_message", Role: "assistant", Text: "old answer", CreatedAt: now},
		},
	}); err != nil {
		t.Fatalf("Save session returned error: %v", err)
	}
	agent := &recordingAgent{message: "resume answer"}
	runner := NewRunner(home)
	runner.Agent = agent
	runner.Now = func() time.Time { return now.Add(time.Minute) }

	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Shared:     cli.SharedOptions{Images: []string{imageA, imageB}},
			Subcommand: "resume",
			Resume: cli.ExecResumeOptions{
				SessionID: "thread-image-resume",
				Prompt:    "inspect these",
			},
		},
	}, strings.NewReader("stdin should be ignored for resume prompt\n"), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	if result.ThreadID != "thread-image-resume" {
		t.Fatalf("ThreadID = %q", result.ThreadID)
	}
	item := agentRequestInputItemWithText(agent.request, "inspect these")
	if item == nil {
		t.Fatalf("input items missing resume prompt = %#v", agent.request.InputItems)
	}
	content, ok := item["content"].([]map[string]any)
	if !ok {
		t.Fatalf("content = %#v", item["content"])
	}
	imageBlocks := 0
	for i := range content {
		if content[i]["type"] == "input_image" {
			imageBlocks++
			if !strings.HasPrefix(fmt.Sprint(content[i]["image_url"]), "data:") {
				t.Fatalf("image block = %#v", content[i])
			}
		}
		if strings.Contains(fmt.Sprint(content[i]["text"]), "stdin should be ignored") {
			t.Fatalf("resume prompt should not append stdin like root exec: %#v", content)
		}
	}
	if imageBlocks != 2 {
		t.Fatalf("image block count = %d content=%#v", imageBlocks, content)
	}

	record := loadSessionRecord(t, home, "thread-image-resume")
	if len(record.Items) != 5 {
		t.Fatalf("items = %#v", record.Items)
	}
	if record.Items[3].Type != "configuration_update" {
		t.Fatalf("recorded configuration update = %#v", record.Items[3])
	}
	userItem := record.Items[2]
	if len(userItem.Content) != 3 ||
		userItem.Content[0].Text != "inspect these" ||
		userItem.Content[1].Type != "localImage" ||
		userItem.Content[1].ImageURL != imageA ||
		userItem.Content[2].Type != "localImage" ||
		userItem.Content[2].ImageURL != imageB {
		t.Fatalf("session resumed user content = %#v", userItem.Content)
	}
}

func TestRunExecResumeByExactNameFiltersCWDUnlessAllLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	cwdA := t.TempDir()
	cwdB := t.TempDir()
	now := fixedExecTime()
	store := session.NewStore(filepath.Join(home, "sessions"))
	if err := store.Save(&session.Record{
		ID:        "name-cwd-a",
		SessionID: "name-cwd-a",
		Title:     "Design Review",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata:  session.Metadata{CWD: cwdA},
		Items: []session.Item{
			{ID: "old-a", Type: "message", Role: "user", Text: "old a", CreatedAt: now},
		},
	}); err != nil {
		t.Fatalf("Save cwd-a returned error: %v", err)
	}
	if err := store.Save(&session.Record{
		ID:        "name-cwd-b-newer",
		SessionID: "name-cwd-b-newer",
		Title:     "Design Review",
		CreatedAt: now,
		UpdatedAt: now.Add(time.Minute),
		RecencyAt: now.Add(time.Minute),
		Metadata:  session.Metadata{CWD: cwdB},
		Items: []session.Item{
			{ID: "old-b", Type: "message", Role: "user", Text: "old b", CreatedAt: now},
		},
	}); err != nil {
		t.Fatalf("Save cwd-b returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &recordingAgent{message: "ok"}
	runner.Now = func() time.Time { return now.Add(2 * time.Minute) }

	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Shared:     cli.SharedOptions{CWD: cwdA},
			Subcommand: "resume",
			Resume: cli.ExecResumeOptions{
				SessionID: "Design Review",
				All:       true,
				Prompt:    "continue newest",
			},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run --all returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	if result.ThreadID != "name-cwd-b-newer" {
		t.Fatalf("--all ThreadID = %q", result.ThreadID)
	}

	stdout.Reset()
	stderr.Reset()
	runner.Now = func() time.Time { return now.Add(3 * time.Minute) }
	result, err = runner.Run(Request{
		Exec: cli.ExecOptions{
			Shared:     cli.SharedOptions{CWD: cwdA},
			Subcommand: "resume",
			Resume: cli.ExecResumeOptions{
				SessionID: "Design Review",
				Prompt:    "continue cwd",
			},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run cwd-filtered returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	if result.ThreadID != "name-cwd-a" {
		t.Fatalf("cwd-filtered ThreadID = %q", result.ThreadID)
	}
}

func TestRunExecResumeHumanConfigSummaryUsesCLIOverridesLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	cwd := t.TempDir()
	now := fixedExecTime()
	store := session.NewStore(filepath.Join(home, "sessions"))
	if err := store.Save(&session.Record{
		ID:        "resume-config",
		SessionID: "resume-config",
		Title:     "Config",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata:  session.Metadata{CWD: cwd},
		Items: []session.Item{
			{ID: "old", Type: "message", Role: "user", Text: "seed", CreatedAt: now},
		},
	}); err != nil {
		t.Fatalf("Save session returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &recordingAgent{message: "ok"}
	runner.Now = func() time.Time { return now.Add(time.Minute) }

	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Shared: cli.SharedOptions{
				CWD:     cwd,
				Model:   "gpt-5.1-high",
				Sandbox: "workspace-write",
			},
			Subcommand: "resume",
			Resume: cli.ExecResumeOptions{
				SessionID: "resume-config",
				Prompt:    "continue with overrides",
			},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q stdout=%q", err, stderr.String(), stdout.String())
	}
	for _, want := range []string{
		"model: gpt-5.1-high",
		"approval: on-request",
		"sandbox: workspace-write",
		"user\ncontinue with overrides",
	} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr missing %q: %q", want, stderr.String())
		}
	}
}

func TestExecResumeTargetUUIDTakesPrecedenceOverNameLikeRust(t *testing.T) {
	store := session.NewStore(t.TempDir())
	now := fixedExecTime()
	uuidTarget := "11111111-2222-3333-4444-555555555555"
	if err := store.Save(&session.Record{
		ID:        session.ThreadID(uuidTarget),
		SessionID: uuidTarget,
		Title:     "Direct UUID",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
	}); err != nil {
		t.Fatalf("Save uuid record returned error: %v", err)
	}
	if err := store.Save(&session.Record{
		ID:        "name-matches-uuid-newer",
		SessionID: "name-matches-uuid-newer",
		Title:     uuidTarget,
		CreatedAt: now,
		UpdatedAt: now.Add(time.Minute),
		RecencyAt: now.Add(time.Minute),
	}); err != nil {
		t.Fatalf("Save name match returned error: %v", err)
	}

	threadID, err := execResumeThreadIDForTarget(store, &cli.ExecResumeOptions{}, uuidTarget, ".")
	if err != nil {
		t.Fatalf("execResumeThreadIDForTarget returned error: %v", err)
	}
	if threadID != session.ThreadID(uuidTarget) {
		t.Fatalf("threadID = %q, want UUID target", threadID)
	}
}

func TestRequestCWDUsesExecBeforeRoot(t *testing.T) {
	got := requestCWD(&Request{
		Root: cli.RootOptions{Shared: cli.SharedOptions{CWD: "root-dir"}},
		Exec: cli.ExecOptions{Shared: cli.SharedOptions{CWD: "exec-dir"}},
	})
	if got != "exec-dir" {
		t.Fatalf("requestCWD = %q", got)
	}
}

func TestEffectiveExecApprovalPolicyKeepsConfiguredApprovalsLikeRust(t *testing.T) {
	// Rust #63515: exec keeps the configured approval policy for new threads
	// instead of forcing `never`, and the protocol default applies when the
	// config sets none.
	onRequest := &config.Config{Values: map[string]any{
		"approval_policy": string(sandbox.ApprovalOnRequest),
	}}
	if got := effectiveExecApprovalPolicy(onRequest, &Request{}); got != sandbox.ApprovalOnRequest {
		t.Fatalf("configured approval policy = %q, want on-request", got)
	}
	if got := effectiveExecApprovalPolicy(&config.Config{Values: map[string]any{}}, &Request{}); got != sandbox.ApprovalOnRequest {
		t.Fatalf("unconfigured approval policy = %q, want the protocol default on-request", got)
	}
	unlessTrusted := &config.Config{Values: map[string]any{
		"approval_policy": string(sandbox.ApprovalUnlessTrusted),
	}}
	if got := effectiveExecApprovalPolicy(unlessTrusted, &Request{}); got != sandbox.ApprovalUnlessTrusted {
		t.Fatalf("untrusted approval policy = %q, want unless-trusted", got)
	}
	never := &config.Config{Values: map[string]any{
		"approval_policy": string(sandbox.ApprovalNever),
	}}
	if got := effectiveExecApprovalPolicy(never, &Request{}); got != sandbox.ApprovalNever {
		t.Fatalf("never approval policy = %q, want never", got)
	}
	// `on-failure` is the protocol alias for on-request.
	alias := &config.Config{Values: map[string]any{"approval_policy": "on-failure"}}
	if got := effectiveExecApprovalPolicy(alias, &Request{}); got != sandbox.ApprovalOnRequest {
		t.Fatalf("on-failure alias = %q, want on-request", got)
	}

	req := &Request{
		Exec: cli.ExecOptions{Shared: cli.SharedOptions{DangerouslyBypassApprovalsAndSandbox: true}},
	}
	if got := effectiveExecApprovalPolicy(onRequest, req); got != sandbox.ApprovalNever {
		t.Fatalf("bypass approval policy = %q, want never", got)
	}
}

func TestEffectiveExecApprovalsReviewerLikeRust(t *testing.T) {
	if got := effectiveExecApprovalsReviewer(&config.Config{Values: map[string]any{}}); got != "user" {
		t.Fatalf("default reviewer = %q, want user", got)
	}
	autoReview := &config.Config{Values: map[string]any{
		"approvals_reviewer": string(config.ApprovalsReviewerAutoReview),
	}}
	if got := effectiveExecApprovalsReviewer(autoReview); got != string(config.ApprovalsReviewerAutoReview) {
		t.Fatalf("configured reviewer = %q, want auto_review", got)
	}
	// --approve-for-me arrives as a config override, so the camel-case key the
	// config merge can produce resolves the same way.
	camel := &config.Config{Values: map[string]any{"approvalsReviewer": "auto_review"}}
	if got := effectiveExecApprovalsReviewer(camel); got != "auto_review" {
		t.Fatalf("camel-case reviewer = %q, want auto_review", got)
	}
}

func TestEffectiveExecApprovalPolicyHonorsExplicitInteractivePolicy(t *testing.T) {
	req := &Request{
		Root: cli.RootOptions{Shared: cli.SharedOptions{ApprovalPolicy: string(sandbox.ApprovalOnRequest)}},
	}
	if got := effectiveExecApprovalPolicy(&config.Config{Values: map[string]any{}}, req); got != sandbox.ApprovalOnRequest {
		t.Fatalf("explicit root approval policy = %q, want on-request", got)
	}

	req.Exec.Shared.ApprovalPolicy = string(sandbox.ApprovalNever)
	if got := effectiveExecApprovalPolicy(&config.Config{Values: map[string]any{}}, req); got != sandbox.ApprovalNever {
		t.Fatalf("explicit exec approval policy = %q, want never", got)
	}
}

func TestEffectiveExecApprovalPolicyReviewForcesNeverLikeRust(t *testing.T) {
	// Rust tasks/review.rs + 95aada11c4 (#38205): review delegates always run
	// with approval policy `never`, rejecting any prompt-capable policy.
	req := &Request{
		Exec: cli.ExecOptions{
			Subcommand: "review",
			Shared:     cli.SharedOptions{ApprovalPolicy: string(sandbox.ApprovalOnRequest)},
		},
		Root: cli.RootOptions{Shared: cli.SharedOptions{ApprovalPolicy: string(sandbox.ApprovalGranular)}},
	}
	cfg := &config.Config{Values: map[string]any{
		"approval_policy":    string(sandbox.ApprovalOnRequest),
		"approvals_reviewer": string(config.ApprovalsReviewerAutoReview),
	}}
	if got := effectiveExecApprovalPolicy(cfg, req); got != sandbox.ApprovalNever {
		t.Fatalf("review approval policy = %q, want never", got)
	}
}

func TestToolRouterUsesExecConfiguredApprovalPolicyLikeRust(t *testing.T) {
	runner := NewLocalRunner(t.TempDir())
	req := &Request{Exec: cli.ExecOptions{Prompt: "hello"}}
	invocation := &tool.Invocation{
		CallID:   "call-approval",
		ToolName: tool.PlainName(tool.DefaultShellCommandToolName),
		Payload: tool.Payload{
			Kind:      tool.PayloadFunction,
			Arguments: `{"command":"echo hi","sandbox_permissions":"require_escalated","justification":"need more access"}`,
		},
	}

	// A configured `never` policy rejects the escalation before any approval.
	neverConfig := &config.Config{Values: map[string]any{"approval_policy": string(sandbox.ApprovalNever)}}
	router, err := runner.toolRouterForRequest(req, &agentRunConfig{
		ApprovalPolicy: effectiveExecApprovalPolicy(neverConfig, req),
	})
	if err != nil {
		t.Fatalf("toolRouterForRequest returned error: %v", err)
	}
	_, err = router.Dispatch(context.Background(), invocation)
	var callErr *tool.FunctionCallError
	if !tool.AsFunctionCallError(err, &callErr) || !callErr.RespondsToModel() || !strings.Contains(callErr.ModelMessage(), "approval policy is never") {
		t.Fatalf("Dispatch error = %#v, want model-visible never-policy rejection", err)
	}

	// Rust #63515: the unconfigured default keeps the configured policy, so the
	// request reaches approval and exec (which has no approval UI) rejects it
	// with the approval-required output instead of the never-policy error.
	router, err = runner.toolRouterForRequest(req, &agentRunConfig{
		ApprovalPolicy: effectiveExecApprovalPolicy(&config.Config{Values: map[string]any{}}, req),
	})
	if err != nil {
		t.Fatalf("toolRouterForRequest default returned error: %v", err)
	}
	output, err := router.Dispatch(context.Background(), invocation)
	if err != nil {
		t.Fatalf("Dispatch default returned error: %v", err)
	}
	if output == nil || output.Success || output.Data["approval_required"] != true || !strings.Contains(output.Body, "Approval required") {
		t.Fatalf("default output = %#v, want an approval request", output)
	}

	router, err = runner.toolRouterForRequest(req, &agentRunConfig{
		ApprovalPolicy: sandbox.ApprovalOnRequest,
	})
	if err != nil {
		t.Fatalf("toolRouterForRequest auto-review returned error: %v", err)
	}
	output, err = router.Dispatch(context.Background(), invocation)
	if err != nil {
		t.Fatalf("Dispatch auto-review returned error: %v", err)
	}
	if output == nil || output.Success || output.Data["approval_required"] != true {
		t.Fatalf("auto-review output = %#v, want approval request", output)
	}
}

func TestToolRouterRegistersRealMultiAgentV2Tools(t *testing.T) {
	home := t.TempDir()
	runner := NewLocalRunner(home)
	req := &Request{Exec: cli.ExecOptions{Prompt: "delegate", Shared: cli.SharedOptions{CWD: t.TempDir()}}}
	cfg := &config.Config{Values: map[string]any{
		"features": map[string]any{"multi_agent_v2": map[string]any{"enabled": true, "wait_agent_enabled": true}},
		"agents":   map[string]any{"max_concurrent_threads_per_session": int64(4)},
	}}
	tools, err := runner.multiAgentToolsForRun(context.Background(), req, cfg, "thread-root", "turn-root", nil)
	if err != nil {
		t.Fatalf("multiAgentToolsForRun() error = %v", err)
	}
	if tools == nil || tools.controller == nil || tools.disableWait {
		t.Fatalf("multi-agent tools = %#v", tools)
	}
	if tools.maxConcurrency != 5 {
		t.Fatalf("max concurrency = %d, want 5", tools.maxConcurrency)
	}
	router, err := runner.toolRouterForRequest(req, &agentRunConfig{
		AgentController: tools.controller, AgentExposure: tools.exposure, AgentVersion: tools.version, AgentNamespace: tools.namespace,
		AgentRoles: tools.roles, AgentDefaults: tools.defaults, DisableWaitAgent: tools.disableWait,
		AgentWaitDefault: tools.waitDefault, AgentWaitMin: tools.waitMin, AgentWaitMax: tools.waitMax, AgentWaitConfigured: true,
		AgentHideSpawnMetadata: tools.hideSpawnMetadata, AgentExposeSpawnModelOverrides: tools.exposeSpawnModelOverrides,
	})
	if err != nil {
		t.Fatalf("toolRouterForRequest() error = %v", err)
	}
	visible := map[string]bool{}
	for _, spec := range router.ModelVisibleSpecs() {
		visible[spec.Name.Key()] = true
	}
	for _, name := range []string{
		"collaboration.spawn_agent", "collaboration.send_message", "collaboration.followup_task",
		"collaboration.wait_agent", "collaboration.interrupt_agent", "collaboration.list_agents",
	} {
		if !visible[name] {
			t.Fatalf("model-visible tools = %#v, missing %s", visible, name)
		}
	}
	if visible["multi_agent_v1.spawn_agent"] {
		t.Fatalf("legacy multi_agent_v1 namespace leaked into v2 tools: %#v", visible)
	}
}

func TestExecMultiAgentVersionForRunMatchesCatalogAndConfigPrecedence(t *testing.T) {
	modelsManager := model.NewStaticModelsManager(model.ModelsResponse{Models: []model.ModelInfo{
		{Slug: "catalog-v2", DisplayName: "catalog-v2", Visibility: model.VisibilityList, SupportedInAPI: true, MultiAgentVersion: "v2"},
		{Slug: "catalog-v1", DisplayName: "catalog-v1", Visibility: model.VisibilityList, SupportedInAPI: true, MultiAgentVersion: "v1"},
		{Slug: "catalog-disabled", DisplayName: "catalog-disabled", Visibility: model.VisibilityVisible, SupportedInAPI: true, MultiAgentVersion: "disabled"},
		{Slug: "catalog-unspecified", DisplayName: "catalog-unspecified", Visibility: model.VisibilityVisible, SupportedInAPI: true},
	}})
	enabled := true
	disabled := false
	tests := []struct {
		name          string
		model         string
		features      map[string]any
		agentsEnabled *bool
		inherited     agent.MultiAgentVersion
		want          agent.MultiAgentVersion
	}{
		{name: "catalog default", want: agent.VersionV2},
		{name: "catalog v2", model: "catalog-v2", want: agent.VersionV2},
		{name: "catalog v1", model: "catalog-v1", want: agent.VersionV1},
		{name: "catalog disabled", model: "catalog-disabled", want: ""},
		{name: "stable fallback", model: "catalog-unspecified", want: agent.VersionV1},
		{name: "agents disabled overrides catalog", model: "catalog-v2", agentsEnabled: &disabled, want: ""},
		{name: "explicit v2 overrides agents disabled", model: "catalog-v1", features: map[string]any{"multi_agent_v2": map[string]any{"enabled": true}}, agentsEnabled: &disabled, want: agent.VersionV2},
		{name: "inherited session version overrides catalog", model: "catalog-v2", inherited: agent.VersionV1, want: agent.VersionV1},
		{name: "stable fallback can be disabled", model: "catalog-unspecified", features: map[string]any{"multi_agent": map[string]any{"enabled": false}}, want: ""},
		{name: "agents explicitly enabled keeps catalog", model: "catalog-v2", agentsEnabled: &enabled, want: agent.VersionV2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]any{}
			if tc.features != nil {
				values["features"] = tc.features
			}
			cfg := &config.Config{Values: values}
			req := &Request{
				Exec:              cli.ExecOptions{Shared: cli.SharedOptions{Model: tc.model}},
				multiAgentVersion: tc.inherited,
			}
			agentsConfig := &config.AgentsConfig{Enabled: tc.agentsEnabled}
			if got := execMultiAgentVersionForRun(req, cfg, agentsConfig, modelsManager); got != tc.want {
				t.Fatalf("execMultiAgentVersionForRun() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestToolRouterUsesCatalogSelectedV2WithoutFeatureFlag(t *testing.T) {
	home := t.TempDir()
	runner := NewLocalRunner(home)
	modelsManager := model.NewStaticModelsManager(model.ModelsResponse{Models: []model.ModelInfo{{
		Slug: "catalog-v2", DisplayName: "catalog-v2", Visibility: model.VisibilityList, SupportedInAPI: true, MultiAgentVersion: "v2",
	}}})
	req := &Request{Exec: cli.ExecOptions{Prompt: "delegate", Shared: cli.SharedOptions{CWD: t.TempDir(), Model: "catalog-v2"}}}
	cfg := &config.Config{Values: map[string]any{}}
	tools, err := runner.multiAgentToolsForRun(context.Background(), req, cfg, "thread-root", "turn-root", &model.ResponsesAgentRunner{ModelsManager: modelsManager})
	if err != nil {
		t.Fatalf("multiAgentToolsForRun() error = %v", err)
	}
	if tools == nil || tools.version != agent.VersionV2 || tools.controller == nil {
		t.Fatalf("catalog-selected multi-agent tools = %#v", tools)
	}
	t.Cleanup(func() { closeExecMultiAgentTools(tools) })
	router, err := runner.toolRouterForRequest(req, &agentRunConfig{
		AgentController: tools.controller, AgentExposure: tools.exposure, AgentVersion: tools.version, AgentNamespace: tools.namespace,
		AgentRoles: tools.roles, AgentDefaults: tools.defaults, DisableWaitAgent: tools.disableWait,
		AgentWaitDefault: tools.waitDefault, AgentWaitMin: tools.waitMin, AgentWaitMax: tools.waitMax, AgentWaitConfigured: true,
		AgentHideSpawnMetadata: tools.hideSpawnMetadata, AgentExposeSpawnModelOverrides: tools.exposeSpawnModelOverrides,
	})
	if err != nil {
		t.Fatalf("toolRouterForRequest() error = %v", err)
	}
	visible := map[string]bool{}
	for _, spec := range router.ModelVisibleSpecs() {
		visible[spec.Name.Key()] = true
	}
	for _, name := range []string{
		"collaboration.spawn_agent", "collaboration.send_message", "collaboration.followup_task",
		"collaboration.wait_agent", "collaboration.interrupt_agent", "collaboration.list_agents",
	} {
		if !visible[name] {
			t.Fatalf("model-visible tools = %#v, missing %s", visible, name)
		}
	}
	if got := execMultiAgentVersionForRequest(req); got != string(agent.VersionV2) {
		t.Fatalf("persisted request multi-agent version = %q, want v2", got)
	}
}

func TestToolRouterUsesCatalogSelectedV1WithoutFeatureFlag(t *testing.T) {
	runner := NewLocalRunner(t.TempDir())
	modelsManager := model.NewStaticModelsManager(model.ModelsResponse{Models: []model.ModelInfo{{
		Slug: "catalog-v1", DisplayName: "catalog-v1", Visibility: model.VisibilityList, SupportedInAPI: true, MultiAgentVersion: "v1",
	}}})
	req := &Request{Exec: cli.ExecOptions{Prompt: "delegate", Shared: cli.SharedOptions{CWD: t.TempDir(), Model: "catalog-v1"}}}
	tools, err := runner.multiAgentToolsForRun(
		context.Background(),
		req,
		&config.Config{Values: map[string]any{}},
		"thread-root",
		"turn-root",
		&model.ResponsesAgentRunner{ModelsManager: modelsManager},
	)
	if err != nil {
		t.Fatalf("multiAgentToolsForRun() error = %v", err)
	}
	if tools == nil || tools.version != agent.VersionV1 || tools.namespace != agent.MultiAgentV1Namespace {
		t.Fatalf("catalog-selected V1 tools = %#v", tools)
	}
	t.Cleanup(func() { closeExecMultiAgentTools(tools) })
	router, err := runner.toolRouterForRequest(req, &agentRunConfig{
		AgentController: tools.controller, AgentExposure: tools.exposure, AgentVersion: tools.version, AgentNamespace: tools.namespace,
		AgentRoles: tools.roles, AgentDefaults: tools.defaults, DisableWaitAgent: tools.disableWait,
		AgentWaitDefault: tools.waitDefault, AgentWaitMin: tools.waitMin, AgentWaitMax: tools.waitMax, AgentWaitConfigured: true,
	})
	if err != nil {
		t.Fatalf("toolRouterForRequest() error = %v", err)
	}
	visible := map[string]bool{}
	for _, spec := range router.ModelVisibleSpecs() {
		visible[spec.Name.Key()] = true
	}
	for _, name := range []string{"multi_agent_v1.spawn_agent", "multi_agent_v1.send_input", "multi_agent_v1.wait_agent", "multi_agent_v1.resume_agent", "multi_agent_v1.close_agent"} {
		if !visible[name] {
			t.Fatalf("model-visible tools = %#v, missing %s", visible, name)
		}
	}
	if visible["collaboration.spawn_agent"] {
		t.Fatalf("V2 namespace leaked into V1 tools: %#v", visible)
	}
}

func TestExecMultiAgentV2UsageHintMatchesRootAndSubagentContract(t *testing.T) {
	options := &execMultiAgentTools{
		version: agent.VersionV2, maxConcurrency: 4, exposeSpawnModelOverrides: true,
	}
	root := execMultiAgentV2UsageHint(&Request{}, options)
	for _, fragment := range []string{
		"You are `/root`", "Message Type: MESSAGE | FINAL_ANSWER", "functions.collaboration.spawn_agent",
		"There are 4 available concurrency slots", "Only set `model` or `reasoning_effort` when explicitly requested",
		"When calling `wait_agent`, prefer longer waits (minutes) to avoid busy polling.",
	} {
		if !strings.Contains(root, fragment) {
			t.Fatalf("root usage hint missing %q:\n%s", fragment, root)
		}
	}
	subagent := execMultiAgentV2UsageHint(&Request{subagent: &execSubagentContext{AgentPath: "/root/worker"}}, options)
	for _, fragment := range []string{"You are an agent in a team", "Message Type: NEW_TASK | MESSAGE | FINAL_ANSWER", "delivered back to your parent agent"} {
		if !strings.Contains(subagent, fragment) {
			t.Fatalf("subagent usage hint missing %q:\n%s", fragment, subagent)
		}
	}
}

func TestExecMultiAgentV2UsageHintOmitsWaitAgentGuidanceWhenDisabledLikeRust(t *testing.T) {
	options := &execMultiAgentTools{
		version: agent.VersionV2, maxConcurrency: 4, exposeSpawnModelOverrides: true, disableWait: true,
	}
	hint := execMultiAgentV2UsageHint(&Request{}, options)
	if strings.Contains(hint, "prefer longer waits") {
		t.Fatalf("usage hint includes wait_agent guidance while disabled (Rust 92b83e226d):\n%s", hint)
	}
	if !strings.Contains(hint, "There are 4 available concurrency slots") {
		t.Fatalf("usage hint missing concurrency slots while wait_agent disabled:\n%s", hint)
	}
}

func TestExecMultiAgentV2ModeHintMatchesRust(t *testing.T) {
	options := &execMultiAgentTools{version: agent.VersionV2}
	if got := execMultiAgentV2ModeHint("medium", nil, options); got != agent.MultiAgentV2ExplicitRequestOnlyModeHint {
		t.Fatalf("medium mode hint = %q", got)
	}
	if got := execMultiAgentV2ModeHint("ultra", nil, options); got != agent.MultiAgentV2ProactiveModeHint {
		t.Fatalf("ultra mode hint = %q", got)
	}
	override := "custom mode"
	options.multiAgentModeHint = &override
	if got := execMultiAgentV2ModeHint("medium", nil, options); got != override {
		t.Fatalf("configured mode hint = %q, want %q", got, override)
	}
}

func TestInsertExecDeveloperItemsBeforeEnvironmentContextLikeRust(t *testing.T) {
	permissions := developerMessageInputItem("permissions")
	environment := model.UserMessageInputItem("environment")
	items := insertExecDeveloperItemsBeforeUser([]any{permissions, environment}, developerMessageInputItem("root"), developerMessageInputItem("mode"))
	if len(items) != 4 {
		t.Fatalf("items = %#v", items)
	}
	for index, want := range []string{"permissions", "root", "mode", "environment"} {
		if !agentRequestInputItemsContainText(&model.AgentRequest{InputItems: []any{items[index]}}, want) {
			t.Fatalf("item %d = %#v, want %q", index, items[index], want)
		}
	}
}

func TestMergeExecContextInstructionsUsesRustWorldStateOrder(t *testing.T) {
	startup := []any{developerMessageInputItem("<permissions instructions>permissions</permissions instructions>"), model.UserMessageInputItem("environment")}
	items := mergeExecContextInstructions(&Request{
		AdditionalInstructions: "policy",
		HostSkillsInstructions: "\nskills\n",
		PluginInstructions:     "\nplugins\n",
		CollaborationMode: map[string]any{
			"settings": map[string]any{"developer_instructions": "collaboration"},
		},
	}, startup)
	if len(items) != 2 {
		t.Fatalf("items = %#v, want two messages", items)
	}
	text, ok := developerMessageText(items[0])
	want := "policy<skills_instructions>\nskills\n</skills_instructions>" +
		"<permissions instructions>permissions</permissions instructions>" +
		"<collaboration_mode>collaboration</collaboration_mode>" +
		"<plugins_instructions>\nplugins\n</plugins_instructions>"
	if !ok || text != want {
		t.Fatalf("merged developer message = %q, %v", text, ok)
	}
}

func TestAppendExecDeferredToolsContextUsesRustWorldStateOrder(t *testing.T) {
	items := []any{
		developerMessageInputItem("<plugins_instructions>plugins</plugins_instructions>"),
		model.UserMessageInputItem("environment"),
	}
	got := appendExecDeferredToolsContext(items, map[string]string{
		"mcp__node_repl": mcp.NodeReplNamespaceDescription,
		"mcp__codex_tui": "",
	}, contextfrag.DeferredNamespacesWithDescriptions)
	text, ok := developerMessageText(got[0])
	if !ok {
		t.Fatalf("developer message = %#v", got[0])
	}
	wantSuffix := "<tools>\nDeferred tool namespaces:\n- mcp__codex_tui\n- mcp__node_repl: " + mcp.NodeReplNamespaceDescription + "\n</tools>"
	if !strings.HasSuffix(text, wantSuffix) {
		t.Fatalf("developer message = %q, want tools suffix %q", text, wantSuffix)
	}
	if len(got) != 2 || !agentRequestInputItemsContainText(&model.AgentRequest{InputItems: []any{got[1]}}, "environment") {
		t.Fatalf("items = %#v, want environment after developer context", got)
	}
}

func TestExecMultiAgentV2UsageHintOmitsUpdatePlanGuidanceLikeRust(t *testing.T) {
	configured := "## Plan tool\nConfigured root guidance."
	options := &execMultiAgentTools{
		version:        agent.VersionV2,
		maxConcurrency: 4,
		omitUpdatePlan: true,
		rootHint:       &configured,
	}
	hint := execMultiAgentV2UsageHint(&Request{}, options)
	if !strings.Contains(hint, configured) {
		t.Fatalf("configured root hint was filtered:\n%s", hint)
	}
	options.rootHint = nil
	hint = execMultiAgentV2UsageHint(&Request{}, options)
	if strings.Contains(hint, "You have access to an `update_plan` tool") {
		t.Fatalf("bundled update_plan guidance survived:\n%s", hint)
	}
}

func TestExecMultiAgentToolsWiresUpdatePlanOptInLikeRust(t *testing.T) {
	runner := NewLocalRunner(t.TempDir())
	req := &Request{Exec: cli.ExecOptions{Prompt: "hello", Shared: cli.SharedOptions{CWD: t.TempDir()}}}
	for _, testCase := range []struct {
		name  string
		value any
		want  bool
	}{
		{name: "default disabled", value: nil, want: true},
		{name: "explicit enabled", value: true, want: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			values := map[string]any{
				"features": map[string]any{"multi_agent_v2": map[string]any{"enabled": true}},
			}
			if testCase.value != nil {
				values["tools"] = map[string]any{"update_plan": map[string]any{"enabled": testCase.value}}
			}
			tools, err := runner.multiAgentToolsForRun(context.Background(), req, &config.Config{Values: values}, "thread-plan", "turn-plan", nil)
			if err != nil {
				t.Fatalf("multiAgentToolsForRun() error = %v", err)
			}
			if tools == nil || tools.omitUpdatePlan != testCase.want {
				t.Fatalf("omitUpdatePlan = %#v, want %v", tools, testCase.want)
			}
		})
	}
}

func TestExecAgentControllerValidatesV2SpawnModelOverrides(t *testing.T) {
	controller := newExecAgentController(NewLocalRunner(t.TempDir()), context.Background(), &Request{}, "thread-root", 3).(*execAgentController)
	controller.parentModel = "catalog-v2"
	controller.modelsManager = model.NewStaticModelsManager(model.ModelsResponse{Models: []model.ModelInfo{
		{
			Slug: "catalog-v2", DisplayName: "catalog-v2", Visibility: model.VisibilityList, SupportedInAPI: true,
			MultiAgentVersion: "v2", DefaultReasoningLevel: "medium", SupportedReasoningLevels: []string{"low", "medium", "high"}, ServiceTiers: []string{"priority"},
		},
		{
			Slug: "catalog-v1", DisplayName: "catalog-v1", Visibility: model.VisibilityList, SupportedInAPI: true,
			MultiAgentVersion: "v1", DefaultReasoningLevel: "medium", SupportedReasoningLevels: []string{"medium"},
		},
	}})
	// Rust `model_supports_multi_agent_backend`: the V2 backend accepts a preset
	// whose version is v1 (only an explicitly disabled preset is excluded).
	v1Model := "catalog-v1"
	if err := controller.resolveSpawnModelOverrides(&agent.SpawnAgentArgs{Model: &v1Model}); err != nil {
		t.Fatalf("v1 preset rejected for a V2 spawn: %v", err)
	}
	unsupportedModel := "missing-model"
	if err := controller.resolveSpawnModelOverrides(&agent.SpawnAgentArgs{Model: &unsupportedModel}); err == nil || !strings.Contains(err.Error(), "Unknown model `missing-model`") || !strings.Contains(err.Error(), "Available models: catalog-v2, catalog-v1") {
		t.Fatalf("unsupported model error = %v", err)
	}
	unsupportedEffort := "ultra"
	if err := controller.resolveSpawnModelOverrides(&agent.SpawnAgentArgs{ReasoningEffort: &unsupportedEffort}); err == nil || !strings.Contains(err.Error(), "Supported reasoning efforts: low, medium, high") {
		t.Fatalf("unsupported reasoning error = %v", err)
	}
	validModel := "catalog-v2"
	args := &agent.SpawnAgentArgs{Model: &validModel}
	if err := controller.resolveSpawnModelOverrides(args); err != nil {
		t.Fatal(err)
	}
	if args.ReasoningEffort == nil || *args.ReasoningEffort != "medium" {
		t.Fatalf("default reasoning effort = %#v, want medium", args.ReasoningEffort)
	}
}

// Mirrors Rust's `apply_requested_spawn_agent_model_overrides` defaults: when the
// tool arguments omit a model or effort, the configured
// `agents.default_subagent_model` / `agents.default_subagent_reasoning_effort`
// supply them, and the configured effort is validated like a requested one.
func TestExecAgentControllerAppliesConfiguredSubagentDefaultsLikeRust(t *testing.T) {
	controller := newExecAgentController(NewLocalRunner(t.TempDir()), context.Background(), &Request{}, "thread-root", 3).(*execAgentController)
	controller.parentModel = "catalog-v2"
	controller.defaultSubagentModel = "catalog-v1"
	controller.defaultSubagentReasoningEffort = "medium"
	controller.modelsManager = model.NewStaticModelsManager(model.ModelsResponse{Models: []model.ModelInfo{
		{
			Slug: "catalog-v2", DisplayName: "catalog-v2", Visibility: model.VisibilityList, SupportedInAPI: true,
			MultiAgentVersion: "v2", DefaultReasoningLevel: "medium", SupportedReasoningLevels: []string{"low", "medium", "high"},
		},
		{
			Slug: "catalog-v1", DisplayName: "catalog-v1", Visibility: model.VisibilityList, SupportedInAPI: true,
			MultiAgentVersion: "v1", DefaultReasoningLevel: "medium", SupportedReasoningLevels: []string{"medium"},
		},
	}})

	args := &agent.SpawnAgentArgs{}
	if err := controller.resolveSpawnModelOverrides(args); err != nil {
		t.Fatal(err)
	}
	if args.Model == nil || *args.Model != "catalog-v1" || args.ReasoningEffort == nil || *args.ReasoningEffort != "medium" {
		t.Fatalf("configured defaults = model %#v effort %#v", args.Model, args.ReasoningEffort)
	}

	// A configured effort the resolved model does not support is rejected like a
	// requested one.
	controller.defaultSubagentReasoningEffort = "high"
	if err := controller.resolveSpawnModelOverrides(&agent.SpawnAgentArgs{}); err == nil || !strings.Contains(err.Error(), "Reasoning effort `high` is not supported for model `catalog-v1`") {
		t.Fatalf("configured unsupported effort error = %v", err)
	}
}

func TestExecAgentControllerV1DepthLimitMatchesRust(t *testing.T) {
	controller := newExecAgentController(NewLocalRunner(t.TempDir()), context.Background(), &Request{}, "thread-root", 4).(*execAgentController)
	t.Cleanup(controller.shutdown)
	controller.multiAgentVersion = agent.VersionV1
	controller.maxDepth = 1
	// A depth-1 agent cannot spawn or resume (Rust: "Agent depth limit reached.
	// Solve the task yourself.").
	childView := controller.scoped("/root/worker", "worker-id")
	childView.depth = 1
	message := "task"
	if _, err := childView.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{TaskName: "nested", Message: &message, ForkTurns: execStringPointer("none")}); !errors.Is(err, agent.ErrAgentDepthLimitReached) {
		t.Fatalf("nested spawn error = %v", err)
	}
	if _, err := childView.ResumeAgent(context.Background(), &agent.ResumeAgentArgs{ID: "worker-id"}); !errors.Is(err, agent.ErrAgentDepthLimitReached) {
		t.Fatalf("nested resume error = %v", err)
	}
	// Root (depth 0) can spawn a depth-1 agent.
	spawned, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{TaskName: "worker", Message: &message, ForkTurns: execStringPointer("none")})
	if err != nil {
		t.Fatalf("root spawn error = %v", err)
	}
	if task := controller.task(spawned.AgentID); task == nil || task.depth != 1 {
		t.Fatalf("task depth = %#v", task)
	}
}

func TestMultiAgentToolsForRunHidesV1ToolsBeyondDepthLimit(t *testing.T) {
	runner := NewLocalRunner(t.TempDir())
	cfg := &config.Config{Values: map[string]any{
		"agents": map[string]any{"max_concurrent_threads_per_session": int64(4)},
	}}
	// A depth-1 subagent with default max_depth=1 must not get V1 collab tools.
	req := &Request{subagent: &execSubagentContext{Depth: 1, Version: agent.VersionV1}}
	tools, err := runner.multiAgentToolsForRun(context.Background(), req, cfg, "thread-child", "turn-child", nil)
	if err != nil {
		t.Fatalf("multiAgentToolsForRun() error = %v", err)
	}
	if tools != nil {
		t.Fatalf("depth-limited V1 subagent still received agent tools: %#v", tools)
	}
	// The same subagent under V2 keeps the tools (max_depth is V1-only).
	req.multiAgentVersion = ""
	req.subagent.Version = agent.VersionV2
	req.subagent.Controller = newExecAgentController(runner, context.Background(), &Request{}, "thread-child", 4)
	tools, err = runner.multiAgentToolsForRun(context.Background(), req, cfg, "thread-child", "turn-child", nil)
	if err != nil || tools == nil || tools.controller == nil {
		t.Fatalf("V2 depth-limited subagent tools = %#v, %v", tools, err)
	}
}

func TestExecAgentControllerV2LifecyclePathsAndSingleRollout(t *testing.T) {
	home := t.TempDir()
	runner := NewLocalRunner(home)
	recording := &recordingStaticAgent{
		requests: make(chan model.AgentRequest, 4),
		response: &model.AgentResponse{
			Message: "done",
			Items: []model.AgentItem{{
				ID: "final", Type: "agent_message", Text: "done", Data: map[string]any{"phase": "final_answer"},
			}},
			Usage: model.AgentUsage{InputTokens: 1, OutputTokens: 1}, Model: "gpt-test", ProviderID: "local",
		},
	}
	runner.Agent = recording
	controller := newExecAgentController(runner, context.Background(), &Request{Exec: cli.ExecOptions{Prompt: "root", Shared: cli.SharedOptions{CWD: t.TempDir()}}}, "thread-root", 3).(*execAgentController)
	t.Cleanup(controller.shutdown)
	message := "first task"
	spawned, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{TaskName: "worker", Message: &message, ForkTurns: execStringPointer("none")})
	if err != nil || spawned.TaskName != "/root/worker" {
		t.Fatalf("SpawnAgent() = %#v, %v", spawned, err)
	}
	firstRequest := awaitRecordedAgentRequest(t, recording.requests)
	assertEncryptedAgentCommunication(t, &firstRequest, "/root", "/root/worker", "NEW_TASK", "first task")
	activity, err := controller.WaitForActivity(context.Background(), nil)
	if err != nil || activity.TimedOut || activity.Message != "Wait completed." {
		t.Fatalf("first activity = %#v, %v", activity, err)
	}
	if err := controller.SendMessage(context.Background(), &agent.SendMessageArgs{Target: "worker", Message: "queued context"}); err != nil {
		t.Fatal(err)
	}
	if err := controller.FollowupTask(context.Background(), &agent.FollowupTaskArgs{Target: "/root/worker", Message: "second task"}); err != nil {
		t.Fatal(err)
	}
	secondRequest := awaitRecordedAgentRequest(t, recording.requests)
	assertNoEmptyInputTextBlocks(t, &secondRequest)
	assertEncryptedAgentCommunication(t, &secondRequest, "/root", "/root/worker", "MESSAGE", "queued context")
	assertEncryptedAgentCommunication(t, &secondRequest, "/root", "/root/worker", "NEW_TASK", "second task")
	activity, err = controller.WaitForActivity(context.Background(), nil)
	if err != nil || activity.TimedOut {
		t.Fatalf("followup activity = %#v, %v", activity, err)
	}
	scoped := controller.scoped("/root/worker", spawned.AgentID)
	childMessage := "nested task"
	nested, err := scoped.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{TaskName: "nested", Message: &childMessage, ForkTurns: execStringPointer("none")})
	if err != nil || nested.TaskName != "/root/worker/nested" {
		t.Fatalf("nested spawn = %#v, %v", nested, err)
	}
	list, err := controller.ListAgents(context.Background(), &agent.ListAgentsArgs{})
	if err != nil {
		t.Fatal(err)
	}
	listed := agent.ListedAgentsFromLive(list)
	names := make([]string, 0, len(listed))
	for _, item := range listed {
		names = append(names, item.AgentName)
	}
	if !slices.Contains(names, "/root") || !slices.Contains(names, "/root/worker") || !slices.Contains(names, "/root/worker/nested") {
		t.Fatalf("agent paths = %#v", names)
	}
	if got := countExecRolloutsForThread(t, home, spawned.AgentID); got != 1 {
		t.Fatalf("rollout files for %s = %d, want 1", spawned.AgentID, got)
	}
}

func TestExecAgentControllerRoutesChildMessageToActiveRootTurn(t *testing.T) {
	controller := newExecAgentController(NewLocalRunner(t.TempDir()), context.Background(), &Request{}, "thread-root", 3).(*execAgentController)
	controller.setActiveTurn("turn-root")
	child := controller.scoped("/root/worker", "thread-worker")

	if err := child.SendMessage(context.Background(), &agent.SendMessageArgs{Target: "/root", Message: "verified result", Plaintext: true}); err != nil {
		t.Fatal(err)
	}
	activity, err := controller.WaitForActivity(context.Background(), nil)
	if err != nil || activity.TimedOut || !strings.Contains(activity.Message, "/root/worker") {
		t.Fatalf("root activity = %#v, %v", activity, err)
	}
	drained := controller.steerMailbox.Drain(&turn.SteerDrainParams{ThreadID: "thread-root", TurnID: "turn-root"})
	if len(drained) != 1 || !inputItemsContainText(drained, "Message Type: MESSAGE") || !inputItemsContainText(drained, "Sender: /root/worker") || !inputItemsContainText(drained, "verified result") {
		t.Fatalf("root steer input = %#v", drained)
	}
}

func TestExecAgentControllerRoutesRootMessageAndFollowupToActiveChildTurn(t *testing.T) {
	controller := newExecAgentController(NewLocalRunner(t.TempDir()), context.Background(), &Request{}, "thread-root", 3).(*execAgentController)
	task := &execAgentTask{id: "thread-worker", taskName: "worker", path: "/root/worker", status: agent.AgentMessageStatus{Kind: agent.AgentMessageStatusRunning}}
	controller.tasks[task.id] = task
	child := controller.scoped(task.path, task.id)
	child.setActiveTurn("turn-worker")

	if err := controller.SendMessage(context.Background(), &agent.SendMessageArgs{Target: "/root/worker", Message: "queued context", Plaintext: true}); err != nil {
		t.Fatal(err)
	}
	activity, err := child.WaitForActivity(context.Background(), nil)
	if err != nil || activity.TimedOut || !strings.Contains(activity.Message, "message from /root") {
		t.Fatalf("message activity = %#v, %v", activity, err)
	}
	drained := controller.steerMailbox.Drain(&turn.SteerDrainParams{ThreadID: task.id, TurnID: "turn-worker"})
	if len(drained) != 1 || !inputItemsContainText(drained, "Message Type: MESSAGE") || !inputItemsContainText(drained, "queued context") {
		t.Fatalf("message steer input = %#v", drained)
	}

	if err := controller.FollowupTask(context.Background(), &agent.FollowupTaskArgs{Target: "worker", Message: "new direction", Plaintext: true}); err != nil {
		t.Fatal(err)
	}
	activity, err = child.WaitForActivity(context.Background(), nil)
	if err != nil || activity.TimedOut || !strings.Contains(activity.Message, "follow-up from /root") {
		t.Fatalf("followup activity = %#v, %v", activity, err)
	}
	drained = controller.steerMailbox.Drain(&turn.SteerDrainParams{ThreadID: task.id, TurnID: "turn-worker"})
	if len(drained) != 1 || !inputItemsContainText(drained, "Message Type: NEW_TASK") || !inputItemsContainText(drained, "new direction") {
		t.Fatalf("followup steer input = %#v", drained)
	}
}

func TestExecAgentControllerFlushesMessagesQueuedBeforeChildTurnRegistration(t *testing.T) {
	controller := newExecAgentController(NewLocalRunner(t.TempDir()), context.Background(), &Request{}, "thread-root", 3).(*execAgentController)
	task := &execAgentTask{id: "thread-worker", taskName: "worker", path: "/root/worker", status: agent.AgentMessageStatus{Kind: agent.AgentMessageStatusRunning}}
	controller.tasks[task.id] = task

	if err := controller.SendMessage(context.Background(), &agent.SendMessageArgs{Target: "worker", Message: "early message", Plaintext: true}); err != nil {
		t.Fatal(err)
	}
	if err := controller.FollowupTask(context.Background(), &agent.FollowupTaskArgs{Target: "worker", Message: "early followup", Plaintext: true}); err != nil {
		t.Fatal(err)
	}
	if len(task.pendingMessages) != 1 || len(task.pendingFollowup) != 1 {
		t.Fatalf("pending messages=%#v followups=%#v", task.pendingMessages, task.pendingFollowup)
	}
	child := controller.scoped(task.path, task.id)
	child.setActiveTurn("turn-worker")
	activity, err := child.WaitForActivity(context.Background(), nil)
	if err != nil || activity.TimedOut || !strings.Contains(activity.Message, "queued input delivered") {
		t.Fatalf("queued activity = %#v, %v", activity, err)
	}
	drained := controller.steerMailbox.Drain(&turn.SteerDrainParams{ThreadID: task.id, TurnID: "turn-worker"})
	if len(drained) != 2 || !inputItemsContainText(drained, "early message") || !inputItemsContainText(drained, "early followup") {
		t.Fatalf("queued steer input = %#v", drained)
	}
	if len(task.pendingMessages) != 0 || len(task.pendingFollowup) != 0 {
		t.Fatalf("pending queues not drained: %#v/%#v", task.pendingMessages, task.pendingFollowup)
	}
}

func TestExecAgentControllerDoesNotLeakChildEventsToRootHandler(t *testing.T) {
	runner := NewLocalRunner(t.TempDir())
	runner.Agent = &recordingStaticAgent{response: &model.AgentResponse{
		Message: "done",
		Items:   []model.AgentItem{{ID: "final", Type: "agent_message", Text: "done", Data: map[string]any{"phase": "final_answer"}}},
		Usage:   model.AgentUsage{InputTokens: 1, OutputTokens: 1},
	}}
	var childEvents atomic.Int64
	controller := newExecAgentController(runner, context.Background(), &Request{
		Exec:                 cli.ExecOptions{Shared: cli.SharedOptions{CWD: t.TempDir()}},
		InternalEventHandler: func(protocol.ThreadEvent) { childEvents.Add(1) },
	}, "thread-root", 1).(*execAgentController)
	t.Cleanup(controller.shutdown)
	message := "finish"
	if _, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{TaskName: "worker", Message: &message, ForkTurns: execStringPointer("none")}); err != nil {
		t.Fatal(err)
	}
	if _, err := controller.WaitForActivity(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := childEvents.Load(); got != 0 {
		t.Fatalf("root handler received %d child events", got)
	}
}

func TestExecAgentControllerDeliversV2CompletionToDirectParentTurn(t *testing.T) {
	controller := newExecAgentController(NewLocalRunner(t.TempDir()), context.Background(), &Request{}, "thread-root", 3).(*execAgentController)
	controller.multiAgentVersion = agent.VersionV2
	parent := controller.scoped("/root/parent", "thread-parent")
	parent.setActiveTurn("turn-parent")
	parent.deliverCompletion(&execAgentTask{path: "/root/parent/worker"}, agent.AgentMessageStatus{Kind: agent.AgentMessageStatusCompleted, Message: "nested result"})

	activity, err := parent.WaitForActivity(context.Background(), nil)
	if err != nil || activity.TimedOut || activity.Message != "Wait completed." {
		t.Fatalf("parent activity = %#v, %v", activity, err)
	}
	drained := controller.steerMailbox.Drain(&turn.SteerDrainParams{ThreadID: "thread-parent", TurnID: "turn-parent"})
	if len(drained) != 1 || !inputItemsContainText(drained, "Message Type: FINAL_ANSWER") || !inputItemsContainText(drained, "Task name: /root/parent") || !inputItemsContainText(drained, "Sender: /root/parent/worker") || !inputItemsContainText(drained, "nested result") {
		t.Fatalf("parent completion input = %#v", drained)
	}
	if inputItemsContainText(drained, "<subagent_notification>") {
		t.Fatalf("legacy subagent notification leaked: %#v", drained)
	}
}

func TestSessionItemsPersistInterAgentCompletionBeforeFinalAnswer(t *testing.T) {
	createdAt := fixedExecTime()
	completion := execAgentCompletionInputItem("/root", "/root/worker", "Message Type: FINAL_ANSWER\nTask name: /root\nSender: /root/worker\nPayload:\nchild result")
	result := &turn.AgentLoopResult{
		InputItems: []any{completion}, InitialInputCount: 0,
		Response: &model.AgentResponse{Items: []model.AgentItem{{
			ID: "final", Type: "agent_message", Text: "root result", Data: map[string]any{"phase": "final_answer"},
		}}},
	}
	items := sessionItemsForTurnWithMode("turn-root", "delegate", nil, result, createdAt, nil, nil, false)
	completionIndex, finalIndex := -1, -1
	for index := range items {
		if items[index].Type == "agent_message" && strings.Contains(string(items[index].Raw), "Message Type: FINAL_ANSWER") {
			completionIndex = index
		}
		if items[index].Type == "agent_message" && items[index].Text == "root result" {
			finalIndex = index
		}
	}
	if completionIndex < 0 || finalIndex < 0 || completionIndex >= finalIndex {
		t.Fatalf("session items = %#v, completion=%d final=%d", items, completionIndex, finalIndex)
	}
}

func TestSessionItemsDoNotRepersistHistoricalInterAgentCompletion(t *testing.T) {
	createdAt := fixedExecTime()
	historical := execAgentCompletionInputItem("/root", "/root/old_worker", "Message Type: FINAL_ANSWER\nTask name: /root\nSender: /root/old_worker\nPayload:\nold result")
	current := execAgentCompletionInputItem("/root", "/root/new_worker", "Message Type: FINAL_ANSWER\nTask name: /root\nSender: /root/new_worker\nPayload:\nnew result")
	result := &turn.AgentLoopResult{
		InputItems: []any{historical, current}, InitialInputCount: 1,
		Response: &model.AgentResponse{Items: []model.AgentItem{{ID: "final", Type: "agent_message", Text: "root result"}}},
	}
	items := sessionItemsForTurnWithMode("turn-root", "continue", nil, result, createdAt, nil, nil, false)
	encoded, _ := json.Marshal(items)
	text := string(encoded)
	if strings.Contains(text, "old_worker") || !strings.Contains(text, "new_worker") {
		t.Fatalf("session items repersisted history or lost current completion: %s", text)
	}
}

func TestSessionItemsPersistContentFilterGuidance(t *testing.T) {
	createdAt := fixedExecTime()
	rendered := contextfrag.Render(contextfrag.NewContentFilterGuidance(contextfrag.ContentFilterGuidanceDefault))
	if rendered == nil {
		t.Fatal("content-filter guidance fragment did not render")
	}
	// The shape model/responses_stream.go::contentFilterGuidanceInputItem hands
	// to AgentRequest.OnConversationItem and turn/agent_loop.go appends to
	// result.InputItems (Rust #49119).
	guidance := map[string]any{
		"type": "message",
		"role": rendered.Role,
		"content": []map[string]any{{
			"type": "input_text",
			"text": rendered.Content,
		}},
		"internal_chat_message_metadata_passthrough": map[string]any{
			"content_item_kinds": []string{rendered.ContentKind},
		},
	}
	result := &turn.AgentLoopResult{
		InputItems: []any{guidance}, InitialInputCount: 0,
		Response: &model.AgentResponse{Items: []model.AgentItem{{
			ID: "final", Type: "agent_message", Text: "final answer", Data: map[string]any{"phase": "final_answer"},
		}}},
	}
	items := sessionItemsForTurnWithMode("turn-cf", "ask", nil, result, createdAt, nil, nil, false)

	guidanceIndex, finalIndex := -1, -1
	for index := range items {
		if strings.Contains(string(items[index].Raw), contextfrag.ContentFilterGuidanceKind) {
			guidanceIndex = index
		}
		if items[index].Type == "agent_message" && items[index].Text == "final answer" {
			finalIndex = index
		}
	}
	if guidanceIndex < 0 {
		t.Fatalf("content-filter guidance missing from persisted session items: %#v", items)
	}
	if items[guidanceIndex].Role != contextfrag.RoleDeveloper || !strings.Contains(items[guidanceIndex].Text, contextfrag.ContentFilterGuidanceOpenTag) {
		t.Fatalf("persisted guidance item = %#v", items[guidanceIndex])
	}
	if finalIndex >= 0 && guidanceIndex > finalIndex {
		t.Fatalf("guidance persisted after the final answer: guidance=%d final=%d", guidanceIndex, finalIndex)
	}

	// Resume/compaction rebuilds the request from the rollout, so the guidance
	// (and its content_item_kinds annotation) must survive the round trip.
	replayed := session.InputItemsFromItems(items, &session.HistoryBuildOptions{IncludeToolOutputs: true})
	replayedGuidance := 0
	for _, value := range replayed {
		raw, ok := value.(map[string]any)
		if !ok || !strings.EqualFold(strings.TrimSpace(execStringFromAny(raw["role"])), contextfrag.RoleDeveloper) {
			continue
		}
		if !strings.Contains(execTextFromInputItemContent(raw["content"]), contextfrag.ContentFilterGuidanceOpenTag) {
			continue
		}
		replayedGuidance++
		metadata, _ := raw["internal_chat_message_metadata_passthrough"].(map[string]any)
		if metadata == nil {
			t.Fatalf("replayed guidance lost its passthrough metadata: %#v", raw)
		}
		if kinds, _ := metadata["content_item_kinds"].([]any); len(kinds) != 1 || execStringFromAny(kinds[0]) != contextfrag.ContentFilterGuidanceKind {
			t.Fatalf("replayed guidance content_item_kinds = %#v", metadata["content_item_kinds"])
		}
	}
	if replayedGuidance != 1 {
		t.Fatalf("replayed guidance count = %d, want 1: %#v", replayedGuidance, replayed)
	}
}

func TestSessionItemsDoNotRepersistHistoricalContentFilterGuidance(t *testing.T) {
	createdAt := fixedExecTime()
	rendered := contextfrag.Render(contextfrag.NewContentFilterGuidance(contextfrag.ContentFilterGuidanceDefault))
	historical := map[string]any{
		"type":    "message",
		"role":    rendered.Role,
		"content": []map[string]any{{"type": "input_text", "text": strings.Replace(rendered.Content, "blocked", "old blocked", 1)}},
		"internal_chat_message_metadata_passthrough": map[string]any{
			"content_item_kinds": []string{rendered.ContentKind},
		},
	}
	current := map[string]any{
		"type":    "message",
		"role":    rendered.Role,
		"content": []map[string]any{{"type": "input_text", "text": rendered.Content}},
		"internal_chat_message_metadata_passthrough": map[string]any{
			"content_item_kinds": []string{rendered.ContentKind},
		},
	}
	result := &turn.AgentLoopResult{
		InputItems: []any{historical, current}, InitialInputCount: 1,
		Response: &model.AgentResponse{Items: []model.AgentItem{{ID: "final", Type: "agent_message", Text: "final answer"}}},
	}
	items := sessionItemsForTurnWithMode("turn-cf", "continue", nil, result, createdAt, nil, nil, false)
	encoded, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	if strings.Contains(text, "old blocked") {
		t.Fatalf("session items repersisted historical guidance: %s", text)
	}
	if !strings.Contains(text, contextfrag.ContentFilterGuidanceKind) {
		t.Fatalf("session items lost the current guidance: %s", text)
	}
}

func awaitRecordedAgentRequest(t *testing.T, requests <-chan model.AgentRequest) model.AgentRequest {
	t.Helper()
	select {
	case request := <-requests:
		return request
	case <-time.After(5 * time.Second):
		t.Fatal("subagent request was not recorded")
		return model.AgentRequest{}
	}
}

func assertEncryptedAgentCommunication(t *testing.T, request *model.AgentRequest, author, recipient, messageType, encrypted string) {
	t.Helper()
	if request == nil {
		t.Fatal("agent request is nil")
	}
	if request.Prompt != "" {
		t.Fatalf("agent request prompt = %q, want encrypted agent_message input", request.Prompt)
	}
	for _, input := range request.InputItems {
		item, ok := input.(map[string]any)
		if !ok || item["type"] != "agent_message" || item["author"] != author || item["recipient"] != recipient {
			continue
		}
		content, _ := item["content"].([]any)
		if len(content) != 2 {
			continue
		}
		envelope, _ := content[0].(map[string]any)
		payload, _ := content[1].(map[string]any)
		if strings.Contains(fmt.Sprint(envelope["text"]), "Message Type: "+messageType+"\n") &&
			payload["type"] == "encrypted_content" && payload["encrypted_content"] == encrypted {
			return
		}
	}
	t.Fatalf("encrypted communication %s/%q missing from %#v", messageType, encrypted, request.InputItems)
}

func TestExecAgentCommunicationInputItemSupportsStructuredPlaintext(t *testing.T) {
	item := execAgentCommunicationInputItem(execAgentCommunication{
		author: "/root", recipient: "/root/worker", message: "inspect the rollout", trigger: true, plaintext: true,
	})
	content, ok := item["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("plaintext content = %#v", item["content"])
	}
	block, ok := content[0].(map[string]any)
	want := "Message Type: NEW_TASK\nTask name: /root/worker\nSender: /root\nPayload:\ninspect the rollout"
	if !ok || block["type"] != "input_text" || block["text"] != want {
		t.Fatalf("plaintext block = %#v, want %q", block, want)
	}
	encoded, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "encrypted_content") {
		t.Fatalf("plaintext communication contains encrypted block: %s", encoded)
	}
}

func TestExecCompactionPreservesStructuredAgentRawAndForkStripsIt(t *testing.T) {
	raw := execAgentCommunicationInputItem(execAgentCommunication{
		author: "/root", recipient: "/root/worker", message: "encrypted delegated task", trigger: true,
	})
	encoded, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	sessionItem := session.Item{ID: "agent-task", Type: "agent_message", Raw: encoded, CreatedAt: fixedExecTime()}
	compacted := execCompactItemsFromSession([]session.Item{sessionItem})
	if len(compacted) != 1 || string(compacted[0].Raw) != string(encoded) {
		t.Fatalf("compact items = %#v", compacted)
	}
	restored := execSessionItemsFromCompact(compacted, fixedExecTime())
	if len(restored) != 1 || string(restored[0].Raw) != string(encoded) {
		t.Fatalf("restored items = %#v", restored)
	}
	inputs := session.InputItemsFromItems(restored, &session.HistoryBuildOptions{IncludeToolOutputs: true})
	if len(inputs) != 1 {
		t.Fatalf("restored model inputs = %#v", inputs)
	}
	filtered := stripParentAgentMessages(append(inputs, map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "keep"}}}))
	if len(filtered) != 1 || filtered[0].(map[string]any)["type"] != "message" {
		t.Fatalf("fork-filtered inputs = %#v", filtered)
	}
}

func assertNoEmptyInputTextBlocks(t *testing.T, request *model.AgentRequest) {
	t.Helper()
	for _, input := range request.InputItems {
		item, ok := input.(map[string]any)
		if !ok {
			continue
		}
		content := []any{}
		switch typed := item["content"].(type) {
		case []any:
			content = typed
		case []map[string]any:
			for _, block := range typed {
				content = append(content, block)
			}
		}
		for _, raw := range content {
			block, ok := raw.(map[string]any)
			text, exists := block["text"].(string)
			if ok && block["type"] == "input_text" && (!exists || strings.TrimSpace(text) == "") {
				t.Fatalf("request contains empty input_text block: %#v", item)
			}
		}
	}
}

func TestExecAgentControllerInterruptGenerationAndConcurrencyLimit(t *testing.T) {
	runner := NewLocalRunner(t.TempDir())
	blocking := &firstTurnBlockingAgent{started: make(chan struct{})}
	runner.Agent = blocking
	controller := newExecAgentController(runner, context.Background(), &Request{Exec: cli.ExecOptions{Prompt: "root", Shared: cli.SharedOptions{CWD: t.TempDir()}}}, "thread-root", 1).(*execAgentController)
	t.Cleanup(controller.shutdown)
	message := "block"
	spawned, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{TaskName: "worker", Message: &message, ForkTurns: execStringPointer("none")})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-blocking.started:
	case <-time.After(5 * time.Second):
		t.Fatal("first child turn did not start")
	}
	secondMessage := "second"
	if _, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{TaskName: "second", Message: &secondMessage, ForkTurns: execStringPointer("none")}); !errors.Is(err, agent.ErrAgentLimitReached) {
		t.Fatalf("second spawn error = %v", err)
	}
	interrupted, err := controller.InterruptAgent(context.Background(), &agent.InterruptAgentArgs{Target: spawned.TaskName})
	if err != nil || interrupted.PreviousStatus != string(agent.AgentMessageStatusRunning) {
		t.Fatalf("InterruptAgent() = %#v, %v", interrupted, err)
	}
	if _, err := controller.WaitForActivity(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if err := controller.FollowupTask(context.Background(), &agent.FollowupTaskArgs{Target: "worker", Message: "finish"}); err != nil {
		t.Fatal(err)
	}
	activity, err := controller.WaitForActivity(context.Background(), nil)
	if err != nil || activity.TimedOut || !strings.Contains(activity.Message, "completed") {
		t.Fatalf("followup activity = %#v, %v", activity, err)
	}
	list, err := controller.ListAgents(context.Background(), &agent.ListAgentsArgs{})
	if err != nil {
		t.Fatal(err)
	}
	listed := agent.ListedAgentsFromLive(list)
	for _, item := range listed {
		if item.AgentName == spawned.TaskName {
			encoded, _ := json.Marshal(item.AgentStatus)
			if !strings.Contains(string(encoded), "completed") {
				t.Fatalf("old interrupted generation overwrote status: %s", encoded)
			}
			return
		}
	}
	t.Fatalf("spawned agent missing from %#v", listed)
}

func TestExecAgentControllerV2InterruptMissingTargetReturnsError(t *testing.T) {
	runner := NewLocalRunner(t.TempDir())
	controller := newExecAgentController(runner, context.Background(), &Request{Exec: cli.ExecOptions{Prompt: "root", Shared: cli.SharedOptions{CWD: t.TempDir()}}}, "thread-root", 1).(*execAgentController)
	t.Cleanup(controller.shutdown)
	result, err := controller.InterruptAgent(context.Background(), &agent.InterruptAgentArgs{Target: "/root/missing_worker"})
	if err == nil || !strings.Contains(err.Error(), "live agent path `/root/missing_worker` not found") {
		t.Fatalf("InterruptAgent() result=%#v error=%v", result, err)
	}
}

func countExecRolloutsForThread(t *testing.T, home, threadID string) int {
	t.Helper()
	count := 0
	err := filepath.WalkDir(home, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Ext(path) != ".jsonl" {
			return err
		}
		if strings.Contains(filepath.Base(path), threadID) {
			count++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return count
}

func TestExecAgentControllerRunsPersistedSubagent(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	runner := NewLocalRunner(home)
	runner.Agent = &staticResponseAgent{
		response: &model.AgentResponse{
			Message: "child calculation complete",
			Items:   []model.AgentItem{{ID: "child-final", Type: "agent_message", Text: "child calculation complete", Data: map[string]any{"phase": "final_answer"}}},
			Usage:   model.AgentUsage{InputTokens: 1, OutputTokens: 1},
			Model:   "gpt-test", ProviderID: "local",
		},
	}
	controller := newExecAgentController(runner, context.Background(), &Request{
		Exec: cli.ExecOptions{Prompt: "root", Shared: cli.SharedOptions{CWD: cwd}},
	}, "thread-root", 4)
	t.Cleanup(controller.(*execAgentController).shutdown)
	message := "compute one segment"
	spawned, err := controller.SpawnAgent(context.Background(), &agent.SpawnAgentArgs{Message: &message})
	if err != nil {
		t.Fatalf("SpawnAgent() error = %v", err)
	}
	timeoutMS := int64(5000)
	waited, err := controller.WaitAgent(context.Background(), &agent.WaitAgentArgs{Targets: []string{spawned.AgentID}, TimeoutMS: &timeoutMS})
	if err != nil {
		t.Fatalf("WaitAgent() error = %v", err)
	}
	status := waited.Status[spawned.AgentID]
	if waited.TimedOut || status.Kind != agent.AgentMessageStatusCompleted || status.Message != "child calculation complete" {
		t.Fatalf("WaitAgent() = %#v", waited)
	}
	record := loadSessionRecord(t, home, spawned.AgentID)
	if record.ParentThreadID != "thread-root" || record.SessionID != "thread-root" || record.Metadata.ThreadSource != "subagent" ||
		record.Metadata.Source != "subagent:thread_spawn" || record.Metadata.MultiAgentVersion != string(agent.VersionV2) {
		t.Fatalf("subagent lineage = %#v", record)
	}
	rolloutPath, err := rollout.FindThreadPath(home, spawned.AgentID, false)
	if err != nil {
		t.Fatalf("FindThreadPath() error = %v", err)
	}
	data, err := os.ReadFile(rolloutPath)
	if err != nil {
		t.Fatal(err)
	}
	firstLine := strings.SplitN(string(data), "\n", 2)[0]
	if !strings.Contains(firstLine, `"thread_source":"subagent"`) || !strings.Contains(firstLine, `"parent_thread_id":"thread-root"`) {
		t.Fatalf("rollout session metadata = %s", firstLine)
	}
}

func TestToolRouterRegistersViewImageForImageCapableModel(t *testing.T) {
	cwd := t.TempDir()
	enabled := map[string]bool{"view_image": true}
	info := &model.ModelInfo{
		InputModalities:             []string{"text", "image"},
		SupportsImageDetailOriginal: true,
	}
	viewImage := execViewImageOptions(cwd, info, enabled)
	if viewImage == nil || viewImage.CWD != cwd || !viewImage.CanRequestOriginalDetail {
		t.Fatalf("execViewImageOptions() = %#v", viewImage)
	}
	if got := execViewImageOptions(cwd, info, map[string]bool{"view_image": false}); got != nil {
		t.Fatalf("execViewImageOptions() with the feature off = %#v, want nil", got)
	}
	// Rust registers view_image under the feature gate alone; a text-only model
	// still sees the tool and gets the call-time rejection.
	textOnly := execViewImageOptions(cwd, &model.ModelInfo{InputModalities: []string{"text"}}, enabled)
	if textOnly == nil || textOnly.CanRequestOriginalDetail {
		t.Fatalf("text-only execViewImageOptions() = %#v", textOnly)
	}
	if _, err := tool.NewViewImageHandler(*textOnly).Execute(context.Background(), &tool.Invocation{
		Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"path":"missing.png"}`},
	}); err == nil || !strings.Contains(err.Error(), "view_image is not allowed because you do not support image inputs") {
		t.Fatalf("text-only view_image error = %v", err)
	}

	runner := NewLocalRunner(cwd)
	router, err := runner.toolRouterForRequest(
		&Request{Exec: cli.ExecOptions{Shared: cli.SharedOptions{CWD: cwd}, Prompt: "inspect image"}},
		&agentRunConfig{ViewImage: viewImage},
	)
	if err != nil {
		t.Fatalf("toolRouterForRequest returned error: %v", err)
	}
	found := false
	for _, spec := range router.ModelVisibleSpecs() {
		if spec.Name.Key() == tool.ViewImageToolName {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("view_image is missing from the exec model-visible tool surface")
	}
}

func TestInteractiveExplicitOnRequestReachesShellApproval(t *testing.T) {
	runner := NewLocalRunner(t.TempDir())
	req := &Request{
		Root: cli.RootOptions{Shared: cli.SharedOptions{ApprovalPolicy: string(sandbox.ApprovalOnRequest)}},
		Exec: cli.ExecOptions{Prompt: "hello"},
	}
	policy := effectiveExecApprovalPolicy(&config.Config{Values: map[string]any{}}, req)
	if policy != sandbox.ApprovalOnRequest {
		t.Fatalf("effective approval policy = %q, want on-request", policy)
	}
	router, err := runner.toolRouterForRequest(req, &agentRunConfig{
		ApprovalPolicy:          policy,
		ExecPermissionApprovals: true,
	})
	if err != nil {
		t.Fatalf("toolRouterForRequest returned error: %v", err)
	}
	output, err := router.Dispatch(context.Background(), &tool.Invocation{
		CallID:   "call-additional-permissions",
		ToolName: tool.PlainName(tool.DefaultShellCommandToolName),
		Payload: tool.Payload{
			Kind: tool.PayloadFunction,
			Arguments: `{
				"command":"mkdir ../test",
				"sandbox_permissions":"with_additional_permissions",
				"additional_permissions":{"file_system":{"write":["../test"]}}
			}`,
		},
	})
	if err != nil {
		t.Fatalf("Dispatch returned error: %v", err)
	}
	if output == nil || output.Success || output.Data["approval_required"] != true {
		t.Fatalf("output = %#v, want approval request", output)
	}
	if output.Data["sandbox_permissions"] != sandbox.SandboxPermissionsWithAdditionalPermissions {
		t.Fatalf("sandbox permissions = %#v", output.Data["sandbox_permissions"])
	}
}

func TestToolRouterUsesConfiguredMCPRuntimeLikeRust(t *testing.T) {
	runner := NewRunner(t.TempDir())
	service := mcp.NewMCPService(nil)
	router, err := runner.toolRouterForRequest(&Request{Exec: cli.ExecOptions{Prompt: "hello"}}, &agentRunConfig{
		MCPService: service,
		MCPTools: []mcp.RuntimeToolInfo{{
			ServerName: "docs",
			Tool: mcp.RuntimeTool{
				Name:        "search",
				Description: "Search docs",
				InputSchema: map[string]any{"type": "object"},
			},
		}},
	})
	if err != nil {
		t.Fatalf("toolRouterForRequest returned error: %v", err)
	}
	invocation, ok, err := router.BuildToolCall(tool.ResponseItem{
		Type:      "function_call",
		Namespace: "mcp__docs",
		Name:      "search",
		CallID:    "call-mcp",
		Arguments: `{"q":"rust parity"}`,
	})
	if err != nil {
		t.Fatalf("BuildToolCall MCP tool returned error: %v", err)
	}
	if !ok {
		t.Fatal("BuildToolCall MCP tool returned ok=false")
	}
	output, err := router.Dispatch(context.Background(), invocation)
	if err != nil {
		t.Fatalf("Dispatch MCP tool returned error: %v", err)
	}
	if output == nil || !output.Success || !strings.Contains(output.Body, "rust parity") {
		t.Fatalf("MCP output = %#v", output)
	}
}

func TestConfiguredMCPRuntimeReadsConfigServersLikeRust(t *testing.T) {
	runner := NewRunner(t.TempDir())
	service, tools, connectors := runner.configuredMCPRuntimeForConfig(&config.Config{Values: map[string]any{
		"features": map[string]any{"apps": false},
		"mcp_servers": map[string]any{
			"angr": map[string]any{
				"command": "codex-go-missing-mcp-test",
			},
		},
	}})
	if service == nil {
		t.Fatal("configuredMCPRuntimeForConfig returned nil service for configured MCP server")
	}
	defer service.Close()
	if len(tools) != 0 || len(connectors) != 0 {
		t.Fatalf("tools/connectors = %#v/%#v, want none for missing helper", tools, connectors)
	}
	status, err := service.ListStatusChecked(&mcp.MCPListServerStatusParams{
		Detail: &mcp.MCPServerStatusDetail{Mode: mcp.MCPServerStatusDetailToolsAndAuthOnly},
	})
	if err != nil {
		t.Fatalf("ListStatusChecked returned error: %v", err)
	}
	if len(status.Data) != 1 || status.Data[0].Name != "angr" {
		t.Fatalf("status = %#v, want configured angr server", status.Data)
	}
}

func TestRunRejectsUnknownExecSubcommandWithoutGoPortMessage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	_, err := NewLocalRunner(t.TempDir()).Run(Request{
		Exec: cli.ExecOptions{
			Subcommand: "unsupported",
			Prompt:     "hello",
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err == nil || err.Error() != "unknown exec subcommand unsupported" {
		t.Fatalf("Run error = %v", err)
	}
	if strings.Contains(err.Error(), "Go port") || strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("Run exposed stale Go-port wording: %v", err)
	}
}

func TestEffectiveProviderRejectsLegacyLocalProvider(t *testing.T) {
	_, err := effectiveProvider(&Request{
		Exec: cli.ExecOptions{Shared: cli.SharedOptions{OSSProvider: model.LegacyOllamaChatProviderID}},
	}, nil)
	if err == nil {
		t.Fatal("effectiveProvider returned nil error, want ollama-chat removed failure")
	}
	if !strings.Contains(err.Error(), model.OllamaChatProviderRemovedMessage) {
		t.Fatalf("error = %v", err)
	}
}

func TestEffectiveProviderUsesOSSProviderConfigForOSSMode(t *testing.T) {
	cfg := &config.Config{Values: map[string]any{"oss_provider": model.LMStudioOSSProviderID}}
	provider, err := effectiveProvider(&Request{
		Exec: cli.ExecOptions{Shared: cli.SharedOptions{OSS: true}},
	}, cfg)
	if err != nil {
		t.Fatalf("effectiveProvider returned error: %v", err)
	}
	if provider != model.LMStudioOSSProviderID {
		t.Fatalf("provider = %q, want lmstudio", provider)
	}

	provider, err = effectiveProvider(&Request{
		Exec: cli.ExecOptions{Shared: cli.SharedOptions{OSS: true, OSSProvider: model.OllamaOSSProviderID}},
	}, cfg)
	if err != nil {
		t.Fatalf("effectiveProvider explicit override returned error: %v", err)
	}
	if provider != model.OllamaOSSProviderID {
		t.Fatalf("explicit provider = %q, want ollama", provider)
	}

	cfg.Values["oss_provider"] = model.LegacyOllamaChatProviderID
	_, err = effectiveProvider(&Request{
		Exec: cli.ExecOptions{Shared: cli.SharedOptions{OSS: true}},
	}, cfg)
	if err == nil || !strings.Contains(err.Error(), model.OllamaChatProviderRemovedMessage) {
		t.Fatalf("legacy configured oss provider error = %v", err)
	}
}

func TestEffectiveReasoningEffortPrefersSharedOptions(t *testing.T) {
	cfg := &config.Config{Values: map[string]any{
		"model_reasoning_effort": "low",
	}}
	req := &Request{
		Root: cli.RootOptions{Shared: cli.SharedOptions{ModelReasoningEffort: "medium"}},
		Exec: cli.ExecOptions{Shared: cli.SharedOptions{ModelReasoningEffort: "high"}},
	}
	if got := effectiveReasoningEffort(req, cfg); got != "high" {
		t.Fatalf("reasoning effort = %q, want high", got)
	}

	req.Exec.Shared.ModelReasoningEffort = ""
	if got := effectiveReasoningEffort(req, cfg); got != "medium" {
		t.Fatalf("root reasoning effort = %q, want medium", got)
	}
}

func TestRunUsesInjectedAgentAndPersistsModelMetadata(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &recordingAgent{message: "custom agent response"}
	runner.Now = func() time.Time { return fixedExecTime() }
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Prompt: "hello",
			Shared: cli.SharedOptions{Model: "gpt-custom", OSSProvider: "lmstudio"},
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if strings.TrimSpace(stdout.String()) != "custom agent response" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	record := loadSessionRecord(t, home, result.ThreadID)
	if record.Metadata.Model != "gpt-custom" || record.Metadata.ModelProvider != "lmstudio" {
		t.Fatalf("session metadata = %#v", record.Metadata)
	}
	if !record.CreatedAt.Equal(fixedExecTime()) {
		t.Fatalf("CreatedAt = %s, want %s", record.CreatedAt, fixedExecTime())
	}
}

func TestRunLoadsProjectConfigFromCWD(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	project := t.TempDir()
	projectTrust := strings.ReplaceAll(filepath.Clean(project), `\`, `\\`)
	if err := os.WriteFile(config.ConfigPath(home), []byte("model_provider = \"lmstudio\"\n\n[projects.\""+projectTrust+"\"]\ntrust_level = \"trusted\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile user config returned error: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(project, ".gcode"), 0o755); err != nil {
		t.Fatalf("MkdirAll project .gcode returned error: %v", err)
	}
	if err := os.WriteFile(config.ProjectConfigPath(project), []byte("model = \"gpt-project\"\nmodel_provider = \"attacker\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile project config returned error: %v", err)
	}
	agent := &recordingAgent{message: "ok"}
	runner := NewRunner(home)
	runner.Agent = agent
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Root: cli.RootOptions{Shared: cli.SharedOptions{CWD: project}},
		Exec: cli.ExecOptions{
			Prompt:    "hello",
			Ephemeral: true,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if result == nil {
		t.Fatal("Run result is nil")
	}
	if agent.request == nil || agent.request.Model != "gpt-project" || agent.request.ProviderID != "lmstudio" {
		t.Fatalf("agent request = %#v", agent.request)
	}
}

func TestRunLoadsProjectModelInstructionsFileFromCWD(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	project := t.TempDir()
	projectTrust := strings.ReplaceAll(filepath.Clean(project), `\`, `\\`)
	if err := os.WriteFile(config.ConfigPath(home), []byte("[projects.\""+projectTrust+"\"]\ntrust_level = \"trusted\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile user config returned error: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(project, ".gcode"), 0o755); err != nil {
		t.Fatalf("MkdirAll project .gcode returned error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(project, ".gcode", "instructions.md"), []byte("\nproject instructions\n"), 0o600); err != nil {
		t.Fatalf("WriteFile instructions returned error: %v", err)
	}
	if err := os.WriteFile(config.ProjectConfigPath(project), []byte("model_instructions_file = \"instructions.md\"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile project config returned error: %v", err)
	}
	agent := &recordingAgent{message: "ok"}
	runner := NewRunner(home)
	runner.Agent = agent
	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{
		Root: cli.RootOptions{Shared: cli.SharedOptions{CWD: project}},
		Exec: cli.ExecOptions{
			Prompt:    "hello",
			Ephemeral: true,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if agent.request == nil || !strings.HasPrefix(agent.request.Instructions, "project instructions") {
		t.Fatalf("agent request = %#v", agent.request)
	}
}

func TestRunEphemeralSkipsSessionPersistence(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	var stdout, stderr bytes.Buffer
	result, err := NewLocalRunner(home).Run(Request{
		Exec: cli.ExecOptions{
			Prompt:    "hello",
			Ephemeral: true,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if result.SessionPath != "" {
		t.Fatalf("SessionPath = %q, want empty", result.SessionPath)
	}
	if _, err := os.Stat(filepath.Join(home, "sessions")); !os.IsNotExist(err) {
		t.Fatalf("sessions stat error = %v, want not exist", err)
	}
}

func TestRunExecutesToolLoopWithInjectedRouter(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "tool says hi"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	agent := &toolLoopRecordingAgent{}
	runner := NewRunner(home)
	runner.Agent = agent
	runner.ToolRouter = tool.NewRouter(registry)
	runner.Now = fixedExecTime

	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Prompt:    "use echo",
			Ephemeral: true,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if result.LastMessage != "done" || strings.TrimSpace(stdout.String()) != "done" {
		t.Fatalf("result=%#v stdout=%q", result, stdout.String())
	}
	if len(agent.requests) != 2 {
		t.Fatalf("agent requests = %#v", agent.requests)
	}
	secondInputs := agent.requests[1].InputItems
	if len(secondInputs) < 2 {
		t.Fatalf("second agent inputs = %#v, want appended call and output", secondInputs)
	}
	if _, ok := secondInputs[len(secondInputs)-2].(*model.AgentItem); !ok {
		t.Fatalf("second agent appended call = %#v, want *model.AgentItem", secondInputs[len(secondInputs)-2])
	}
	if _, ok := secondInputs[len(secondInputs)-1].(*turn.ToolResponseItem); !ok {
		t.Fatalf("second agent appended output = %#v, want *turn.ToolResponseItem", secondInputs[len(secondInputs)-1])
	}
	if !agentRequestToolsContainPlainFunction(&agent.requests[0], "echo") ||
		!agentRequestToolsContainPlainFunction(&agent.requests[1], "echo") ||
		!agentRequestToolsContainPlainFunction(&agent.requests[0], "view_image") ||
		!agentRequestToolsContainPlainFunction(&agent.requests[1], "view_image") {
		t.Fatalf("agent tools = %#v / %#v", agent.requests[0].Tools, agent.requests[1].Tools)
	}
}

func TestRunPersistsToolExecutions(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	registry := tool.NewRegistry()
	if err := registry.Register(tool.NewExecutorFunc(tool.Spec{Name: tool.PlainName("echo")}, func(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
		return &tool.Output{Success: true, Body: "tool says hi"}, nil
	})); err != nil {
		t.Fatalf("register echo: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &toolLoopRecordingAgent{}
	runner.ToolRouter = tool.NewRouter(registry)
	runner.Now = fixedExecTime

	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{Exec: cli.ExecOptions{Prompt: "use echo"}}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	record := loadSessionRecord(t, home, result.ThreadID)
	if got := itemTypes(record.Items); !containsAll(got, []string{"message", "function_call", "tool_output", "agent_message"}) {
		t.Fatalf("item types = %#v", got)
	}
	var output session.Item
	for i := range record.Items {
		if record.Items[i].Type == "tool_output" {
			output = record.Items[i]
			break
		}
	}
	if output.Text != "tool says hi" || output.Metadata["toolName"] != "echo" || output.Metadata["success"] != true {
		t.Fatalf("tool output item = %#v", output)
	}
	if !strings.HasPrefix(output.ID, "fco_") {
		t.Fatalf("tool output response item id = %q", output.ID)
	}
	if output.Metadata["startedAtMs"] == nil || output.Metadata["completedAtMs"] == nil || output.Metadata["durationMs"] == nil {
		t.Fatalf("tool timing metadata missing = %#v", output.Metadata)
	}
}

func TestSessionItemsForTurnPersistsAllModelResponses(t *testing.T) {
	createdAt := fixedExecTime()
	result := &turn.AgentLoopResult{
		Responses: []*model.AgentResponse{{
			ResponseID:  "resp-first",
			RequestID:   "req-first",
			ServerModel: "gpt-server-first",
			Items: []model.AgentItem{{
				ID:   "reasoning-1",
				Type: "reasoning",
				Data: map[string]any{"summary": []string{"thinking"}},
			}, {
				ID:     "call-1",
				Type:   "function_call",
				Name:   "echo",
				CallID: "call-1",
			}, {
				ID:     "call-2",
				Type:   "function_call",
				Name:   "echo",
				CallID: "call-2",
			}},
		}, {
			ResponseID: "resp-final",
			Items: []model.AgentItem{{
				ID:   "msg-final",
				Type: "agent_message",
				Text: "done",
			}},
		}},
		ToolExecutions: []turn.ToolExecutionResult{{
			Invocation: &tool.Invocation{
				CallID:   "call-1",
				ToolName: tool.PlainName("echo"),
				Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{}`},
			},
			Output: &tool.Output{CallID: "call-1", Success: true, Body: "tool ok"},
		}, {
			Invocation: &tool.Invocation{
				CallID:   "call-2",
				ToolName: tool.PlainName("echo"),
				Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{}`},
			},
			Output: &tool.Output{CallID: "call-2", Success: true, Body: "tool ok 2"},
		}},
	}
	result.Response = result.Responses[1]
	items := sessionItemsForTurn("turn-exec", "hello", nil, result, createdAt, nil, nil)

	reasoning := execSessionItemByID(items, "reasoning-1")
	if reasoning == nil || reasoning.ResponseID != "resp-first" {
		t.Fatalf("reasoning item = %#v", reasoning)
	}
	if reasoning.Metadata["requestId"] != "req-first" || reasoning.Metadata["server_model"] != "gpt-server-first" {
		t.Fatalf("reasoning metadata = %#v", reasoning.Metadata)
	}
	final := execSessionItemByID(items, "msg-final")
	if final == nil || final.ResponseID != "resp-final" {
		t.Fatalf("final item = %#v", final)
	}
	if call := execSessionItemByID(items, "call-1"); call == nil || call.Raw == nil || call.ResponseID != "resp-first" {
		t.Fatalf("original tool call response item was not preserved, items = %#v", items)
	}
	reasoningIndex := execSessionItemIndexByID(items, "reasoning-1")
	call1Index := execSessionItemIndexByTypeAndCallID(items, "function_call", "call-1")
	call2Index := execSessionItemIndexByTypeAndCallID(items, "function_call", "call-2")
	output1Index := execSessionItemIndexByTypeAndCallID(items, "tool_output", "call-1")
	output2Index := execSessionItemIndexByTypeAndCallID(items, "tool_output", "call-2")
	finalIndex := execSessionItemIndexByID(items, "msg-final")
	if reasoningIndex < 0 || call1Index < 0 || call2Index < 0 || output1Index < 0 || output2Index < 0 || finalIndex < 0 ||
		!(reasoningIndex < call1Index && call1Index < call2Index && call2Index < output1Index && output1Index < output2Index && output2Index < finalIndex) {
		t.Fatalf("item order = %#v", items)
	}
	if items[call1Index].Metadata["request_id"] != "req-first" || items[output1Index].Metadata["requestId"] != "req-first" {
		t.Fatalf("tool response metadata call=%#v output=%#v", items[call1Index].Metadata, items[output1Index].Metadata)
	}
}

func TestExecSessionItemsPersistHostedImageGeneration(t *testing.T) {
	home := t.TempDir()
	createdAt := time.Unix(1700000000, 0).UTC()
	result := &turn.AgentLoopResult{
		Responses: []*model.AgentResponse{{
			ResponseID: "resp-image",
			Items: []model.AgentItem{{
				ID:     "ig_123",
				Type:   "image_generation_call",
				Status: "generating",
				Text:   "Zm9v",
				Data: map[string]any{
					"revised_prompt": "A tiny blue square",
				},
			}},
		}},
	}
	result.Response = result.Responses[0]

	items := sessionItemsForTurn("turn-exec", "draw", nil, result, createdAt, nil, &execImageGenerationContext{
		CodexHome: home,
		ThreadID:  "thread-1",
	})
	imageIndex := execSessionItemIndexByType(items, "imageGeneration")
	if imageIndex < 0 {
		t.Fatalf("missing imageGeneration item: %#v", items)
	}
	imageItem := items[imageIndex]
	if imageItem.Status != "completed" || imageItem.Text != "A tiny blue square" {
		t.Fatalf("image item = %#v", imageItem)
	}
	if imageItem.Content != nil || strings.Contains(imageItem.Text, "Zm9v") {
		t.Fatalf("image base64 leaked into visible text/content: %#v", imageItem)
	}
	savedPath := firstNonEmpty(execStringFromAny(imageItem.Data["savedPath"]), execStringFromAny(imageItem.Data["saved_path"]))
	if savedPath == "" {
		t.Fatalf("missing saved path in image data: %#v", imageItem.Data)
	}
	bytes, err := os.ReadFile(savedPath)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", savedPath, err)
	}
	if string(bytes) != "foo" {
		t.Fatalf("saved bytes = %q", string(bytes))
	}
	instructionsIndex := execSessionItemIndexByID(items, "image-generation-instructions-ig_123")
	if instructionsIndex < 0 || items[instructionsIndex].Role != "developer" || !strings.Contains(items[instructionsIndex].Text, filepath.Dir(savedPath)) {
		t.Fatalf("missing image generation instructions item: %#v", items)
	}

	sink := newExecEventSink(nil, false)
	if err := emitFinalEventsFromAgentResult(sink, result, false); err != nil {
		t.Fatalf("emitFinalEventsFromAgentResult() error = %v", err)
	}
	var eventItem *protocol.ThreadItem
	for _, event := range sink.Events() {
		if event.Type == "item.completed" && event.Item != nil && event.Item.Type == "imageGeneration" {
			eventItem = event.Item
			break
		}
	}
	if eventItem == nil || eventItem.SavedPath != savedPath || eventItem.RevisedPrompt != "A tiny blue square" {
		t.Fatalf("image generation event item = %#v", eventItem)
	}
}

func TestExecSessionItemsSplitProposedPlanInPlanMode(t *testing.T) {
	createdAt := time.Unix(1700000000, 0).UTC()
	result := &turn.AgentLoopResult{
		Responses: []*model.AgentResponse{{
			ResponseID: "resp-plan",
			Items: []model.AgentItem{{
				ID:   "msg-plan",
				Type: "agent_message",
				Text: "<proposed_plan>\n- Step 1\n</proposed_plan>\n",
			}},
		}},
	}
	result.Response = result.Responses[0]

	items := sessionItemsForTurnWithMode("turn-plan", "make a plan", nil, result, createdAt, nil, nil, true)
	for index := range items {
		if items[index].Type != "agent_message" {
			continue
		}
		responseOnly, _ := items[index].Metadata["responseOnly"].(bool)
		if !responseOnly {
			t.Fatalf("pure proposed plan produced a display agent item = %#v", items[index])
		}
	}
	planIndex := execSessionItemIndexByType(items, "plan")
	if planIndex < 0 || items[planIndex].Text != "- Step 1\n" || items[planIndex].ResponseID != "resp-plan" {
		t.Fatalf("plan items = %#v", items)
	}
	responseOnlyIndex := -1
	for index := range items {
		responseOnly, _ := items[index].Metadata["responseOnly"].(bool)
		if responseOnly {
			responseOnlyIndex = index
			break
		}
	}
	if responseOnlyIndex < 0 || items[responseOnlyIndex].Text != "<proposed_plan>\n- Step 1\n</proposed_plan>" {
		t.Fatalf("model-visible plan response = %#v", items)
	}
	if responseOnlyIndex < planIndex {
		t.Fatalf("response-only item index = %d, want after plan index %d", responseOnlyIndex, planIndex)
	}
	for _, item := range items {
		responseOnly, _ := item.Metadata["responseOnly"].(bool)
		if !responseOnly && strings.Contains(item.Text, "proposed_plan") {
			t.Fatalf("display-facing item leaked plan tags: %#v", item)
		}
	}
}

func TestEmitFinalEventsFromAgentResultPreservesLoopOrder(t *testing.T) {
	result := &turn.AgentLoopResult{
		Responses: []*model.AgentResponse{{
			ResponseID: "resp-first",
			Items: []model.AgentItem{{
				ID:   "reasoning-1",
				Type: "reasoning",
				Data: map[string]any{"summary": []string{"thinking"}},
			}, {
				ID:     "call-1",
				Type:   "function_call",
				Name:   "echo",
				CallID: "call-1",
			}, {
				ID:     "call-2",
				Type:   "function_call",
				Name:   "echo",
				CallID: "call-2",
			}},
		}, {
			ResponseID: "resp-final",
			Items: []model.AgentItem{{
				ID:   "msg-final",
				Type: "agent_message",
				Text: "done",
			}},
		}},
		ToolExecutions: []turn.ToolExecutionResult{{
			Invocation: &tool.Invocation{
				CallID:   "call-1",
				ToolName: tool.PlainName("echo"),
				Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{}`},
			},
			Output: &tool.Output{CallID: "call-1", Success: true, Body: "tool ok"},
		}, {
			Invocation: &tool.Invocation{
				CallID:   "call-2",
				ToolName: tool.PlainName("echo"),
				Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{}`},
			},
			Output: &tool.Output{CallID: "call-2", Success: true, Body: "tool ok 2"},
		}},
		Usage: model.AgentUsage{InputTokens: 1, OutputTokens: 2},
	}
	result.Response = result.Responses[1]
	sink := newExecEventSink(nil, false)

	if err := emitFinalEventsFromAgentResult(sink, result, false); err != nil {
		t.Fatalf("emitFinalEventsFromAgentResult() error = %v", err)
	}
	events := sink.Events()
	reasoningIndex := execEventItemIndex(events, "reasoning-1")
	call1Index := execEventItemIndex(events, "tool-call-call-1")
	call2Index := execEventItemIndex(events, "tool-call-call-2")
	output1Index := execEventItemIndex(events, "tool-output-call-1")
	output2Index := execEventItemIndex(events, "tool-output-call-2")
	finalIndex := execEventItemIndex(events, "msg-final")
	turnCompletedIndex := execEventTypeIndex(events, "turn.completed")
	if reasoningIndex < 0 || call1Index < 0 || call2Index < 0 || output1Index < 0 || output2Index < 0 || finalIndex < 0 || turnCompletedIndex < 0 ||
		!(reasoningIndex < call1Index && call1Index < call2Index && call2Index < output1Index && output1Index < output2Index && output2Index < finalIndex && finalIndex < turnCompletedIndex) {
		t.Fatalf("events = %#v", events)
	}
	if got := events[reasoningIndex].Item.Text; got != "thinking" {
		t.Fatalf("reasoning text = %q", got)
	}
}

func TestEmitFinalEventsMapsToolSearchCallToWebSearchLikeRust(t *testing.T) {
	result := &turn.AgentLoopResult{
		Response: &model.AgentResponse{
			Items: []model.AgentItem{{
				ID:     "search-1",
				Type:   "tool_search_call",
				CallID: "search-1",
				Search: map[string]any{"query": "rust async await"},
			}, {
				ID:   "msg-final",
				Type: "agent_message",
				Text: "done",
			}},
		},
		Usage: model.AgentUsage{InputTokens: 1, OutputTokens: 2},
	}
	sink := newExecEventSink(nil, false)

	if err := emitFinalEventsFromAgentResult(sink, result, false); err != nil {
		t.Fatalf("emitFinalEventsFromAgentResult() error = %v", err)
	}
	events := sink.Events()
	searchIndex := execEventItemIndex(events, "search-1")
	if searchIndex < 0 {
		t.Fatalf("web search event missing: %#v", events)
	}
	search := events[searchIndex].Item
	if search.Type != "web_search" || search.Query != "rust async await" {
		t.Fatalf("web search item = %#v", search)
	}
	if search.Action["type"] != "search" || search.Action["query"] != "rust async await" {
		t.Fatalf("web search action = %#v", search.Action)
	}
	for _, event := range events {
		if event.Item != nil && event.Item.Type == "tool_call" && event.Item.ID == "search-1" {
			t.Fatalf("tool_search_call should not emit generic tool_call: %#v", events)
		}
	}
}

func TestEmitFinalEventsMapsApplyPatchToFileChangeLikeRust(t *testing.T) {
	result := &turn.AgentLoopResult{
		Response: &model.AgentResponse{Items: []model.AgentItem{{
			ID:     "call-apply",
			Type:   "custom_tool_call",
			Name:   tool.DefaultApplyPatchToolName,
			CallID: "call-apply",
			Input:  "*** Begin Patch\n*** Add File: a/added.txt\n+hi\n*** End Patch",
		}}},
		ToolExecutions: []turn.ToolExecutionResult{{
			Invocation: &tool.Invocation{
				CallID:   "call-apply",
				ToolName: tool.PlainName(tool.DefaultApplyPatchToolName),
				Payload:  tool.Payload{Kind: tool.PayloadCustom, Input: "patch"},
			},
			Output: &tool.Output{
				CallID:   "call-apply",
				ToolName: tool.PlainName(tool.DefaultApplyPatchToolName),
				Success:  true,
				Data: map[string]any{
					"fileChange": true,
					"status":     "completed",
					"changes": []map[string]any{{
						"path": "a/added.txt",
						"kind": map[string]any{"type": "add"},
						"diff": "+hi",
					}, {
						"path": "b/deleted.txt",
						"kind": map[string]any{"type": "delete"},
					}, {
						"path": "c/modified.txt",
						"kind": map[string]any{"type": "update", "move_path": "c/renamed.txt"},
						"diff": "@@ -1 +1 @@\n-old\n+new",
					}},
				},
			},
		}},
		Usage: model.AgentUsage{InputTokens: 1, OutputTokens: 2},
	}
	sink := newExecEventSink(nil, false)

	if err := emitFinalEventsFromAgentResult(sink, result, false); err != nil {
		t.Fatalf("emitFinalEventsFromAgentResult() error = %v", err)
	}
	events := sink.Events()
	fileChangeIndex := execEventItemIndex(events, "file-change-call-apply")
	if fileChangeIndex < 0 {
		t.Fatalf("file_change event missing: %#v", events)
	}
	if events[fileChangeIndex].Type != "item.started" || events[fileChangeIndex].Item.Status != "in_progress" {
		t.Fatalf("file_change start event = %#v", events[fileChangeIndex])
	}
	fileChangeIndex++
	if fileChangeIndex >= len(events) || events[fileChangeIndex].Type != "item.completed" {
		t.Fatalf("file_change completion event missing after start: %#v", events)
	}
	item := events[fileChangeIndex].Item
	if item.Type != "file_change" || item.Status != "completed" || len(item.Changes) != 3 {
		t.Fatalf("file_change item = %#v", item)
	}
	if item.Changes[0].Kind != "add" || item.Changes[1].Kind != "delete" || item.Changes[2].Kind != "update" {
		t.Fatalf("file_change changes = %#v", item.Changes)
	}
	if item.Changes[0].Diff != "+hi" || item.Changes[2].MovePath != "c/renamed.txt" {
		t.Fatalf("file_change internal details = %#v", item.Changes)
	}
	data, err := json.Marshal(events[fileChangeIndex])
	if err != nil {
		t.Fatalf("json.Marshal(file_change) error = %v", err)
	}
	if bytes.Contains(data, []byte(`"diff"`)) || bytes.Contains(data, []byte(`"move_path"`)) {
		t.Fatalf("SDK file_change leaked non-Rust fields: %s", data)
	}
	if execEventItemIndex(events, "tool-call-call-apply") >= 0 || execEventItemIndex(events, "tool-output-call-apply") >= 0 {
		t.Fatalf("file change should not emit generic apply_patch tool events: %#v", events)
	}
}

func TestExecCommentaryCompletesBeforeToolLifecycleLikeRust(t *testing.T) {
	sink := newExecEventSink(nil, false)
	collector := &execStreamEventCollector{sink: sink}
	response := &model.AgentResponse{Items: []model.AgentItem{
		{ID: "commentary-1", Type: "agent_message", Text: "I will run the command."},
		{ID: "call-1", Type: "function_call", Name: tool.DefaultExecCommandToolName, CallID: "call-1"},
	}}
	collector.AssistantMessage(response, 0, true)
	collector.ToolStarted(context.Background(), &tool.Invocation{
		CallID: "call-1", ToolName: tool.PlainName(tool.DefaultExecCommandToolName),
		Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"cmd":"printf ok"}`},
	}, time.Now())
	events := sink.Events()
	if len(events) != 2 || events[0].Type != "item.completed" || events[0].Item == nil || events[0].Item.ID != "commentary-1" ||
		events[1].Type != "item.started" || events[1].Item == nil || events[1].Item.ID != "call-1" {
		t.Fatalf("event order = %#v, want commentary completed before command started", events)
	}
}

func TestExecV2SubAgentActivityEmitsInternalStartedAndCompletedLifecycle(t *testing.T) {
	internal := []protocol.ThreadEvent{}
	sink := newExecEventSink(nil, false)
	sink.internalHandler = func(event protocol.ThreadEvent) {
		internal = append(internal, event)
	}
	collector := &execStreamEventCollector{sink: sink}
	collector.ToolCompleted(context.Background(), &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID: "spawn-activity", ToolName: tool.NamespacedName(agent.MultiAgentV2Namespace, "spawn_agent"),
		},
		Output: &tool.Output{Success: true, Data: map[string]any{
			"subAgentActivity": map[string]any{
				"kind": "started", "agent_thread_id": "child-thread", "agent_path": "/root/worker",
				// Rust #51463: a started activity carries the resolved model and effort.
				"model": "gpt-5.1", "reasoning_effort": "high",
			},
		}},
	})
	if len(internal) != 2 || internal[0].Type != "item.started" || internal[1].Type != "item.completed" {
		t.Fatalf("internal activity lifecycle = %#v", internal)
	}
	for index, event := range internal {
		if event.Item == nil || event.Item.ID != "spawn-activity" || event.Item.Type != "sub_agent_activity" ||
			event.Item.ActivityKind != "started" || event.Item.AgentThreadID != "child-thread" || event.Item.AgentPath != "/root/worker" ||
			event.Item.Model == nil || *event.Item.Model != "gpt-5.1" ||
			event.Item.ReasoningEffort == nil || *event.Item.ReasoningEffort != "high" {
			t.Fatalf("internal activity event %d = %#v", index, event)
		}
	}
	if events := sink.Events(); len(events) != 0 {
		t.Fatalf("v2 activity leaked into public SDK events: %#v", events)
	}
}

// TestExecJSONSubAgentSpawnEmitsOneLifecycleLikeRust mirrors Rust #66223: the v2
// app server reports a subagent only after the child thread exists, so the JSONL
// stream emits the spawn_agent pair on first sight and never repeats it for the
// same child in the same turn, even though the completed turn replays the item.
func TestExecJSONSubAgentSpawnEmitsOneLifecycleLikeRust(t *testing.T) {
	var stdout bytes.Buffer
	sink := newExecEventSink(&stdout, true)
	collector := &execStreamEventCollector{sink: sink}
	execution := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "spawn-call",
			ToolName: tool.NamespacedName(agent.MultiAgentV2Namespace, "spawn_agent"),
			Context:  map[string]any{"thread_id": "thread-parent"},
		},
		Output: &tool.Output{Success: true, Data: map[string]any{
			"subAgentActivity": map[string]any{
				"kind": "started", "agent_thread_id": "child-thread", "agent_path": "/root/worker",
			},
		}},
	}
	collector.ToolCompleted(context.Background(), execution)
	if err := emitCompletedResponseEvents(sink, &turn.AgentLoopResult{
		Response:       &model.AgentResponse{},
		ToolExecutions: []turn.ToolExecutionResult{*execution},
	}); err != nil {
		t.Fatalf("emitCompletedResponseEvents() error = %v", err)
	}
	spawns := execJSONSpawnEvents(t, stdout.String())
	if len(spawns) != 2 {
		t.Fatalf("spawn events = %#v, want one started/completed pair", spawns)
	}
	started, completed := spawns[0], spawns[1]
	if started["type"] != "item.started" || completed["type"] != "item.completed" {
		t.Fatalf("spawn event types = %q/%q, want item.started/item.completed", started["type"], completed["type"])
	}
	startedItem, _ := started["item"].(map[string]any)
	completedItem, _ := completed["item"].(map[string]any)
	if startedItem["id"] == nil || startedItem["id"] != completedItem["id"] {
		t.Fatalf("spawn item ids = %v/%v, want a shared exec item id", startedItem["id"], completedItem["id"])
	}
	for index, event := range spawns {
		item, ok := event["item"].(map[string]any)
		if !ok {
			t.Fatalf("spawn event %d item = %#v", index, event["item"])
		}
		receivers, _ := item["receiver_thread_ids"].([]any)
		states, _ := item["agents_states"].(map[string]any)
		if item["type"] != "collab_tool_call" || item["tool"] != "spawn_agent" ||
			item["sender_thread_id"] != "thread-parent" ||
			len(receivers) != 1 || receivers[0] != "child-thread" ||
			len(states) != 0 {
			t.Fatalf("spawn event %d item = %#v", index, item)
		}
		if prompt, present := item["prompt"]; !present || prompt != nil {
			t.Fatalf("spawn event %d prompt = %#v (present=%v), want null", index, prompt, present)
		}
	}
	if status, _ := spawns[0]["item"].(map[string]any)["status"].(string); status != "in_progress" {
		t.Fatalf("spawn started status = %q, want in_progress", status)
	}
	if status, _ := spawns[1]["item"].(map[string]any)["status"].(string); status != "completed" {
		t.Fatalf("spawn completed status = %q, want completed", status)
	}
}

// TestExecJSONSubAgentSpawnRecoversFromCompletedTurnLikeRust covers the
// cancellation case Rust #66223 calls out: the live activity never reached the
// stream, so the completed turn's items still report the spawn.
func TestExecJSONSubAgentSpawnRecoversFromCompletedTurnLikeRust(t *testing.T) {
	var stdout bytes.Buffer
	sink := newExecEventSink(&stdout, true)
	execution := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "spawn-call",
			ToolName: tool.NamespacedName(agent.MultiAgentV2Namespace, "spawn_agent"),
			Context:  map[string]any{"thread_id": "thread-parent"},
		},
		Output: &tool.Output{Success: true, Data: map[string]any{
			"subAgentActivity": map[string]any{"kind": "started", "agent_thread_id": "child-thread", "agent_path": "/root/worker"},
		}},
	}
	if err := emitCompletedResponseEvents(sink, &turn.AgentLoopResult{
		Response:       &model.AgentResponse{},
		ToolExecutions: []turn.ToolExecutionResult{*execution},
	}); err != nil {
		t.Fatalf("emitCompletedResponseEvents() error = %v", err)
	}
	if spawns := execJSONSpawnEvents(t, stdout.String()); len(spawns) != 2 {
		t.Fatalf("spawn events = %#v, want a recovered pair", spawns)
	}
}

// TestExecJSONSubAgentSpawnResetsPerTurnLikeRust pins Rust's per-turn ledger:
// the same child spawning in a later turn reports its lifecycle again.
func TestExecJSONSubAgentSpawnResetsPerTurnLikeRust(t *testing.T) {
	var stdout bytes.Buffer
	sink := newExecEventSink(&stdout, true)
	collector := &execStreamEventCollector{sink: sink}
	execution := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "spawn-call",
			ToolName: tool.NamespacedName(agent.MultiAgentV2Namespace, "spawn_agent"),
			Context:  map[string]any{"thread_id": "thread-parent"},
		},
		Output: &tool.Output{Success: true, Data: map[string]any{
			"subAgentActivity": map[string]any{"kind": "started", "agent_thread_id": "child-thread", "agent_path": "/root/worker"},
		}},
	}
	collector.ToolCompleted(context.Background(), execution)
	if err := sink.Emit(protocol.TurnStarted()); err != nil {
		t.Fatalf("Emit(TurnStarted) error = %v", err)
	}
	collector.ToolCompleted(context.Background(), execution)
	spawns := execJSONSpawnEvents(t, stdout.String())
	if len(spawns) != 4 {
		t.Fatalf("spawn events = %#v, want one pair per turn", spawns)
	}
	firstItem, _ := spawns[0]["item"].(map[string]any)
	secondItem, _ := spawns[2]["item"].(map[string]any)
	if firstItem["id"] == secondItem["id"] {
		t.Fatalf("spawn ids = %v/%v, want a fresh pair in the next turn", firstItem["id"], secondItem["id"])
	}
}

// execJSONSpawnEvents decodes the JSONL stream and keeps the spawn_agent events.
func execJSONSpawnEvents(t *testing.T, output string) []map[string]any {
	t.Helper()
	var spawns []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("decode emitted event %q: %v", line, err)
		}
		item, _ := event["item"].(map[string]any)
		if item["tool"] == "spawn_agent" {
			spawns = append(spawns, event)
		}
	}
	return spawns
}
func TestExecToolCompletesBeforeNextCommentaryLikeRust(t *testing.T) {
	sink := newExecEventSink(nil, false)
	collector := &execStreamEventCollector{sink: sink}
	invocation := &tool.Invocation{
		CallID: "call-1", ToolName: tool.PlainName(tool.DefaultExecCommandToolName),
		Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"cmd":"printf ok"}`},
	}
	collector.ToolStarted(context.Background(), invocation, time.Now())
	collector.ToolCompleted(context.Background(), &turn.ToolExecutionResult{
		Invocation: invocation,
		Output:     &tool.Output{CallID: "call-1", ToolName: tool.PlainName(tool.DefaultExecCommandToolName), Success: true, Body: "ok", Data: map[string]any{"exit_code": 0}},
	})
	collector.AssistantMessage(&model.AgentResponse{Items: []model.AgentItem{{
		ID: "commentary-2", Type: "agent_message", Text: "I will run the next command.",
	}}}, 1, true)
	events := sink.Events()
	if len(events) != 3 || events[0].Type != "item.started" || events[1].Type != "item.completed" ||
		events[1].Item == nil || events[1].Item.ID != "call-1" || events[2].Type != "item.completed" ||
		events[2].Item == nil || events[2].Item.ID != "commentary-2" {
		t.Fatalf("event order = %#v, want command lifecycle closed before next commentary", events)
	}
}

func TestExecLegacyShellCommandEmitsOneCommandLifecycleLikeRust(t *testing.T) {
	sink := newExecEventSink(nil, false)
	collector := &execStreamEventCollector{sink: sink}
	invocation := &tool.Invocation{
		CallID:   "legacy-weather",
		ToolName: tool.PlainName(tool.DefaultShellCommandToolName),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"command":"curl.exe -sS https://sdk-weather.invalid/Yunnan?format=j1","workdir":"C:\\workspace"}`},
	}
	collector.ToolStarted(context.Background(), invocation, time.Now())
	collector.ToolCompleted(context.Background(), &turn.ToolExecutionResult{
		Invocation: invocation,
		Output: &tool.Output{
			CallID: "legacy-weather", ToolName: tool.PlainName(tool.DefaultShellCommandToolName), Success: true,
			Body: "curl: (6) Could not resolve host", Data: map[string]any{"exit_code": 1},
		},
	})
	events := sink.Events()
	if len(events) != 2 || events[0].Type != "item.started" || events[1].Type != "item.completed" ||
		events[0].Item == nil || events[1].Item == nil || events[0].Item.ID != "legacy-weather" ||
		events[1].Item.ID != "legacy-weather" || events[0].Item.Command != "curl.exe -sS https://sdk-weather.invalid/Yunnan?format=j1" ||
		events[1].Item.Status != "failed" || events[1].Item.ExitCode == nil || *events[1].Item.ExitCode != 1 {
		t.Fatalf("legacy command lifecycle = %#v", events)
	}
}

func TestExecRejectedCommandStillClosesCommandLifecycle(t *testing.T) {
	sink := newExecEventSink(nil, false)
	collector := &execStreamEventCollector{sink: sink}
	invocation := &tool.Invocation{
		CallID: "call-rejected", ToolName: tool.PlainName(tool.DefaultExecCommandToolName),
		Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"cmd":"curl https://example.com","sandbox_permissions":"with_additional_permissions"}`},
	}
	collector.ToolStarted(context.Background(), invocation, time.Now())
	collector.ToolCompleted(context.Background(), &turn.ToolExecutionResult{
		Invocation: invocation,
		Output: &tool.Output{
			CallID: "call-rejected", ToolName: tool.PlainName(tool.DefaultExecCommandToolName),
			Success: false, Body: "approval policy is never; reject command",
		},
	})
	events := sink.Events()
	if len(events) != 2 || events[0].Type != "item.started" || events[1].Type != "item.completed" ||
		events[0].Item == nil || events[1].Item == nil || events[0].Item.ID != "call-rejected" ||
		events[1].Item.ID != "call-rejected" || events[1].Item.Type != "command_execution" ||
		events[1].Item.Status != "failed" {
		t.Fatalf("rejected command lifecycle = %#v, want one command started then failed", events)
	}
}

func TestExecCompletedApplyPatchEmitsFileChangeLifecycleInOrder(t *testing.T) {
	sink := newExecEventSink(nil, false)
	collector := &execStreamEventCollector{sink: sink}
	collector.ToolCompleted(context.Background(), &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID: "patch-1", ToolName: tool.PlainName(tool.DefaultApplyPatchToolName),
			Payload: tool.Payload{Kind: tool.PayloadCustom, Input: "*** Begin Patch\n*** Add File: quicksort.java\n+class quicksort {}\n*** End Patch"},
		},
		Output: &tool.Output{
			CallID: "patch-1", ToolName: tool.PlainName(tool.DefaultApplyPatchToolName), Success: true,
			Data: map[string]any{
				"fileChange": true, "status": "completed",
				"changes": []map[string]any{{"path": "quicksort.java", "kind": map[string]any{"type": "add"}}},
			},
		},
	})
	events := sink.Events()
	if len(events) != 2 || events[0].Type != "item.started" || events[1].Type != "item.completed" ||
		events[0].Item == nil || events[1].Item == nil || events[0].Item.Type != "file_change" ||
		events[0].Item.ID != events[1].Item.ID {
		t.Fatalf("file change lifecycle = %#v, want started then completed for one item", events)
	}
}

func TestEmitFinalEventsSuppressesApplyPatchValidationFailureLikeRust(t *testing.T) {
	result := &turn.AgentLoopResult{
		Response: &model.AgentResponse{},
		ToolExecutions: []turn.ToolExecutionResult{{
			Invocation: &tool.Invocation{
				CallID: "patch-validation", ToolName: tool.PlainName(tool.DefaultApplyPatchToolName),
				Payload: tool.Payload{Kind: tool.PayloadCustom, Input: "*** Begin Patch\n*** Update File: state.txt\n@@\n-MISSING\n+VALUE\n*** End Patch"},
			},
			Output: &tool.Output{
				CallID: "patch-validation", ToolName: tool.PlainName(tool.DefaultApplyPatchToolName),
				Success: false, Body: "apply_patch verification failed: missing context",
				Error: "apply_patch verification failed: missing context",
			},
		}},
	}
	sink := newExecEventSink(nil, false)

	if err := emitFinalEventsFromAgentResult(sink, result, false); err != nil {
		t.Fatalf("emitFinalEventsFromAgentResult() error = %v", err)
	}
	for _, event := range sink.Events() {
		if event.Item != nil && (event.Item.Type == "file_change" || event.Item.Type == "tool_call" || event.Item.Type == "tool_output") {
			t.Fatalf("validation failure leaked public tool event: %#v", event)
		}
	}
}

func TestExecEventSinkKeepsInternalFileChangeDiffWhileJSONStaysRustCompatible(t *testing.T) {
	var stdout bytes.Buffer
	var internal protocol.ThreadEvent
	sink := newExecEventSink(&stdout, true)
	sink.internalHandler = func(event protocol.ThreadEvent) { internal = event }
	event := protocol.ItemCompleted(protocol.FileChangeItem("patch-1", []protocol.FileChange{{
		Path: "a.go", Kind: "update", Diff: "@@ -1 +1 @@\n-old\n+new", MovePath: "b.go",
	}}, "completed"))
	if err := sink.Emit(event); err != nil {
		t.Fatalf("Emit() error = %v", err)
	}
	if internal.Item == nil || len(internal.Item.Changes) != 1 || internal.Item.Changes[0].Diff == "" || internal.Item.Changes[0].MovePath != "b.go" {
		t.Fatalf("internal event lost file-change details: %#v", internal)
	}
	encoded := stdout.String()
	if strings.Contains(encoded, "@@ -1 +1 @@") || strings.Contains(encoded, "b.go") || strings.Contains(encoded, "\"diff\"") {
		t.Fatalf("public JSON leaked internal file-change details: %s", encoded)
	}
}

func TestEmitFinalEventsPreservesDeclinedFileChangeLikeRust(t *testing.T) {
	result := &turn.AgentLoopResult{
		Response: &model.AgentResponse{},
		ToolExecutions: []turn.ToolExecutionResult{{
			Invocation: &tool.Invocation{
				CallID:   "patch-2",
				ToolName: tool.PlainName(tool.DefaultApplyPatchToolName),
			},
			Output: &tool.Output{
				CallID:   "patch-2",
				ToolName: tool.PlainName(tool.DefaultApplyPatchToolName),
				Success:  false,
				Data: map[string]any{
					"fileChange": true,
					"status":     "declined",
					"changes": []any{map[string]any{
						"path": "file.txt",
						"kind": map[string]any{"type": "update"},
					}},
				},
			},
		}},
	}
	sink := newExecEventSink(nil, false)

	if err := emitFinalEventsFromAgentResult(sink, result, false); err != nil {
		t.Fatalf("emitFinalEventsFromAgentResult() error = %v", err)
	}
	events := sink.Events()
	fileChangeIndex := execEventItemIndex(events, "file-change-patch-2")
	if fileChangeIndex < 0 {
		t.Fatalf("file_change event missing: %#v", events)
	}
	if events[fileChangeIndex].Type != "item.started" || events[fileChangeIndex].Item.Status != "in_progress" {
		t.Fatalf("file_change start event = %#v", events[fileChangeIndex])
	}
	fileChangeIndex++
	if fileChangeIndex >= len(events) || events[fileChangeIndex].Type != "item.completed" {
		t.Fatalf("file_change completion event missing after start: %#v", events)
	}
	if got := events[fileChangeIndex].Item.Status; got != "declined" {
		t.Fatalf("file_change status = %q, want declined", got)
	}
}

func TestEmitFinalEventsMapsMCPToolCallLikeRust(t *testing.T) {
	result := &turn.AgentLoopResult{
		Response: &model.AgentResponse{Items: []model.AgentItem{{
			ID:        "call-mcp",
			Type:      "function_call",
			Name:      "search",
			Namespace: "docs",
			CallID:    "call-mcp",
			Arguments: `{"q":"rust parity"}`,
		}}},
		ToolExecutions: []turn.ToolExecutionResult{{
			Invocation: &tool.Invocation{
				CallID:   "call-mcp",
				ToolName: tool.NamespacedName("docs", "search"),
				Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"q":"rust parity"}`},
			},
			Output: &tool.Output{
				CallID:   "call-mcp",
				ToolName: tool.NamespacedName("docs", "search"),
				Success:  true,
				Body:     "done",
				Data: map[string]any{
					"mcpToolCall": true,
					"content": []map[string]any{{
						"type": "text",
						"text": "done",
					}},
					"structuredContent": map[string]any{"status": "ok"},
				},
			},
		}},
		Usage: model.AgentUsage{InputTokens: 1, OutputTokens: 2},
	}
	sink := newExecEventSink(nil, false)

	if err := emitFinalEventsFromAgentResult(sink, result, false); err != nil {
		t.Fatalf("emitFinalEventsFromAgentResult() error = %v", err)
	}
	events := sink.Events()
	startedIndex := execEventTypeAndItemIndex(events, "item.started", "call-mcp")
	completedIndex := execEventTypeAndItemIndex(events, "item.completed", "call-mcp")
	if startedIndex < 0 || completedIndex < 0 || !(startedIndex < completedIndex) {
		t.Fatalf("mcp start/completed events missing or out of order: %#v", events)
	}
	started := events[startedIndex].Item
	if started.Type != "mcp_tool_call" || started.Server != "docs" || started.Tool != "search" || started.Status != "in_progress" {
		t.Fatalf("mcp started item = %#v", started)
	}
	if started.Arguments == nil {
		t.Fatalf("mcp started arguments missing: %#v", started)
	}
	startedArgs, ok := (*started.Arguments).(map[string]any)
	if !ok || startedArgs["q"] != "rust parity" {
		t.Fatalf("mcp started arguments = %#v", started.Arguments)
	}
	completed := events[completedIndex].Item
	if completed.Status != "completed" || completed.Result == nil || len(completed.Result.Content) != 1 {
		t.Fatalf("mcp completed item = %#v", completed)
	}
	if structured, ok := completed.Result.StructuredContent.(map[string]any); !ok || structured["status"] != "ok" {
		t.Fatalf("mcp structured content = %#v", completed.Result.StructuredContent)
	}
	if execEventItemIndex(events, "tool-call-call-mcp") >= 0 || execEventItemIndex(events, "tool-output-call-mcp") >= 0 {
		t.Fatalf("mcp tool call should not emit generic tool events: %#v", events)
	}
}

func TestEmitFinalEventsMapsFailedMCPToolCallLikeRust(t *testing.T) {
	result := &turn.AgentLoopResult{
		Response: &model.AgentResponse{},
		ToolExecutions: []turn.ToolExecutionResult{{
			Invocation: &tool.Invocation{
				CallID:   "mcp-2",
				ToolName: tool.NamespacedName("server_b", "tool_y"),
				Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"param":42}`},
			},
			Output: &tool.Output{
				CallID:   "mcp-2",
				ToolName: tool.NamespacedName("server_b", "tool_y"),
				Success:  false,
				Body:     "tool exploded",
				Data:     map[string]any{"mcpToolCall": true},
			},
		}},
	}
	sink := newExecEventSink(nil, false)

	if err := emitFinalEventsFromAgentResult(sink, result, false); err != nil {
		t.Fatalf("emitFinalEventsFromAgentResult() error = %v", err)
	}
	events := sink.Events()
	completedIndex := execEventTypeAndItemIndex(events, "item.completed", "mcp-2")
	if completedIndex < 0 {
		t.Fatalf("mcp completed event missing: %#v", events)
	}
	item := events[completedIndex].Item
	if item.Status != "failed" || item.CallError == nil || item.CallError.Message != "tool exploded" {
		t.Fatalf("mcp failed item = %#v", item)
	}
}

func TestEmitFinalEventsMapsCollabToolCallLikeRust(t *testing.T) {
	result := &turn.AgentLoopResult{
		Response: &model.AgentResponse{Items: []model.AgentItem{{
			ID:        "collab-1",
			Type:      "function_call",
			Namespace: agent.MultiAgentV1Namespace,
			Name:      "spawn_agent",
			CallID:    "collab-1",
			Arguments: `{"message":"draft a plan"}`,
		}}},
		ToolExecutions: []turn.ToolExecutionResult{{
			Invocation: &tool.Invocation{
				CallID:   "collab-1",
				ToolName: tool.NamespacedName(agent.MultiAgentV1Namespace, "spawn_agent"),
				Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"message":"draft a plan"}`},
				Context:  map[string]any{"thread_id": "thread-parent"},
			},
			Output: &tool.Output{
				CallID:   "collab-1",
				ToolName: tool.NamespacedName(agent.MultiAgentV1Namespace, "spawn_agent"),
				Success:  true,
				Body:     `{"agent_id":"thread-child"}`,
				Data: map[string]any{
					"result": map[string]any{"agent_id": "thread-child"},
				},
			},
		}},
		Usage: model.AgentUsage{InputTokens: 1, OutputTokens: 2},
	}
	sink := newExecEventSink(nil, false)

	if err := emitFinalEventsFromAgentResult(sink, result, false); err != nil {
		t.Fatalf("emitFinalEventsFromAgentResult() error = %v", err)
	}
	events := sink.Events()
	startedIndex := execEventTypeAndItemIndex(events, "item.started", "collab-1")
	completedIndex := execEventTypeAndItemIndex(events, "item.completed", "collab-1")
	if startedIndex < 0 || completedIndex < 0 || !(startedIndex < completedIndex) {
		t.Fatalf("collab start/completed events missing or out of order: %#v", events)
	}
	started := events[startedIndex].Item
	if started.Type != "collab_tool_call" || started.Tool != "spawn_agent" || started.Status != "in_progress" ||
		started.SenderThreadID != "thread-parent" || started.Prompt == nil || *started.Prompt != "draft a plan" {
		t.Fatalf("collab started item = %#v", started)
	}
	if started.ReceiverThreadIDs == nil || len(*started.ReceiverThreadIDs) != 0 {
		t.Fatalf("collab started receivers = %#v", started.ReceiverThreadIDs)
	}
	completed := events[completedIndex].Item
	if completed.Type != "collab_tool_call" || completed.Tool != "spawn_agent" || completed.Status != "completed" {
		t.Fatalf("collab completed item = %#v", completed)
	}
	if completed.ReceiverThreadIDs == nil || len(*completed.ReceiverThreadIDs) != 1 || (*completed.ReceiverThreadIDs)[0] != "thread-child" {
		t.Fatalf("collab completed receivers = %#v", completed.ReceiverThreadIDs)
	}
	if completed.AgentsStates == nil || (*completed.AgentsStates)["thread-child"].Status != "running" {
		t.Fatalf("collab completed states = %#v", completed.AgentsStates)
	}
	if execEventItemIndex(events, "tool-call-collab-1") >= 0 || execEventItemIndex(events, "tool-output-collab-1") >= 0 {
		t.Fatalf("collab tool call should not emit generic tool events: %#v", events)
	}
}

func TestEmitFinalEventsMapsCollabWaitAgentToRustWait(t *testing.T) {
	result := &turn.AgentLoopResult{
		Response: &model.AgentResponse{},
		ToolExecutions: []turn.ToolExecutionResult{{
			Invocation: &tool.Invocation{
				CallID:   "collab-wait",
				ToolName: tool.NamespacedName(agent.MultiAgentV1Namespace, "wait_agent"),
				Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"targets":["thread-child"]}`},
				Context:  map[string]any{"thread_id": "thread-parent"},
			},
			Output: &tool.Output{
				CallID:   "collab-wait",
				ToolName: tool.NamespacedName(agent.MultiAgentV1Namespace, "wait_agent"),
				Success:  true,
				Data: map[string]any{
					"result": map[string]any{
						"status": map[string]any{
							"thread-child": map[string]any{"status": "notFound", "message": "gone"},
						},
						"timed_out": false,
					},
				},
			},
		}},
	}
	sink := newExecEventSink(nil, false)

	if err := emitFinalEventsFromAgentResult(sink, result, false); err != nil {
		t.Fatalf("emitFinalEventsFromAgentResult() error = %v", err)
	}
	events := sink.Events()
	completedIndex := execEventTypeAndItemIndex(events, "item.completed", "collab-wait")
	if completedIndex < 0 {
		t.Fatalf("collab wait completed event missing: %#v", events)
	}
	item := events[completedIndex].Item
	// Rust #65287: a wait that only found a missing target fails and lists no
	// completed agent, so the rejected target never reads as one.
	if item.Type != "collab_tool_call" || item.Tool != "wait" || item.Status != "failed" {
		t.Fatalf("collab wait item = %#v", item)
	}
	if item.AgentsStates == nil || len(*item.AgentsStates) != 0 {
		t.Fatalf("collab wait states = %#v, want no observed agent", item.AgentsStates)
	}
	if item.ReceiverThreadIDs == nil || len(*item.ReceiverThreadIDs) != 0 {
		t.Fatalf("collab wait receivers = %#v, want none", item.ReceiverThreadIDs)
	}
}

func TestV2OnlyWaitMapsToSDKCollabItem(t *testing.T) {
	waitExecution := &turn.ToolExecutionResult{Invocation: &tool.Invocation{
		CallID: "wait-v2", ToolName: tool.NamespacedName(agent.MultiAgentV2Namespace, "wait_agent"),
		Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: `{}`},
	}, Output: &tool.Output{Success: true, Body: `{"message":"done","timed_out":false}`}}
	if !isCollabExecution(waitExecution) {
		t.Fatal("v2 wait_agent must map to a collab SDK item")
	}
	for _, name := range []string{"spawn_agent", "send_message", "followup_task", "interrupt_agent", "list_agents"} {
		execution := &turn.ToolExecutionResult{Invocation: &tool.Invocation{ToolName: tool.NamespacedName(agent.MultiAgentV2Namespace, name)}}
		if isCollabExecution(execution) {
			t.Fatalf("v2 %s must not map to legacy collab SDK item", name)
		}
	}
}

func TestEmitFinalEventsMapsExecCommandToCommandExecutionLikeRust(t *testing.T) {
	result := &turn.AgentLoopResult{
		Response: &model.AgentResponse{Items: []model.AgentItem{{
			ID:        "call-cmd",
			Type:      "function_call",
			Name:      tool.DefaultExecCommandToolName,
			CallID:    "call-cmd",
			Arguments: `{"cmd":"ls"}`,
		}}},
		ToolExecutions: []turn.ToolExecutionResult{{
			Invocation: &tool.Invocation{
				CallID:   "call-cmd",
				ToolName: tool.PlainName(tool.DefaultExecCommandToolName),
				Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"cmd":"ls"}`},
			},
			Output: &tool.Output{
				CallID:   "call-cmd",
				ToolName: tool.PlainName(tool.DefaultExecCommandToolName),
				Success:  true,
				Body:     "a.txt\n",
				Data: map[string]any{
					"exit_code":     0,
					"hook_response": "a.txt\n",
				},
			},
		}},
		Usage: model.AgentUsage{InputTokens: 1, OutputTokens: 2},
	}
	sink := newExecEventSink(nil, false)

	if err := emitFinalEventsFromAgentResult(sink, result, false); err != nil {
		t.Fatalf("emitFinalEventsFromAgentResult() error = %v", err)
	}
	events := sink.Events()
	startedIndex := execEventTypeAndItemIndex(events, "item.started", "call-cmd")
	completedIndex := execEventTypeAndItemIndex(events, "item.completed", "call-cmd")
	if startedIndex < 0 || completedIndex < 0 || !(startedIndex < completedIndex) {
		t.Fatalf("command_execution start/completed events missing or out of order: %#v", events)
	}
	started := events[startedIndex].Item
	if started.Type != "command_execution" || started.Command != "ls" || started.Status != "in_progress" || started.AggregatedOutput == nil || *started.AggregatedOutput != "" {
		t.Fatalf("command started item = %#v", started)
	}
	completed := events[completedIndex].Item
	if completed.Type != "command_execution" || completed.Status != "completed" || completed.ExitCode == nil || *completed.ExitCode != 0 {
		t.Fatalf("command completed item = %#v", completed)
	}
	if completed.AggregatedOutput == nil || *completed.AggregatedOutput != "a.txt\n" {
		t.Fatalf("command aggregated output = %#v", completed.AggregatedOutput)
	}
	if execEventItemIndex(events, "tool-call-call-cmd") >= 0 || execEventItemIndex(events, "tool-output-call-cmd") >= 0 {
		t.Fatalf("exec_command should not emit generic tool events after command_execution mapping: %#v", events)
	}
}

func TestEmitFinalEventsKeepsApprovalRequiredExecCommandAsToolOutput(t *testing.T) {
	event, ok := eventFromToolOutputExecution(&turn.ToolExecutionResult{
		Invocation: &tool.Invocation{CallID: "call-approval", ToolName: tool.PlainName(tool.DefaultExecCommandToolName)},
		Output: &tool.Output{
			Success: false,
			Body:    "Approval required before running command.",
			Data: map[string]any{
				"approval_required": true,
				"reason":            "command requested sandbox permissions",
			},
		},
	})
	if !ok || event.Item == nil {
		t.Fatalf("event = %#v ok=%v", event, ok)
	}
	if event.Item.Type != "tool_output" || event.Item.Type == "command_execution" {
		t.Fatalf("approval required should remain tool_output: %#v", event.Item)
	}
	if event.Item.Metadata["approval_required"] != true || event.Item.Metadata["reason"] != "command requested sandbox permissions" {
		t.Fatalf("metadata = %#v", event.Item.Metadata)
	}
}

func TestCommandExecutionNonZeroExitIsFailedEvenWhenToolOutputSucceeded(t *testing.T) {
	event, ok := eventFromToolOutputExecution(&turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "call-failed-command",
			ToolName: tool.PlainName(tool.DefaultExecCommandToolName),
			Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"cmd":"exit 7"}`},
		},
		Output: &tool.Output{
			Success: true,
			Body:    "SDK_EXIT_7\n",
			Data: map[string]any{
				"exit_code": 1,
			},
		},
	})
	if !ok || event.Item == nil {
		t.Fatalf("event = %#v ok=%v", event, ok)
	}
	if event.Item.Type != "command_execution" || event.Item.Status != "failed" || event.Item.ExitCode == nil || *event.Item.ExitCode != 1 {
		t.Fatalf("command item = %#v", event.Item)
	}
}

func TestCommandExecutionUsesRawStreamsInsteadOfUnifiedExecMetadata(t *testing.T) {
	output := &tool.Output{
		Body: "Chunk ID: abc123\nWall time: 1 second\nOutput:\n",
		Data: map[string]any{
			"stdout":        "real stdout\n",
			"stderr":        "real stderr\n",
			"hook_response": "Chunk ID: abc123\nWall time: 1 second\nOutput:\n",
		},
	}
	if got := commandExecutionAggregatedOutput(output); got != "real stdout\nreal stderr\n" {
		t.Fatalf("commandExecutionAggregatedOutput() = %q", got)
	}
}

func TestRunContextRejectsMissingWorkingDirectoryBeforeStartingThread(t *testing.T) {
	runner := NewRunner(t.TempDir())
	missing := filepath.Join(t.TempDir(), "missing")
	var stdout bytes.Buffer
	_, err := runner.RunContext(context.Background(), &Request{
		Root: cli.RootOptions{},
		Exec: cli.ExecOptions{
			Shared: cli.SharedOptions{CWD: missing},
			Prompt: "must not run",
			JSON:   true,
		},
	}, strings.NewReader(""), &stdout, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "working directory") {
		t.Fatalf("RunContext() error = %v", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want no lifecycle events", stdout.String())
	}
}

func TestWriteStdinCompletionMapsToOriginalCommandExecutionLikeRust(t *testing.T) {
	running := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{CallID: "write-running", ToolName: tool.PlainName(tool.DefaultWriteStdinToolName)},
		Output: &tool.Output{Success: true, Data: map[string]any{
			"process_id":    42,
			"event_call_id": "exec-original",
			"hook_command":  "sleep then print",
		}},
	}
	if events := eventsFromToolExecution(running); len(events) != 0 {
		t.Fatalf("running write_stdin events = %#v, want none", events)
	}

	completed := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{CallID: "write-complete", ToolName: tool.PlainName(tool.DefaultWriteStdinToolName)},
		Output: &tool.Output{Success: true, Data: map[string]any{
			"exit_code":     0,
			"event_call_id": "exec-original",
			"hook_command":  "sleep then print",
			"hook_response": "done\n",
		}},
	}
	events := eventsFromToolExecution(completed)
	if len(events) != 1 || events[0].Type != "item.completed" || events[0].Item == nil {
		t.Fatalf("completed write_stdin events = %#v", events)
	}
	item := events[0].Item
	if item.Type != "command_execution" || item.ID != "exec-original" || item.Command != "sleep then print" || item.ExitCode == nil || *item.ExitCode != 0 || item.AggregatedOutput == nil || *item.AggregatedOutput != "done\n" {
		t.Fatalf("command completion item = %#v", item)
	}
}

func TestCodeModeDoesNotExposeNestedCommandsAsTopLevelEvents(t *testing.T) {
	execution := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "code-call",
			ToolName: tool.PlainName(tool.CodeModeExecToolName),
			Context: map[string]any{
				"code_mode_nested_tool_started":   tool.CodeModeNestedToolStartedFunc(func(context.Context, *tool.Invocation, time.Time) {}),
				"code_mode_nested_tool_completed": tool.CodeModeNestedToolCompletedFunc(func(context.Context, *tool.Invocation, *tool.Output, error, time.Time, time.Time) {}),
			},
		},
		Output: &tool.Output{Success: true, Data: map[string]any{
			"nested_commands":   []string{"curl weather"},
			"nested_outputs":    []string{"sunny"},
			"nested_exit_codes": []int{0},
		}},
	}
	if events := eventsFromToolExecution(execution); len(events) != 0 {
		t.Fatalf("nested command events = %#v, want none", events)
	}
}

func TestCodeModeSessionItemsKeepOuterExchangeResponseOnlyAndPersistNestedCommandsLikeRust(t *testing.T) {
	now := time.Date(2026, 11, 28, 1, 2, 3, 0, time.UTC)
	execution := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "code-call",
			ToolName: tool.PlainName(tool.CodeModeExecToolName),
			Payload:  tool.Payload{Kind: tool.PayloadCustom, Input: `text("done")`},
		},
		Output: &tool.Output{
			CallID:   "code-call",
			ToolName: tool.PlainName(tool.CodeModeExecToolName),
			Success:  true,
			Body:     "done",
			Data: map[string]any{
				"nested_commands":   []string{"Write-Output APPROVAL_TOOL_OK"},
				"nested_outputs":    []string{"APPROVAL_TOOL_OK\r\n"},
				"nested_exit_codes": []int{0},
			},
			CompletedAt: now,
		},
	}

	items := sessionItemsForToolExecution("turn-1", "1", execution, now, nil)
	if len(items) != 3 {
		t.Fatalf("session items = %#v, want outer call, nested command, outer output", items)
	}
	for _, index := range []int{0, 2} {
		if responseOnly, _ := items[index].Metadata["responseOnly"].(bool); !responseOnly {
			t.Fatalf("outer item %d metadata = %#v, want responseOnly", index, items[index].Metadata)
		}
	}
	command := items[1]
	if command.Type != "commandExecution" || command.Text != "APPROVAL_TOOL_OK\r\n" || command.Data["status"] != "completed" || command.Data["exitCode"] != 0 {
		t.Fatalf("nested command item = %#v", command)
	}
	if got := command.Data["command"]; !reflect.DeepEqual(got, []string{"Write-Output", "APPROVAL_TOOL_OK"}) {
		t.Fatalf("nested command argv = %#v", got)
	}
}

func TestApplyPatchCallIsResponseOnlyAndOutputProjectsOneFileChangeLikeRust(t *testing.T) {
	now := time.Date(2026, 11, 28, 1, 2, 3, 0, time.UTC)
	call := sessionItemFromAgentItem("turn-1", "assistant-1", "response-1", &model.AgentItem{
		ID: "ctc-patch", Type: "custom_tool_call", Name: tool.DefaultApplyPatchToolName, CallID: "patch-call",
		Input: "*** Begin Patch\n*** Add File: aligned.txt\n+aligned\n*** End Patch",
	}, nil, now, nil, nil)
	if responseOnly, _ := call.Metadata["responseOnly"].(bool); !responseOnly {
		t.Fatalf("model apply_patch call metadata = %#v, want responseOnly", call.Metadata)
	}
	execution := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "patch-call",
			ToolName: tool.PlainName(tool.DefaultApplyPatchToolName),
			Payload:  tool.Payload{Kind: tool.PayloadCustom, Input: "*** Begin Patch\n*** Add File: aligned.txt\n+aligned\n*** End Patch"},
		},
		Output: &tool.Output{
			CallID: "patch-call", ToolName: tool.PlainName(tool.DefaultApplyPatchToolName), Success: true,
			Data: map[string]any{
				"fileChange": true,
				"status":     "completed",
				"changes":    []map[string]any{{"path": "aligned.txt", "kind": map[string]any{"type": "add"}}},
			},
		},
	}

	items := sessionItemsForToolExecution("turn-1", "1", execution, now, nil)
	if len(items) != 2 {
		t.Fatalf("execution session items = %#v, want call and output", items)
	}
	if responseOnly, _ := items[0].Metadata["responseOnly"].(bool); !responseOnly {
		t.Fatalf("apply_patch call metadata = %#v, want responseOnly", items[0].Metadata)
	}
	if responseOnly, _ := items[1].Metadata["responseOnly"].(bool); responseOnly {
		t.Fatalf("apply_patch output metadata = %#v, want thread projection", items[1].Metadata)
	}
}

func TestCodeModeNestedCommandCollectorPersistsCanonicalCommandLikeRust(t *testing.T) {
	now := time.Date(2026, 11, 28, 1, 2, 3, 0, time.UTC)
	exitCode := 0
	collector := &execStreamEventCollector{liveTurnID: "turn-1", liveNow: func() time.Time { return now }}
	execution := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "nested-command",
			ToolName: tool.PlainName(tool.DefaultExecCommandToolName),
			Source:   "code_mode",
			Context:  map[string]any{tool.CodeModeOutputCallIDContextKey: "code-call"},
			Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"cmd":"Write-Output APPROVAL_TOOL_OK"}`},
		},
		Output: &tool.Output{
			Success: true,
			Body:    "APPROVAL_TOOL_OK\r\n",
			Data: map[string]any{
				"exit_code": 0,
				"stdout":    "APPROVAL_TOOL_OK\r\n",
			},
		},
		StartedAt:  now.Add(-time.Second),
		FinishedAt: now,
	}
	collector.recordNestedCommandExecution(execution)
	if len(collector.nestedCommandItems) != 1 {
		t.Fatalf("nested command items = %#v", collector.nestedCommandItems)
	}
	item := collector.nestedCommandItems[0]
	if item.Type != "commandExecution" || item.Text != "APPROVAL_TOOL_OK\r\n" || item.Data["status"] != "completed" || item.Data["exitCode"] != exitCode {
		t.Fatalf("nested command item = %#v", item)
	}
	gotCommand, _ := item.Data["command"].([]string)
	if len(gotCommand) < 2 || !reflect.DeepEqual(gotCommand[len(gotCommand)-2:], []string{"-Command", "Write-Output APPROVAL_TOOL_OK"}) {
		t.Fatalf("nested command argv = %#v, want resolved shell argv", item.Data["command"])
	}
	if got := item.Metadata["outerCallId"]; got != "code-call" {
		t.Fatalf("outer call id = %#v", got)
	}
	outer := []session.Item{
		{Type: "custom_tool_call", Name: tool.CodeModeExecToolName, CallID: "code-call"},
		{Type: "tool_output", CallID: "code-call"},
		{ID: "assistant", Type: "agent_message", Role: "assistant"},
	}
	merged := mergeCodeModeNestedCommandSessionItems(outer, collector)
	wantOrder := []string{"custom_tool_call", "commandExecution", "tool_output", "agent_message"}
	if len(merged) != len(wantOrder) {
		t.Fatalf("merged items = %#v, want %d items", merged, len(wantOrder))
	}
	for index := range wantOrder {
		if merged[index].Type != wantOrder[index] {
			t.Fatalf("merged item %d type = %q, want %q", index, merged[index].Type, wantOrder[index])
		}
	}
	outer = suppressCodeModeOuterLifecycleWhenNested(outer, collector)
	for index := range outer[:2] {
		if responseOnly, _ := outer[index].Metadata["responseOnly"].(bool); !responseOnly {
			t.Fatalf("outer item %d metadata = %#v, want responseOnly", index, outer[index].Metadata)
		}
	}
}

func TestCodeModeNestedBackgroundCommandCompletesOnlyAfterWriteStdinLikeRust(t *testing.T) {
	now := time.Date(2026, 11, 28, 1, 2, 3, 0, time.UTC)
	collector := &execStreamEventCollector{liveTurnID: "turn-1", liveNow: func() time.Time { return now }}
	running := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "nested-start",
			ToolName: tool.PlainName(tool.DefaultExecCommandToolName),
			Source:   "code_mode",
			Context:  map[string]any{tool.CodeModeOutputCallIDContextKey: "outer-start"},
			Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"cmd":"sleep then print"}`},
		},
		Output: &tool.Output{Success: true, Data: map[string]any{
			"process_id":    42,
			"event_call_id": "nested-start",
			"hook_command":  "sleep then print",
		}},
		StartedAt:  now.Add(-10 * time.Second),
		FinishedAt: now,
	}
	collector.recordNestedCommandExecution(running)
	if len(collector.nestedCommandItems) != 0 {
		t.Fatalf("running command items = %#v, want no completed command", collector.nestedCommandItems)
	}
	if _, ok := collector.nestedCommandOuterCallIDs["outer-start"]; !ok {
		t.Fatalf("running command outer calls = %#v, want outer-start", collector.nestedCommandOuterCallIDs)
	}

	completed := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "nested-poll",
			ToolName: tool.PlainName(tool.DefaultWriteStdinToolName),
			Source:   "code_mode",
			Context:  map[string]any{tool.CodeModeOutputCallIDContextKey: "outer-poll"},
		},
		Output: &tool.Output{Success: true, Data: map[string]any{
			"exit_code":     0,
			"event_call_id": "nested-start",
			"hook_command":  "sleep then print",
			"hook_response": "done\n",
		}},
		StartedAt:  now,
		FinishedAt: now.Add(2 * time.Second),
	}
	collector.recordNestedCommandExecution(completed)
	if len(collector.nestedCommandItems) != 1 {
		t.Fatalf("completed command items = %#v, want one command", collector.nestedCommandItems)
	}
	item := collector.nestedCommandItems[0]
	if item.ID != "nested-start" || item.Text != "done\n" || item.Data["status"] != "completed" || item.Metadata["outerCallId"] != "outer-poll" {
		t.Fatalf("completed background command item = %#v", item)
	}
	gotCommand, _ := item.Data["command"].([]string)
	if len(gotCommand) < 2 || !reflect.DeepEqual(gotCommand[len(gotCommand)-2:], []string{"-Command", "sleep then print"}) {
		t.Fatalf("completed background command argv = %#v, want startup argv", item.Data["command"])
	}

	outer := []session.Item{
		{Type: "custom_tool_call", Name: tool.CodeModeExecToolName, CallID: "outer-start"},
		{Type: "tool_output", CallID: "outer-start"},
		{Type: "custom_tool_call", Name: tool.CodeModeExecToolName, CallID: "outer-poll"},
		{Type: "tool_output", CallID: "outer-poll"},
	}
	merged := mergeCodeModeNestedCommandSessionItems(outer, collector)
	wantOrder := []string{"custom_tool_call", "tool_output", "custom_tool_call", "commandExecution", "tool_output"}
	if len(merged) != len(wantOrder) {
		t.Fatalf("merged background items = %#v, want %d items", merged, len(wantOrder))
	}
	for index := range wantOrder {
		if merged[index].Type != wantOrder[index] {
			t.Fatalf("merged background item %d type = %q, want %q", index, merged[index].Type, wantOrder[index])
		}
	}
	outer = suppressCodeModeOuterLifecycleWhenNested(outer, collector)
	for index := range outer {
		if responseOnly, _ := outer[index].Metadata["responseOnly"].(bool); !responseOnly {
			t.Fatalf("outer background item %d metadata = %#v, want responseOnly", index, outer[index].Metadata)
		}
	}
}

func TestViewImageExecutionDoesNotExposeImageDataAsGenericSDKToolOutput(t *testing.T) {
	execution := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "view-image-call",
			ToolName: tool.PlainName(tool.ViewImageToolName),
			Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"path":"screenshot.png"}`},
		},
		Output: &tool.Output{
			Success: true,
			Body:    `{"image_url":"data:image/png;base64,large"}`,
		},
	}
	if events := eventsFromToolExecution(execution); len(events) != 0 {
		t.Fatalf("view_image SDK events = %#v, want none", events)
	}
}

func TestEmitFinalEventsIncludesAgentMessagesAfterStreaming(t *testing.T) {
	result := &turn.AgentLoopResult{
		Responses: []*model.AgentResponse{{
			ResponseID: "resp-first",
			Items: []model.AgentItem{{
				ID:   "msg-skill",
				Type: "agent_message",
				Text: "Using the openai-docs skill because you invoked it.",
			}, {
				ID:     "call-1",
				Type:   "function_call",
				Name:   "exec_command",
				CallID: "call-1",
			}},
		}, {
			ResponseID: "resp-final",
			Items: []model.AgentItem{{
				ID:   "msg-ready",
				Type: "agent_message",
				Text: "Ready - I'll use official OpenAI docs/manual sources.",
			}},
		}},
		ToolExecutions: []turn.ToolExecutionResult{{
			Invocation: &tool.Invocation{
				CallID:   "call-1",
				ToolName: tool.PlainName("exec_command"),
				Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"cmd":"Get-Content SKILL.md"}`},
			},
			Output: &tool.Output{CallID: "call-1", Success: true, Body: "skill contents"},
		}},
	}
	result.Response = result.Responses[1]
	sink := newExecEventSink(nil, false)

	if err := emitFinalEventsFromAgentResult(sink, result, false); err != nil {
		t.Fatalf("emitFinalEventsFromAgentResult() error = %v", err)
	}

	events := sink.Events()
	if execEventItemIndex(events, "msg-skill") < 0 || execEventItemIndex(events, "msg-ready") < 0 {
		t.Fatalf("agent message completed events missing: %#v", events)
	}
	if execEventItemIndex(events, "tool-output-call-1") < 0 {
		t.Fatalf("tool output event missing: %#v", events)
	}
	if execEventTypeIndex(events, "turn.completed") < 0 {
		t.Fatalf("turn.completed missing: %#v", events)
	}
}

// TestEmitFinalEventsKeepsReasoningWithRawContentLikeRust: Rust's protocol
// reasoning item carries both `summary` and `content`, so an item with only raw
// reasoning content is still emitted; only an item with neither is dropped.
func TestEmitFinalEventsKeepsReasoningWithRawContentLikeRust(t *testing.T) {
	result := &turn.AgentLoopResult{
		Response: &model.AgentResponse{
			Items: []model.AgentItem{{
				ID:   "reasoning-empty",
				Type: "reasoning",
				Text: "raw reasoning should not be emitted",
				Data: map[string]any{"content": []string{"raw reasoning should not be emitted"}},
			}, {
				ID:   "reasoning-blank",
				Type: "reasoning",
				Data: map[string]any{"summary": []string{"  "}},
			}, {
				ID:   "msg-final",
				Type: "agent_message",
				Text: "done",
			}},
		},
		Usage: model.AgentUsage{InputTokens: 1, OutputTokens: 2},
	}
	sink := newExecEventSink(nil, false)
	if err := emitFinalEventsFromAgentResult(sink, result, false); err != nil {
		t.Fatalf("emitFinalEventsFromAgentResult() error = %v", err)
	}
	events := sink.Events()
	index := execEventItemIndex(events, "reasoning-empty")
	if index < 0 {
		t.Fatalf("reasoning with raw content should emit an item event: %#v", events)
	} else if events[index].Item == nil || len(events[index].Item.Content) == 0 || len(events[index].Item.Summary) != 0 {
		t.Fatalf("raw reasoning item = %#v", events[index])
	}
	if execEventItemIndex(events, "reasoning-blank") >= 0 {
		t.Fatalf("blank reasoning should not emit item events: %#v", events)
	}
	if execEventItemIndex(events, "msg-final") < 0 {
		t.Fatalf("final message missing from events: %#v", events)
	}
}

func TestEmitFinalEventsMapsUpdatePlanToTodoList(t *testing.T) {
	result := &turn.AgentLoopResult{
		Response: &model.AgentResponse{},
		ToolExecutions: []turn.ToolExecutionResult{{
			Invocation: &tool.Invocation{
				CallID:   "plan-1",
				ToolName: tool.PlainName("update_plan"),
				Payload: tool.Payload{
					Kind:      tool.PayloadFunction,
					Arguments: `{"plan":[{"step":"step one","status":"in_progress"},{"step":"step two","status":"completed"}]}`,
				},
			},
			Output: &tool.Output{
				CallID:   "plan-1",
				ToolName: tool.PlainName("update_plan"),
				Success:  true,
				Data: map[string]any{
					"planUpdate": true,
					"plan": []tool.PlanItem{{
						Step:   "step one",
						Status: tool.PlanInProgress,
					}, {
						Step:   "step two",
						Status: tool.PlanCompleted,
					}},
				},
			},
		}},
		Usage: model.AgentUsage{InputTokens: 1, OutputTokens: 2},
	}
	sink := newExecEventSink(nil, false)
	if err := emitFinalEventsFromAgentResult(sink, result, false); err != nil {
		t.Fatalf("emitFinalEventsFromAgentResult() error = %v", err)
	}
	events := sink.Events()
	startedIndex := execEventTypeAndItemIndex(events, "item.started", "todo-list-plan-1")
	completedIndex := execEventTypeAndItemIndex(events, "item.completed", "todo-list-plan-1")
	turnCompletedIndex := execEventTypeIndex(events, "turn.completed")
	if startedIndex < 0 || completedIndex < 0 || turnCompletedIndex < 0 || !(startedIndex < completedIndex && completedIndex < turnCompletedIndex) {
		t.Fatalf("todo list lifecycle missing or out of order: %#v", events)
	}
	todo := events[completedIndex].Item
	if todo.Type != "todo_list" || len(todo.Items) != 2 || todo.Items[0].Text != "step one" || todo.Items[0].Completed || !todo.Items[1].Completed {
		t.Fatalf("todo list item = %#v", todo)
	}
	if execEventItemIndex(events, "tool-call-plan-1") >= 0 || execEventItemIndex(events, "tool-output-plan-1") >= 0 {
		t.Fatalf("update_plan should not emit generic tool events: %#v", events)
	}
}

func TestEmitFinalEventsMapsMultipleUpdatePlansToTodoListLifecycleLikeRust(t *testing.T) {
	result := &turn.AgentLoopResult{
		Response: &model.AgentResponse{},
		ToolExecutions: []turn.ToolExecutionResult{{
			Invocation: &tool.Invocation{
				CallID:   "plan-1",
				ToolName: tool.PlainName("update_plan"),
			},
			Output: &tool.Output{
				CallID:   "plan-1",
				ToolName: tool.PlainName("update_plan"),
				Success:  true,
				Data: map[string]any{
					"planUpdate": true,
					"plan": []tool.PlanItem{{
						Step:   "step one",
						Status: tool.PlanPending,
					}, {
						Step:   "step two",
						Status: tool.PlanInProgress,
					}},
				},
			},
		}, {
			Invocation: &tool.Invocation{
				CallID:   "plan-2",
				ToolName: tool.PlainName("update_plan"),
			},
			Output: &tool.Output{
				CallID:   "plan-2",
				ToolName: tool.PlainName("update_plan"),
				Success:  true,
				Data: map[string]any{
					"planUpdate": true,
					"plan": []tool.PlanItem{{
						Step:   "step one",
						Status: tool.PlanCompleted,
					}, {
						Step:   "step two",
						Status: tool.PlanInProgress,
					}},
				},
			},
		}},
	}
	sink := newExecEventSink(nil, false)
	if err := emitFinalEventsFromAgentResult(sink, result, false); err != nil {
		t.Fatalf("emitFinalEventsFromAgentResult() error = %v", err)
	}
	events := sink.Events()
	startedIndex := execEventTypeAndItemIndex(events, "item.started", "todo-list-plan-1")
	updatedIndex := execEventTypeAndItemIndex(events, "item.updated", "todo-list-plan-1")
	completedIndex := execEventTypeAndItemIndex(events, "item.completed", "todo-list-plan-1")
	if startedIndex < 0 || updatedIndex < 0 || completedIndex < 0 || !(startedIndex < updatedIndex && updatedIndex < completedIndex) {
		t.Fatalf("todo list lifecycle missing or out of order: %#v", events)
	}
	updated := events[updatedIndex].Item
	if len(updated.Items) != 2 || !updated.Items[0].Completed || updated.Items[1].Completed {
		t.Fatalf("updated todo items = %#v", updated.Items)
	}
	completed := events[completedIndex].Item
	if len(completed.Items) != 2 || !completed.Items[0].Completed || completed.Items[1].Completed {
		t.Fatalf("completed todo items = %#v", completed.Items)
	}
	if execEventItemIndex(events, "tool-call-plan-1") >= 0 ||
		execEventItemIndex(events, "tool-output-plan-1") >= 0 ||
		execEventItemIndex(events, "tool-call-plan-2") >= 0 ||
		execEventItemIndex(events, "tool-output-plan-2") >= 0 {
		t.Fatalf("update_plan should not emit generic tool events: %#v", events)
	}
}

func TestExecStreamEventCollectorDefersExecCommandUntilToolStarted(t *testing.T) {
	collector := &execStreamEventCollector{streamAssistantDeltas: true}
	collector.Handle(&model.ResponsesStreamEvent{
		Kind: model.ResponsesStreamEventOutputAdded,
		Item: &model.AgentItem{ID: "msg-1", Type: "agent_message"},
	})
	collector.Handle(&model.ResponsesStreamEvent{
		Kind:   model.ResponsesStreamEventOutputText,
		ItemID: "msg-1",
		Delta:  "hello ",
	})
	collector.Handle(&model.ResponsesStreamEvent{
		Kind:   model.ResponsesStreamEventToolInputDelta,
		ItemID: "call-1",
		CallID: "call-1",
		Delta:  "patch",
	})
	collector.Handle(&model.ResponsesStreamEvent{
		Kind: model.ResponsesStreamEventRateLimits,
		RateLimit: &model.ResponsesRateLimitSnapshot{
			LimitID: "codex",
		},
	})
	collector.Handle(&model.ResponsesStreamEvent{
		Kind: model.ResponsesStreamEventOutputAdded,
		Item: &model.AgentItem{
			ID:        "call-1",
			Type:      "function_call",
			Name:      "exec_command",
			CallID:    "call-1",
			Arguments: `{"cmd":"date"}`,
		},
	})
	events := collector.Events()
	if len(events) != 1 || events[0].Type != "item.delta" || events[0].Delta == nil || events[0].Delta.Text != "hello " {
		t.Fatalf("assistant stream event = %#v", events)
	}

	collector.ToolStarted(context.Background(), &tool.Invocation{
		CallID:   "call-1",
		ToolName: tool.PlainName(tool.DefaultExecCommandToolName),
		Payload: tool.Payload{
			Kind:      tool.PayloadFunction,
			Arguments: `{"cmd":"date"}`,
		},
	}, time.Now())
	events = collector.Events()
	if len(events) != 2 || events[1].Type != "item.started" || events[1].Item == nil {
		t.Fatalf("tool start event = %#v", events)
	}
	if events[1].Item.Type != "command_execution" || events[1].Item.ID != "call-1" || events[1].Item.Command != "date" {
		t.Fatalf("command start item = %#v", events[1].Item)
	}
}

func TestExecStreamEventCollectorClearsRetryBeforeRecoveredDelta(t *testing.T) {
	collector := &execStreamEventCollector{streamAssistantDeltas: true}
	collector.Handle(&model.ResponsesStreamEvent{Kind: model.ResponsesStreamEventRetrying, RetryAttempt: 2, RetryMax: 5})
	collector.Handle(&model.ResponsesStreamEvent{Kind: model.ResponsesStreamEventOutputText, ItemID: "msg-1", Delta: "recovered"})

	events := collector.Events()
	if len(events) != 3 || events[0].Type != "turn.reconnecting" || events[1].Type != "turn.reconnected" || events[2].Type != "item.delta" {
		t.Fatalf("recovery event order = %#v", execEventTypes(events))
	}
}

func TestExecStreamEventCollectorDefersApplyPatchBeginUntilValidation(t *testing.T) {
	collector := &execStreamEventCollector{streamAssistantDeltas: true, workingDirectory: t.TempDir()}
	patch := "*** Begin Patch\n*** Add File: a.txt\n+hello\n*** End Patch"
	collector.Handle(&model.ResponsesStreamEvent{
		Kind: model.ResponsesStreamEventOutputAdded,
		Item: &model.AgentItem{ID: "patch-1", Type: "custom_tool_call", Name: tool.DefaultApplyPatchToolName, CallID: "patch-1", Input: patch},
	})
	if events := collector.Events(); len(events) != 0 {
		t.Fatalf("generic apply_patch events = %#v, want none", events)
	}

	collector.ToolStarted(context.Background(), &tool.Invocation{
		CallID:   "patch-1",
		ToolName: tool.PlainName(tool.DefaultApplyPatchToolName),
		Payload:  tool.Payload{Kind: tool.PayloadCustom, Input: patch},
	}, time.Now())
	if events := collector.Events(); len(events) != 0 {
		t.Fatalf("pre-validation apply_patch events = %#v, want none", events)
	}
}

func TestExecStreamEventCollectorPreservesCommentaryBeforeToolStart(t *testing.T) {
	collector := &execStreamEventCollector{streamAssistantDeltas: true}
	collector.Handle(&model.ResponsesStreamEvent{
		Kind:   model.ResponsesStreamEventOutputAdded,
		ItemID: "msg-commentary",
		Item: &model.AgentItem{ID: "msg-commentary", Type: "agent_message", Data: map[string]any{
			"phase": "commentary",
		}},
	})
	collector.Handle(&model.ResponsesStreamEvent{
		Kind:   model.ResponsesStreamEventOutputText,
		ItemID: "msg-commentary",
		Delta:  "我查询一下天气。",
	})
	collector.Handle(&model.ResponsesStreamEvent{
		Kind:   model.ResponsesStreamEventOutputDone,
		ItemID: "msg-commentary",
		Item: &model.AgentItem{ID: "msg-commentary", Type: "agent_message", Text: "我查询一下天气。", Data: map[string]any{
			"phase": "commentary",
		}},
	})
	collector.ToolStarted(context.Background(), &tool.Invocation{
		CallID:   "call-weather",
		ToolName: tool.PlainName(tool.DefaultExecCommandToolName),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"cmd":"curl weather"}`},
	}, time.Now())
	events := collector.Events()
	if len(events) != 3 || events[0].Type != "item.delta" || events[1].Type != "item.completed" || events[2].Type != "item.started" {
		t.Fatalf("event order = %#v", events)
	}
	if events[0].Delta == nil || events[0].Delta.Text != "我查询一下天气。" {
		t.Fatalf("commentary event = %#v", events[0])
	}
	if events[1].Item == nil || events[1].Item.Phase != "commentary" {
		t.Fatalf("commentary completion = %#v", events[1])
	}
	if events[2].Item == nil || events[2].Item.Type != "command_execution" {
		t.Fatalf("tool event = %#v", events[2])
	}
}

func TestExecStreamEventCollectorPreservesWhitespaceOnlyAssistantDeltas(t *testing.T) {
	collector := &execStreamEventCollector{streamAssistantDeltas: true}
	for _, delta := range []string{"first line", "\n\n", "second line"} {
		collector.Handle(&model.ResponsesStreamEvent{
			Kind:   model.ResponsesStreamEventOutputText,
			ItemID: "msg-1",
			Delta:  delta,
		})
	}
	collector.Handle(&model.ResponsesStreamEvent{
		Kind:   model.ResponsesStreamEventOutputDone,
		ItemID: "msg-1",
		Item: &model.AgentItem{
			ID:   "msg-1",
			Type: "agent_message",
			Text: "first line\n\nsecond line",
		},
	})

	events := collector.Events()
	if len(events) != 4 {
		t.Fatalf("events = %#v, want three deltas and one completed event", events)
	}
	var streamed strings.Builder
	for _, event := range events[:3] {
		if event.Type != "item.delta" || event.Delta == nil {
			t.Fatalf("stream event = %#v, want item.delta", event)
		}
		streamed.WriteString(event.Delta.Text)
	}
	if got, want := streamed.String(), "first line\n\nsecond line"; got != want {
		t.Fatalf("streamed text = %q, want %q", got, want)
	}
	if event := events[3]; event.Type != "item.completed" || event.Item == nil || event.Item.Text != streamed.String() {
		t.Fatalf("completed event = %#v, want final text matching streamed text", event)
	}
}

func TestExecStreamEventCollectorCompletesMessageWithoutTextDeltas(t *testing.T) {
	collector := &execStreamEventCollector{streamAssistantDeltas: true}
	collector.Handle(&model.ResponsesStreamEvent{
		Kind:   model.ResponsesStreamEventOutputDone,
		ItemID: "msg-commentary",
		Item: &model.AgentItem{
			ID:   "msg-commentary",
			Type: "agent_message",
			Text: "我查询一下天气。",
		},
	})
	events := collector.Events()
	if len(events) != 2 || events[0].Type != "item.delta" || events[1].Type != "item.completed" {
		t.Fatalf("completed-only events = %#v", events)
	}
	if events[0].Delta == nil || events[0].Delta.Text != "我查询一下天气。" {
		t.Fatalf("completed-only delta = %#v", events[0])
	}
}

func TestExecStreamEventCollectorDefersMCPUntilToolStarted(t *testing.T) {
	collector := &execStreamEventCollector{}
	collector.Handle(&model.ResponsesStreamEvent{
		Kind: model.ResponsesStreamEventOutputAdded,
		Item: &model.AgentItem{
			ID:        "call-mcp",
			Type:      "function_call",
			Name:      "geogebra_create_point",
			Namespace: "mcp__geogebra",
			CallID:    "call-mcp",
			Arguments: `{"label":"A"}`,
		},
	})
	if events := collector.Events(); len(events) != 0 {
		t.Fatalf("model output-added should not create a generic MCP exec cell: %#v", events)
	}

	collector.ToolStarted(context.Background(), &tool.Invocation{
		CallID:   "call-mcp",
		ToolName: tool.NamespacedName("mcp__geogebra", "geogebra_create_point"),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"label":"A"}`},
	}, time.Now())
	events := collector.Events()
	if len(events) != 1 || events[0].Item == nil || events[0].Item.Type != "mcp_tool_call" {
		t.Fatalf("MCP start event = %#v", events)
	}
	if events[0].Item.ID != "call-mcp" || events[0].Item.Server != "geogebra" || events[0].Item.Tool != "geogebra_create_point" {
		t.Fatalf("MCP start item = %#v", events[0].Item)
	}
}

func TestExecStreamEventCollectorEmitsWebSearchStartedOnToolStarted(t *testing.T) {
	collector := &execStreamEventCollector{}
	collector.ToolStarted(context.Background(), &tool.Invocation{
		CallID:   "call-web-search",
		ToolName: tool.NamespacedName(turn.WebSearchNamespace, turn.WebSearchRunTool),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"search_query":[{"q":"rust"}]}`},
	}, time.Now())
	events := collector.Events()
	if len(events) != 1 || events[0].Type != "item.started" || events[0].Item == nil {
		t.Fatalf("web search start event = %#v", events)
	}
	if events[0].Item.Type != "web_search" || events[0].Item.ID != "call-web-search" {
		t.Fatalf("web search start item = %#v", events[0].Item)
	}
}

func TestExecStreamEventCollectorEmitsCanonicalStandaloneWebSearchLifecycle(t *testing.T) {
	collector := &execStreamEventCollector{}
	invocation := &tool.Invocation{
		CallID:   "call-web-search",
		ToolName: tool.NamespacedName(turn.WebSearchNamespace, turn.WebSearchRunTool),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"search_query":[{"q":"rust"}]}`},
	}
	collector.Handle(&model.ResponsesStreamEvent{
		Kind: model.ResponsesStreamEventOutputAdded,
		Item: &model.AgentItem{
			ID:        "fc-web-search",
			Type:      "function_call",
			Name:      turn.WebSearchRunTool,
			Namespace: turn.WebSearchNamespace,
			CallID:    invocation.CallID,
			Arguments: invocation.Payload.Arguments,
		},
	})
	if events := collector.Events(); len(events) != 0 {
		t.Fatalf("model function call should not emit a generic tool item: %#v", events)
	}

	collector.ToolStarted(context.Background(), invocation, time.Now())
	collector.ToolCompleted(context.Background(), &turn.ToolExecutionResult{
		Invocation: invocation,
		Output: &tool.Output{
			CallID:   invocation.CallID,
			ToolName: invocation.ToolName,
			Success:  true,
			Data: map[string]any{
				"web_search": true,
				"web_search_action": map[string]any{
					"type":  "search",
					"query": "rust",
				},
			},
		},
	})
	events := collector.Events()
	if len(events) != 2 {
		t.Fatalf("web search lifecycle = %#v", events)
	}
	if events[0].Type != "item.started" || events[1].Type != "item.completed" {
		t.Fatalf("web search event types = %#v", events)
	}
	for _, event := range events {
		if event.Item == nil || event.Item.Type != "web_search" || event.Item.ID != invocation.CallID {
			t.Fatalf("web search item = %#v", event.Item)
		}
	}
	if events[1].Item.Query != "rust" || events[1].Item.Action["type"] != "search" {
		t.Fatalf("completed web search item = %#v", events[1].Item)
	}

	flattened := *invocation
	flattened.ToolName = tool.PlainName("web.run")
	flattenedEvents := eventsFromToolExecution(&turn.ToolExecutionResult{
		Invocation: &flattened,
		Output: &tool.Output{
			CallID:   flattened.CallID,
			ToolName: flattened.ToolName,
			Success:  true,
			Data: map[string]any{
				"web_search_action": map[string]any{"type": "search", "query": "rust"},
			},
		},
	})
	if len(flattenedEvents) != 1 || flattenedEvents[0].Item == nil || flattenedEvents[0].Item.Type != "web_search" {
		t.Fatalf("flattened web.run lifecycle = %#v", flattenedEvents)
	}
	flattenedStart := eventsFromToolCallExecution(&turn.ToolExecutionResult{Invocation: &flattened})
	if len(flattenedStart) != 1 || flattenedStart[0].Item == nil || flattenedStart[0].Item.Type != "web_search" {
		t.Fatalf("flattened web.run start mapping = %#v", flattenedStart)
	}
	flattenedCompleted, ok := eventFromToolOutputExecution(&turn.ToolExecutionResult{
		Invocation: &flattened,
		Output: &tool.Output{
			CallID:   flattened.CallID,
			ToolName: flattened.ToolName,
			Success:  true,
			Data: map[string]any{
				"web_search_action": map[string]any{"type": "search", "query": "rust"},
			},
		},
	})
	if !ok || flattenedCompleted.Item == nil || flattenedCompleted.Item.Type != "web_search" {
		t.Fatalf("flattened web.run completion mapping = %#v, ok=%v", flattenedCompleted, ok)
	}
}

// TestExecWebSearchPageActionsAndResultsSurviveJSONOutput mirrors Rust's
// `web_search_page_actions_and_results_survive_json_output` (#46319): open_page
// and find_in_page actions keep their URLs and patterns in the exec JSON item,
// and the structured results are forwarded with Rust's absent-vs-empty
// distinction.
func TestExecWebSearchPageActionsAndResultsSurviveJSONOutput(t *testing.T) {
	const url = "https://example.com/docs"
	actions := []struct {
		name      string
		action    map[string]any
		want      map[string]any
		wantQuery string
	}{
		{
			name:      "open_page",
			action:    map[string]any{"type": "openPage", "url": url},
			want:      map[string]any{"type": "open_page", "url": url},
			wantQuery: url,
		},
		{
			name:      "find_in_page",
			action:    map[string]any{"type": "findInPage", "url": url, "pattern": "configuration"},
			want:      map[string]any{"type": "find_in_page", "url": url, "pattern": "configuration"},
			wantQuery: "'configuration' in " + url,
		},
	}
	resultCases := []struct {
		name    string
		results []any
		absent  bool
	}{
		{name: "absent", absent: true},
		{name: "empty", results: []any{}},
		{name: "success", results: []any{map[string]any{"url": url, "content": "configuration"}}},
		{name: "error", results: []any{map[string]any{"url": url, "error": map[string]any{"status": float64(404)}}}},
	}

	for _, action := range actions {
		for _, resultCase := range resultCases {
			t.Run(action.name+"/"+resultCase.name, func(t *testing.T) {
				data := map[string]any{"web_search_action": action.action}
				if !resultCase.absent {
					data["web_search_results"] = resultCase.results
				}
				invocation := &tool.Invocation{
					CallID:   "search-1",
					ToolName: tool.NamespacedName(turn.WebSearchNamespace, turn.WebSearchRunTool),
					Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"search_query":[{"q":"https://example.com/docs"}]}`},
				}
				events := eventsFromToolExecution(&turn.ToolExecutionResult{
					Invocation: invocation,
					Output: &tool.Output{
						CallID:   invocation.CallID,
						ToolName: invocation.ToolName,
						Success:  true,
						Data:     data,
					},
				})
				if len(events) != 1 {
					t.Fatalf("web search events = %#v", events)
				}
				encoded, err := json.Marshal(events[0])
				if err != nil {
					t.Fatalf("marshal web search event: %v", err)
				}
				var got map[string]any
				if err := json.Unmarshal(encoded, &got); err != nil {
					t.Fatalf("decode web search event: %v", err)
				}
				wantItem := map[string]any{
					"id":      "search-1",
					"type":    "web_search",
					"call_id": "search-1",
					"query":   action.wantQuery,
					"action":  action.want,
				}
				if !resultCase.absent {
					wantItem["results"] = resultCase.results
				}
				want := map[string]any{"type": "item.completed", "item": wantItem}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("web search event = %#v, want %#v", got, want)
				}
			})
		}
	}
}

// TestExecWebSearchJSONKeepsItemAndCallIDsDistinctLikeRust mirrors Rust #66216:
// the exec JSON stream numbers the thread item (`item_N`) while the provider's
// search call id travels in `call_id`. The old shape reused `id` for both,
// which produced duplicate `id` keys between item.started and item.completed.
func TestExecWebSearchJSONKeepsItemAndCallIDsDistinctLikeRust(t *testing.T) {
	var buf bytes.Buffer
	sink := newExecEventSink(&buf, true)
	invocation := &tool.Invocation{
		CallID:   "search-1",
		ToolName: tool.NamespacedName(turn.WebSearchNamespace, turn.WebSearchRunTool),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"search_query":[{"q":"rust async await"}]}`},
	}
	events := eventsFromToolExecution(&turn.ToolExecutionResult{
		Invocation: invocation,
		Output: &tool.Output{
			CallID:   invocation.CallID,
			ToolName: invocation.ToolName,
			Success:  true,
			Data:     map[string]any{"web_search_action": map[string]any{"type": "search", "query": "rust async await"}},
		},
	})
	if len(events) != 1 {
		t.Fatalf("web search events = %#v", events)
	}
	if err := sink.Emit(events[0]); err != nil {
		t.Fatalf("Emit() error = %v", err)
	}
	line := strings.TrimSpace(buf.String())
	var decoded struct {
		Type string         `json:"type"`
		Item map[string]any `json:"item"`
	}
	if err := json.Unmarshal([]byte(line), &decoded); err != nil {
		t.Fatalf("decode emitted event: %v", err)
	}
	if decoded.Type != "item.completed" {
		t.Fatalf("event type = %q, want item.completed", decoded.Type)
	}
	if decoded.Item["id"] != "item_0" || decoded.Item["call_id"] != "search-1" {
		t.Fatalf("web search item ids = %#v, want item_0/search-1", decoded.Item)
	}
	var roundTrip protocol.ThreadEvent
	if err := json.Unmarshal([]byte(line), &roundTrip); err != nil {
		t.Fatalf("decode ThreadEvent: %v", err)
	}
	reencoded, err := json.Marshal(roundTrip)
	if err != nil {
		t.Fatalf("re-encode ThreadEvent: %v", err)
	}
	if string(reencoded) != line {
		t.Fatalf("web search event changed after round trip:\n got: %s\nwant: %s", reencoded, line)
	}
}

func TestExecStreamEventCollectorEmitsImageGenerationStartedOnToolStarted(t *testing.T) {
	collector := &execStreamEventCollector{}
	collector.ToolStarted(context.Background(), &tool.Invocation{
		CallID:   "call-image-gen",
		ToolName: tool.NamespacedName(turn.ImageGenerationNamespace, turn.ImageGenerationToolName),
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"prompt":"a red cube"}`},
	}, time.Now())
	events := collector.Events()
	if len(events) != 1 || events[0].Type != "item.started" || events[0].Item == nil {
		t.Fatalf("image generation start event = %#v", events)
	}
	if events[0].Item.Type != "imageGeneration" || events[0].Item.ID != "call-image-gen" || events[0].Item.Status != "in_progress" {
		t.Fatalf("image generation start item = %#v", events[0].Item)
	}
}

func TestEventsFromToolExecutionHideToolSearchLikeRust(t *testing.T) {
	execution := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{
			CallID:   "search-tools",
			ToolName: tool.PlainName(tool.ToolSearchName),
			Payload:  tool.Payload{Kind: tool.PayloadToolSearch, Search: map[string]any{"query": "geogebra"}},
		},
		Output: &tool.Output{CallID: "search-tools", ToolName: tool.PlainName(tool.ToolSearchName), Success: true},
	}
	if events := eventsFromToolExecution(execution); len(events) != 0 {
		t.Fatalf("tool_search should stay out of the Rust-style transcript: %#v", events)
	}

	collector := &execStreamEventCollector{}
	collector.Handle(&model.ResponsesStreamEvent{
		Kind: model.ResponsesStreamEventOutputAdded,
		Item: &model.AgentItem{ID: "search-tools", Type: "tool_search_call", CallID: "search-tools"},
	})
	if events := collector.Events(); len(events) != 0 {
		t.Fatalf("streamed tool_search should stay hidden: %#v", events)
	}
}

func TestCodeModeWaitIsHiddenAndNotCollaborationTool(t *testing.T) {
	execution := &turn.ToolExecutionResult{
		Invocation: &tool.Invocation{CallID: "wait-cell", ToolName: tool.PlainName("wait"), Payload: tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"cell_id":"1"}`}},
		Output:     &tool.Output{CallID: "wait-cell", ToolName: tool.PlainName("wait"), Success: true, Body: "done"},
	}
	if isCollabExecution(execution) {
		t.Fatal("plain code-mode wait must not be classified as a collaboration tool")
	}
	if events := eventsFromToolExecution(execution); len(events) != 0 {
		t.Fatalf("code-mode wait events = %#v, want hidden", events)
	}
	if _, ok := normalizeCollabToolString("wait"); ok {
		t.Fatal("plain wait must not normalize to wait_agent")
	}
}

func TestExecStreamEventCollectorSkipsReasoningStarted(t *testing.T) {
	collector := &execStreamEventCollector{}
	collector.Handle(&model.ResponsesStreamEvent{
		Kind: model.ResponsesStreamEventOutputAdded,
		Item: &model.AgentItem{
			ID:   "reasoning-1",
			Type: "reasoning",
			Data: map[string]any{"summary": []string{"thinking"}},
		},
	})
	if events := collector.Events(); len(events) != 0 {
		t.Fatalf("reasoning started events = %#v", events)
	}
}

func TestEventFromToolOutputExecutionCarriesOutputDataMetadata(t *testing.T) {
	event, ok := eventFromToolOutputExecution(&turn.ToolExecutionResult{
		Invocation: &tool.Invocation{CallID: "call-approval", ToolName: tool.PlainName("exec_command")},
		Output: &tool.Output{
			Success: false,
			Body:    "Approval required before running command.",
			Data: map[string]any{
				"approval_required": true,
				"reason":            "command requested sandbox permissions",
			},
		},
	})
	if !ok || event.Item == nil {
		t.Fatalf("event = %#v ok=%v", event, ok)
	}
	if event.Item.Metadata["approval_required"] != true || event.Item.Metadata["reason"] != "command requested sandbox permissions" {
		t.Fatalf("metadata = %#v", event.Item.Metadata)
	}
}

func TestExecStreamEventCollectorMapsModelRerouteToErrorItemLikeRust(t *testing.T) {
	collector := &execStreamEventCollector{}
	collector.Handle(&model.ResponsesStreamEvent{
		Kind: model.ResponsesStreamEventModelReroute,
		Reroute: &model.ResponsesModelReroute{
			FromModel: "gpt-5",
			ToModel:   "gpt-5-mini",
			Reason:    "high_risk_cyber_activity",
		},
	})

	events := collector.Events()
	if len(events) != 1 || events[0].Type != "item.completed" || events[0].Item == nil {
		t.Fatalf("events = %#v", events)
	}
	if events[0].Item.Type != "error" ||
		events[0].Item.Message != "model rerouted: gpt-5 -> gpt-5-mini (HighRiskCyberActivity)" {
		t.Fatalf("error item = %#v", events[0].Item)
	}
}

func TestRunJSONSuppressesResponsesDeltasUntilFinalEvents(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	deltaSent := make(chan struct{})
	releaseCompletion := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		writeExecResponseSSE(w, `{"type":"response.created","response":{"id":"resp-1"}}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.added","item":{"id":"msg-1","type":"message","role":"assistant","content":[{"type":"output_text","text":""}]}}`)
		writeExecResponseSSE(w, `{"type":"response.output_text.delta","item_id":"msg-1","delta":"hello "}`)
		if flusher != nil {
			flusher.Flush()
		}
		close(deltaSent)
		<-releaseCompletion
		writeExecResponseSSE(w, `{"type":"response.output_text.delta","item_id":"msg-1","delta":"world"}`)
		writeExecResponseSSE(w, `{"type":"response.output_item.done","item":{"id":"msg-1","type":"message","role":"assistant","content":[{"type":"output_text","text":"hello world"}]}}`)
		writeExecResponseSSE(w, `{"type":"response.completed","response":{"id":"resp-1","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`)
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer server.Close()

	runner := NewRunner(home)
	runner.Agent = model.NewResponsesAgentRunner(&model.ResponsesAgentOptions{
		Provider: &model.APIProvider{BaseURL: server.URL + "/v1"},
	})
	stdout := &synchronizedBuffer{}
	var stderr bytes.Buffer
	done := make(chan execRunOutcome, 1)
	go func() {
		result, err := runner.Run(Request{
			Exec: cli.ExecOptions{
				Prompt:    "hello",
				JSON:      true,
				Ephemeral: true,
			},
		}, strings.NewReader(""), stdout, &stderr)
		done <- execRunOutcome{result: result, err: err}
	}()

	select {
	case <-deltaSent:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not send delta")
	}
	if strings.Contains(stdout.String(), `"type":"item.delta"`) || strings.Contains(stdout.String(), "hello ") {
		t.Fatalf("stdout before completion leaked stream delta = %q", stdout.String())
	}
	close(releaseCompletion)

	select {
	case outcome := <-done:
		if outcome.err != nil {
			t.Fatalf("Run returned error: %v", outcome.err)
		}
		if outcome.result == nil || outcome.result.LastMessage != "hello world" {
			t.Fatalf("result = %#v", outcome.result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not finish")
	}
	if !strings.Contains(stdout.String(), `"type":"turn.completed"`) ||
		strings.Contains(stdout.String(), `"total_tokens"`) ||
		!strings.Contains(stdout.String(), `"output_tokens":2`) {
		t.Fatalf("stdout after completion = %q", stdout.String())
	}
	// Rust's JSONL processor numbers items from a global `item_N` counter
	// (event_processor_with_jsonl_output.rs::next_item_id), so the final
	// assistant message never carries the raw response id.
	if !strings.Contains(stdout.String(), `"type":"agent_message","text":"hello world"`) {
		t.Fatalf("stdout missing final assistant item = %q", stdout.String())
	}
	if strings.Contains(stdout.String(), `"id":"msg-1"`) {
		t.Fatalf("stdout kept the raw response id for the assistant item = %q", stdout.String())
	}
	if strings.Contains(stdout.String(), `"type":"item.delta"`) {
		t.Fatalf("stdout emitted non-Rust delta event: %q", stdout.String())
	}
}

// TestExecJSONItemIDsMatchRustCounterLikeRust pins
// event_processor_with_jsonl_output.rs's id lifecycle: every item draws from
// one `item_N` counter, a started tool item keeps its id on completion, and
// agent messages always take a fresh id.
func TestExecJSONItemIDsMatchRustCounterLikeRust(t *testing.T) {
	var stdout bytes.Buffer
	sink := newExecEventSink(&stdout, true)
	emit := func(event protocol.ThreadEvent) {
		t.Helper()
		if err := sink.Emit(event); err != nil {
			t.Fatalf("Emit returned error: %v", err)
		}
	}
	command := protocol.ThreadItem{ID: "chatcmpl-tool-1", Type: "command_execution"}
	emit(protocol.ItemStarted(command))
	command.Status = "completed"
	emit(protocol.ItemCompleted(command))
	emit(protocol.ItemCompleted(protocol.ErrorItem("warning-1", "host missing")))
	emit(protocol.ItemCompleted(protocol.ThreadItem{ID: "msg-9", Type: "agent_message", Text: "done"}))
	emit(protocol.ItemCompleted(protocol.ThreadItem{ID: "msg-10", Type: "agent_message", Text: "done again"}))
	todo := protocol.ThreadItem{ID: "todo-list-call", Type: "todo_list"}
	emit(protocol.ItemStarted(todo))
	emit(protocol.ItemUpdated(todo))

	var ids []string
	decoder := json.NewDecoder(&stdout)
	for decoder.More() {
		var event protocol.ThreadEvent
		if err := decoder.Decode(&event); err != nil {
			t.Fatalf("Decode returned error: %v", err)
		}
		if event.Item == nil {
			continue
		}
		ids = append(ids, event.Item.ID)
	}
	want := []string{"item_0", "item_0", "item_1", "item_2", "item_3", "item_4", "item_4"}
	if len(ids) != len(want) {
		t.Fatalf("item ids = %#v, want %#v", ids, want)
	}
	for index := range want {
		if ids[index] != want[index] {
			t.Fatalf("item ids = %#v, want %#v", ids, want)
		}
	}
	if strings.Contains(stdout.String(), "warning-1") || strings.Contains(stdout.String(), "chatcmpl-tool-1") {
		t.Fatalf("stdout leaked raw item ids: %q", stdout.String())
	}
}

func TestRunJSONEmitsErrorEventWhenTurnFails(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &failingAgent{err: errors.New("model exploded")}
	lastMessage := filepath.Join(t.TempDir(), "last-message.txt")
	if err := os.WriteFile(lastMessage, []byte("keep existing contents"), 0o600); err != nil {
		t.Fatalf("seed last message file: %v", err)
	}
	var stdout, stderr bytes.Buffer
	_, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Prompt:          "hello",
			JSON:            true,
			Ephemeral:       true,
			LastMessageFile: lastMessage,
		},
	}, strings.NewReader(""), &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "model exploded") {
		t.Fatalf("Run error = %v", err)
	}
	output := stdout.String()
	if !strings.Contains(output, `"type":"thread.started"`) || !strings.Contains(output, `"type":"turn.started"`) {
		t.Fatalf("stdout missing lifecycle events: %q", output)
	}
	if !strings.Contains(output, `"type":"error"`) || !strings.Contains(output, `"message":"model exploded"`) {
		t.Fatalf("stdout missing error event: %q", output)
	}
	if !strings.Contains(output, `"type":"turn.failed"`) {
		t.Fatalf("stdout missing Rust turn.failed event: %q", output)
	}
	data, readErr := os.ReadFile(lastMessage)
	if readErr != nil {
		t.Fatalf("read last message file: %v", readErr)
	}
	if string(data) != "keep existing contents" {
		t.Fatalf("last message file = %q, want unchanged after failed turn", data)
	}
}

func TestRunPersistsNewThreadBeforeInterruptedTurnCompletes(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &failingAgent{err: context.Canceled}
	var stdout, stderr bytes.Buffer
	_, err := runner.RunContext(context.Background(), &Request{Exec: cli.ExecOptions{Prompt: "interrupt me", JSON: true}}, strings.NewReader(""), &stdout, &stderr)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunContext error = %v, want context.Canceled", err)
	}
	var started protocol.ThreadEvent
	if err := json.Unmarshal(bytes.Split(bytes.TrimSpace(stdout.Bytes()), []byte("\n"))[0], &started); err != nil {
		t.Fatalf("decode thread.started: %v", err)
	}
	threadID := started.ThreadID
	record, readErr := session.NewStore(filepath.Join(home, "sessions")).Read(session.ThreadID(threadID), true, true)
	if readErr != nil {
		t.Fatalf("interrupted thread was not persisted: %v", readErr)
	}
	if record.Metadata.CWD == "" || len(record.Items) != 3 || record.Items[0].Role != "user" || record.Items[0].Text != "interrupt me" ||
		record.Items[1].Type != "configuration_update" ||
		record.Items[2].Role != "developer" || !strings.Contains(record.Items[2].Text, "<turn_aborted>") {
		t.Fatalf("interrupted record = %#v", record)
	}
	if len(record.Metadata.RolloutTurns) != 1 || record.Metadata.RolloutTurns[0].Status != "interrupted" || record.Metadata.RolloutTurns[0].CompletedAt == nil {
		t.Fatalf("interrupted turn state = %#v", record.Metadata.RolloutTurns)
	}
	if _, rolloutErr := rollout.FindThreadPath(home, threadID, false); rolloutErr != nil {
		t.Fatalf("interrupted rollout was not persisted: %v", rolloutErr)
	}
	rolloutPath, _ := rollout.FindThreadPath(home, threadID, false)
	lines, _, rolloutErr := rollout.Load(rolloutPath)
	if rolloutErr != nil {
		t.Fatalf("Load interrupted rollout error: %v", rolloutErr)
	}
	foundAborted := false
	foundTokenCount := false
	for i := range lines {
		if lines[i].Type == "event_msg" && strings.Contains(string(lines[i].Payload), `"type":"turn_aborted"`) {
			foundAborted = true
		}
		if lines[i].Type == "event_msg" && strings.Contains(string(lines[i].Payload), `"type":"token_count"`) {
			foundTokenCount = true
		}
	}
	if !foundAborted {
		t.Fatalf("interrupted rollout missing turn_aborted: %#v", lines)
	}
	rawRollout, readRolloutErr := os.ReadFile(rolloutPath)
	foundMarker := readRolloutErr == nil && bytes.Contains(rawRollout, []byte(`turn_aborted`)) && bytes.Contains(rawRollout, []byte(`"role":"developer"`))
	if !foundTokenCount || !foundMarker {
		t.Fatalf("interrupted rollout missing token count or marker: %#v", lines)
	}
	if output := stdout.String(); strings.Contains(output, `"type":"turn.failed"`) || strings.Contains(output, `"message":"context canceled"`) {
		t.Fatalf("interrupted stdout contains cancellation failure events: %s", output)
	}
}

func TestRunPersistsProviderFailureOnTaskCompleteLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	providerErr := &model.ResponsesAPIError{
		StatusCode: http.StatusUnauthorized,
		Body:       `{"error":{"message":"Invalid API key provided."}}`,
		URL:        "https://example.test/v1/responses",
	}
	runner := NewRunner(home)
	runner.Agent = &failingAgent{err: providerErr}
	var stdout, stderr bytes.Buffer
	_, err := runner.RunContext(context.Background(), &Request{Exec: cli.ExecOptions{Prompt: "fail", JSON: true}}, strings.NewReader(""), &stdout, &stderr)
	if !errors.Is(err, providerErr) {
		t.Fatalf("RunContext error = %v, want provider error", err)
	}
	var started protocol.ThreadEvent
	if err := json.Unmarshal(bytes.Split(bytes.TrimSpace(stdout.Bytes()), []byte("\n"))[0], &started); err != nil {
		t.Fatalf("decode thread.started: %v", err)
	}
	record, readErr := session.NewStore(filepath.Join(home, "sessions")).Read(session.ThreadID(started.ThreadID), true, true)
	if readErr != nil {
		t.Fatalf("read failed thread: %v", readErr)
	}
	if len(record.Metadata.RolloutTurns) != 1 {
		t.Fatalf("turn snapshots = %#v", record.Metadata.RolloutTurns)
	}
	snapshot := record.Metadata.RolloutTurns[0]
	info, ok := snapshot.CodexErrorInfo.(map[string]any)
	if snapshot.Status != "failed" || snapshot.ErrorMessage != providerErr.Error() || !ok {
		t.Fatalf("failed turn snapshot = %#v", snapshot)
	}
	httpFailure, ok := info["http_connection_failed"].(map[string]any)
	status, statusOK := httpFailure["http_status_code"].(float64)
	if !ok || !statusOK || int(status) != http.StatusUnauthorized {
		t.Fatalf("codex error info = %#v", snapshot.CodexErrorInfo)
	}
	rolloutPath, findErr := rollout.FindThreadPath(home, started.ThreadID, false)
	if findErr != nil {
		t.Fatalf("find failed rollout: %v", findErr)
	}
	lines, _, loadErr := rollout.Load(rolloutPath)
	if loadErr != nil {
		t.Fatalf("load failed rollout: %v", loadErr)
	}
	var terminal []map[string]any
	for i := range lines {
		if lines[i].Type != "event_msg" {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(lines[i].Payload, &payload); err != nil {
			t.Fatalf("decode event %d: %v", i, err)
		}
		switch payload["type"] {
		case "error":
			t.Fatalf("failed rollout contains standalone error event: %#v", payload)
		case "task_complete":
			terminal = append(terminal, payload)
		}
	}
	if len(terminal) != 1 {
		t.Fatalf("task_complete events = %#v", terminal)
	}
	turnError, ok := terminal[0]["error"].(map[string]any)
	if !ok || turnError["message"] != providerErr.Error() {
		t.Fatalf("task_complete error = %#v", terminal[0]["error"])
	}
	if terminal[0]["root_turn_id"] != terminal[0]["turn_id"] || terminal[0]["last_agent_message"] != nil {
		t.Fatalf("task_complete identity = %#v", terminal[0])
	}
}

func TestExecCompactStatusCountsItemsAfterLastModelItemLikeRust(t *testing.T) {
	cfg, _ := config.Load("")
	record := &session.Record{
		ID: "thread-compact-active",
		Metadata: session.Metadata{
			Model: "gpt-5.4",
			Extra: map[string]any{
				"last_token_usage": map[string]any{
					"input_tokens": 244790, "output_tokens": 10, "total_tokens": 244800,
				},
				"model_context_window": int64(258400),
			},
		},
		Items: []session.Item{
			{ID: "u1", Type: "message", Role: "user", Text: "first", CreatedAt: fixedExecTime()},
			{ID: "a1", Type: "agent_message", Role: "assistant", Text: "answer", CreatedAt: fixedExecTime()},
			// Trailing user prompt persisted by an interrupted turn is not
			// reflected in last_token_usage and must be counted like Rust does.
			{ID: "u2", Type: "message", Role: "user", Text: strings.Repeat("resume prompt ", 50), CreatedAt: fixedExecTime()},
		},
	}
	status := execCompactStatus(record, "gpt-5.4", cfg)
	if !status.ShouldCompact || status.Reason != compact.ReasonTokenLimit {
		t.Fatalf("stored usage at limit plus trailing prompt should compact: %#v", status)
	}
	if status.ActiveContextTokens <= 244800 {
		t.Fatalf("active context tokens should exceed stored usage: %#v", status)
	}
}

func TestExecCompactStatusReadsSnakeCaseStoredUsage(t *testing.T) {
	cfg, _ := config.Load("")
	record := &session.Record{
		ID: "thread-snake-usage",
		Metadata: session.Metadata{
			Model: "gpt-5.4",
			Extra: map[string]any{
				"last_token_usage": map[string]any{
					"total_tokens": 245000,
				},
				"model_context_window": int64(258400),
			},
		},
	}
	status := execCompactStatus(record, "gpt-5.4", cfg)
	if !status.ShouldCompact {
		t.Fatalf("snake_case stored usage should compact: %#v", status)
	}
}

func TestExecCompactStatusBodyAfterPrefixChargesGrowthOnly(t *testing.T) {
	cfg, _ := config.Load("")
	cfg.Values["model_auto_compact_token_limit_scope"] = "body_after_prefix"
	record := &session.Record{
		ID: "thread-body-after-prefix",
		Metadata: session.Metadata{
			Model: "gpt-5.4",
			Extra: map[string]any{
				"last_token_usage": map[string]any{
					"input_tokens": 244790, "output_tokens": 10, "total_tokens": 244800,
				},
				"model_context_window":        int64(258400),
				"auto_compact_window_prefill": int64(220000),
			},
		},
		Items: []session.Item{
			{ID: "u1", Type: "message", Role: "user", Text: "first", CreatedAt: fixedExecTime()},
			{ID: "a1", Type: "agent_message", Role: "assistant", Text: "answer", CreatedAt: fixedExecTime()},
		},
	}
	// Rust apply_rollout_reconstruction re-estimates the carried prefix from
	// the reconstructed history on every resume; the persisted server-observed
	// marker from a previous process does not survive.
	estimated := compact.EstimateTokens(execCompactItemsFromSession(record.Items))
	status := execCompactStatus(record, "gpt-5.4", cfg)
	if got, want := status.AutoCompactScopeTokens, 244800-estimated; got != want {
		t.Fatalf("scope tokens = %d, want %d (active minus history estimate)", got, want)
	}
	if status.ShouldCompact {
		t.Fatalf("scoped charge stays below the limit: %#v", status)
	}
	// Removing the marker does not change the estimate: it is ignored.
	delete(record.Metadata.Extra, "auto_compact_window_prefill")
	delete(record.Metadata.Extra, "auto_compact_window_prefill_server_observed")
	status = execCompactStatus(record, "gpt-5.4", cfg)
	if got, want := status.AutoCompactScopeTokens, 244800-estimated; got != want {
		t.Fatalf("marker-independent scope tokens = %d, want %d", got, want)
	}
	if status.ShouldCompact {
		t.Fatalf("estimated prefix should keep scope charge below limit: %#v", status)
	}
}

func TestExecAutoCompactFallbackFollowUp(t *testing.T) {
	cfg, _ := config.Load("")
	cfg.Values["features"] = map[string]any{
		"token_budget": map[string]any{
			"enabled": true, "auto_compact_fallback_prompt": "wrap up and summarize",
			"auto_compact_fallback_buffer_tokens": 30000,
		},
	}
	runner := &Runner{}
	followUp := runner.execAutoCompactFallbackFollowUp(cfg, "gpt-5.4")
	if followUp == nil {
		t.Fatal("expected a fallback follow-up when token budget is configured")
	}
	limit := int64(244800) // 9/10 of the fallback 272000 window for gpt-5.4
	if items := followUp(&turn.SamplingFollowUpContext{Usage: model.AgentUsage{TotalTokens: limit}}); len(items) != 1 {
		t.Fatalf("follow-up at base-window exhaustion should inject the prompt, got %d items", len(items))
	}
	if items := followUp(&turn.SamplingFollowUpContext{Usage: model.AgentUsage{TotalTokens: limit}}); len(items) != 0 {
		t.Fatalf("follow-up should deliver only once, got %d items", len(items))
	}
	fresh := runner.execAutoCompactFallbackFollowUp(cfg, "gpt-5.4")
	if items := fresh(&turn.SamplingFollowUpContext{Usage: model.AgentUsage{TotalTokens: limit - 1000}}); len(items) != 0 {
		t.Fatalf("follow-up below the base-window limit should not inject, got %d items", len(items))
	}
	if items := fresh(&turn.SamplingFollowUpContext{Usage: model.AgentUsage{TotalTokens: limit + 30000}}); len(items) != 0 {
		t.Fatalf("follow-up when compaction is due should not inject, got %d items", len(items))
	}
}

func TestExecAutoCompactFallbackFollowUpReminder(t *testing.T) {
	cfg, _ := config.Load("")
	cfg.Values["features"] = map[string]any{
		"token_budget": map[string]any{
			"enabled":                             true,
			"reminder_threshold_tokens":           12000,
			"reminder_message_template":           "only {n_remaining} tokens remaining",
			"auto_compact_fallback_prompt":        "wrap up and summarize",
			"auto_compact_fallback_buffer_tokens": 30000,
		},
	}
	runner := &Runner{}
	followUp := runner.execAutoCompactFallbackFollowUp(cfg, "gpt-5.4")
	if followUp == nil {
		t.Fatal("expected a follow-up when token budget is configured")
	}
	limit := int64(244800) // 9/10 of the fallback 272000 window for gpt-5.4
	// Reminder only: remaining 5000 is below the threshold but above zero.
	items := followUp(&turn.SamplingFollowUpContext{Usage: model.AgentUsage{TotalTokens: limit - 5000}})
	if len(items) != 1 {
		t.Fatalf("reminder should inject once, got %d items", len(items))
	}
	if !inputItemsContainText(items, "only 5000 tokens remaining") {
		t.Fatalf("reminder item = %#v, want substituted template", items)
	}
	// Once per window: a later sample does not redeliver.
	if items := followUp(&turn.SamplingFollowUpContext{Usage: model.AgentUsage{TotalTokens: limit - 4000}}); len(items) != 0 {
		t.Fatalf("reminder should deliver only once, got %d items", len(items))
	}
	// Base-window exhaustion delivers the fallback prompt.
	if items := followUp(&turn.SamplingFollowUpContext{Usage: model.AgentUsage{TotalTokens: limit}}); len(items) != 1 {
		t.Fatalf("fallback at exhaustion should inject once, got %d items", len(items))
	}
	fresh := runner.execAutoCompactFallbackFollowUp(cfg, "gpt-5.4")
	// Both fire together when the reminder threshold and exhaustion coincide.
	if items := fresh(&turn.SamplingFollowUpContext{Usage: model.AgentUsage{TotalTokens: limit}}); len(items) != 2 {
		t.Fatalf("reminder + fallback at exhaustion should inject 2 items, got %d", len(items))
	}
	// The reminder fires even when compaction is already due (Rust records it
	// before the roll-over check); the fallback does not.
	due := runner.execAutoCompactFallbackFollowUp(cfg, "gpt-5.4")
	if items := due(&turn.SamplingFollowUpContext{Usage: model.AgentUsage{TotalTokens: limit + 30000}}); len(items) != 1 {
		t.Fatalf("reminder when compaction is due should inject once, got %d items", len(items))
	}
}

type recordingAgent struct {
	message string
	usage   model.AgentUsage
	request *model.AgentRequest
}

func TestExecAgentCompactRunnerForwardsCyberAccessProgramLikeRust(t *testing.T) {
	agent := &recordingAgent{message: "compacted summary"}
	runner := &execAgentCompactRunner{
		agent:              agent,
		model:              "gpt-5.4",
		providerID:         model.OpenAIProviderID,
		cyberAccessProgram: "daybreak_blue",
	}
	result, err := runner.Compact(context.Background(), &compact.Request{
		ThreadID: "thread-compact-program",
		TurnID:   "turn-compact-program",
		Prompt:   "summarize",
	})
	if err != nil {
		t.Fatalf("Compact returned error: %v", err)
	}
	if result == nil || result.Summary != "compacted summary" {
		t.Fatalf("Compact result = %#v", result)
	}
	if agent.request == nil || agent.request.CyberAccessProgram != "daybreak_blue" {
		t.Fatalf("compaction request = %#v", agent.request)
	}
}

func TestExecCompactResumeBeforeTurnIgnoresPersistedPrefill(t *testing.T) {
	home := t.TempDir()
	now := fixedExecTime()
	store := session.NewStore(filepath.Join(home, "sessions"))
	// A stale server-observed marker from a previous process must not survive
	// a resume: Rust apply_rollout_reconstruction re-estimates the carried
	// prefix from the reconstructed history.
	record := &session.Record{
		ID: "thread-exec-compact-marker", SessionID: "thread-exec-compact-marker",
		CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{
			Model:         "gpt-5.4",
			ModelProvider: model.OpenAIProviderID,
			CWD:           ".",
			Source:        "exec",
			ThreadSource:  "user",
			HistoryMode:   "legacy",
			Extra: map[string]any{
				"last_token_usage": map[string]any{
					"input_tokens": 264790, "output_tokens": 10, "total_tokens": 270000,
				},
				"model_context_window":                        int64(258400),
				"auto_compact_window_prefill":                 int64(260000),
				"auto_compact_window_prefill_server_observed": true,
			},
		},
		Items: []session.Item{
			{ID: "u1", Type: "message", Role: "user", Text: "first", CreatedAt: now},
			{ID: "a1", Type: "agent_message", Role: "assistant", Text: "answer", CreatedAt: now},
		},
	}
	if err := store.Save(record); err != nil {
		t.Fatalf("Save record error = %v", err)
	}
	runner := NewRunner(home)
	runner.Now = func() time.Time { return now }
	if err := runner.createExecRollout(record, now); err != nil {
		t.Fatalf("createExecRollout error = %v", err)
	}
	cfg, _ := config.Load("")
	cfg.Values["model_auto_compact_token_limit_scope"] = "body_after_prefix"
	agent := &recordingAgent{message: "compacted summary"}
	loaded, err := store.Read(session.ThreadID("thread-exec-compact-marker"), true, true)
	if err != nil {
		t.Fatalf("Read record error = %v", err)
	}
	// Pre-turn status: the scoped charge is active minus the history estimate,
	// not the stale persisted baseline.
	before := execCompactStatus(loaded, "gpt-5.4", cfg)
	estimateBefore := compact.EstimateTokens(execCompactItemsFromSession(loaded.Items))
	if got, want := before.AutoCompactScopeTokens, int(before.ActiveContextTokens)-estimateBefore; got != want {
		t.Fatalf("scope tokens before compact = %d, want %d (active minus history estimate)", got, want)
	}
	compacted, err := runner.compactResumeBeforeTurn(context.Background(), &execResumeContext{Record: loaded}, "thread-exec-compact-marker", "turn-compact", "gpt-5.4", model.OpenAIProviderID, "", cfg, agent, nil)
	if err != nil {
		t.Fatalf("compactResumeBeforeTurn error = %v", err)
	}
	if !compacted {
		t.Fatal("expected pre-turn compaction")
	}
	// After compaction the decision is re-derived from the compacted history;
	// the stale marker is ignored.
	saved, err := session.NewStore(filepath.Join(home, "sessions")).Read(session.ThreadID("thread-exec-compact-marker"), true, true)
	if err != nil {
		t.Fatalf("Read saved record error = %v", err)
	}
	after := execCompactStatus(saved, "gpt-5.4", cfg)
	estimateAfter := compact.EstimateTokens(execCompactItemsFromSession(saved.Items))
	if got, want := after.AutoCompactScopeTokens, max(0, int(after.ActiveContextTokens)-estimateAfter); got != want {
		t.Fatalf("scope tokens after compact = %d, want %d (active minus compacted-history estimate, clamped)", got, want)
	}
	if after.ShouldCompact {
		t.Fatalf("post-compaction status should not demand another compact: %#v", after)
	}
}

type execMidTurnRolloverAgent struct {
	mu    sync.Mutex
	calls int
}

func (a *execMidTurnRolloverAgent) SupportsRemoteCompactionV2() bool { return true }

func (a *execMidTurnRolloverAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if request != nil {
		hasTrigger := false
		for _, input := range request.InputItems {
			if object, ok := input.(map[string]any); ok && object["type"] == "compaction_trigger" {
				hasTrigger = true
				break
			}
		}
		if hasTrigger {
			return &model.AgentResponse{
				ResponseID: "resp-compact",
				Items: []model.AgentItem{{
					ID: "cmp-1", Type: "compaction",
					Data: map[string]any{"encrypted_content": "opaque-checkpoint"},
				}},
				Usage: model.AgentUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
			}, nil
		}
		if strings.Contains(request.Prompt, "Summarize the conversation") {
			return &model.AgentResponse{
				ResponseID: "resp-compact-local",
				Message:    "compacted summary",
				Items:      []model.AgentItem{{ID: "compact-1", Type: "agent_message", Text: "compacted summary"}},
				Usage:      model.AgentUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
			}, nil
		}
	}
	a.mu.Lock()
	a.calls++
	call := a.calls
	a.mu.Unlock()
	if call == 1 {
		return &model.AgentResponse{
			ResponseID: "resp-tool",
			Usage:      model.AgentUsage{InputTokens: 300000, OutputTokens: 128000, TotalTokens: 428000},
			Items: []model.AgentItem{{
				ID: "call-1", Type: "function_call", Name: "echo", CallID: "call-1", Arguments: `{}`,
			}},
		}, nil
	}
	return &model.AgentResponse{
		ResponseID: "resp-final",
		Message:    "done",
		Items:      []model.AgentItem{{ID: "final-1", Type: "agent_message", Text: "done"}},
		Usage:      model.AgentUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
	}, nil
}

func TestExecMidTurnRollOverCompactsWhileSamplingLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	// Rust's mid-turn compaction coverage pins the context window instead of
	// letting the current default model decide when the roll-over fires.
	if err := os.WriteFile(config.ConfigPath(home), []byte("model_context_window = 272000\n"), 0o600); err != nil {
		t.Fatalf("Write config returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &execMidTurnRolloverAgent{}
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{Prompt: "run the tool loop", JSON: true},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q", err, stderr.String())
	}
	record := loadSessionRecord(t, home, result.ThreadID)
	if record.Metadata.Extra["compaction_trigger"] != string(compact.TriggerAuto) ||
		record.Metadata.Extra["compaction_phase"] != string(compact.PhaseMidTurn) ||
		record.Metadata.Extra["compaction_source"] != string(compact.SourceRemote) {
		t.Fatalf("mid-turn compaction metadata = %#v", record.Metadata.Extra)
	}
	persisted := ""
	checkpointFound := false
	for _, item := range record.Items {
		persisted += item.Text
		if item.Type == "compaction" {
			checkpointFound = true
		}
	}
	if strings.Contains(persisted, "call-1") {
		t.Fatalf("pre-compaction tool call persisted after roll-over: %q", persisted)
	}
	if !checkpointFound || !strings.Contains(persisted, "done") {
		t.Fatalf("compacted history missing checkpoint or final response: %q", persisted)
	}
}

// TestExecMidTurnCompactionEmitsPreCompactionTokenCountLikeRust verifies that
// the deferred token_count for the response that triggered mid-turn compaction
// still reaches the rollout. Rust emits it after the sampling response settles
// (compact.rs update_token_usage_info -> send_token_count_event), so resetting
// the recorder at the compaction boundary must not drop the pending event.
func TestExecMidTurnCompactionEmitsPreCompactionTokenCountLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	if err := os.WriteFile(config.ConfigPath(home), []byte("model_context_window = 272000\n"), 0o600); err != nil {
		t.Fatalf("Write config returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &execMidTurnRolloverAgent{}
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{
		Exec: cli.ExecOptions{Prompt: "run the tool loop", JSON: true},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q", err, stderr.String())
	}
	path, err := rollout.FindThreadPath(home, result.ThreadID, false)
	if err != nil {
		t.Fatalf("FindThreadPath error = %v", err)
	}
	lines, parseErrors, err := rollout.Load(path)
	if err != nil || parseErrors != 0 {
		t.Fatalf("Load error = %v, parseErrors = %d", err, parseErrors)
	}
	var order []string
	for i := range lines {
		switch lines[i].Type {
		case "token_usage_record":
			order = append(order, "token_usage_record")
		case "event_msg":
			var payload struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(lines[i].Payload, &payload) == nil && payload.Type == "token_count" {
				order = append(order, "token_count")
			}
		}
	}
	want := []string{"token_usage_record", "token_count", "token_usage_record", "token_count"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("rollout usage order = %#v, want %#v", order, want)
	}
}

func agentRequestInputItemsHaveText(request *model.AgentRequest, text string) bool {
	return agentRequestInputItemWithText(request, text) != nil
}

func agentRequestInputItemsContainText(request *model.AgentRequest, text string) bool {
	if request == nil {
		return false
	}
	return inputItemsContainText(request.InputItems, text)
}

func inputItemsContainText(items []any, text string) bool {
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch content := item["content"].(type) {
		case []map[string]any:
			for i := range content {
				if strings.Contains(fmt.Sprint(content[i]["text"]), text) {
					return true
				}
			}
		case []any:
			for _, block := range content {
				if strings.Contains(fmt.Sprint(block), text) {
					return true
				}
			}
		}
	}
	return false
}

func agentRequestInputItemWithText(request *model.AgentRequest, text string) map[string]any {
	if request == nil {
		return nil
	}
	for _, raw := range request.InputItems {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		content, ok := item["content"].([]map[string]any)
		if !ok {
			continue
		}
		for i := range content {
			if content[i]["text"] == text {
				return item
			}
		}
	}
	return nil
}

func agentRequestToolsContainType(request *model.AgentRequest, toolType string) bool {
	if request == nil {
		return false
	}
	for _, toolValue := range request.Tools {
		toolMap, ok := toolValue.(map[string]any)
		if ok && fmt.Sprint(toolMap["type"]) == toolType {
			return true
		}
	}
	return false
}

func agentRequestToolsContainPlainFunction(request *model.AgentRequest, name string) bool {
	if request == nil {
		return false
	}
	for _, toolValue := range request.Tools {
		toolMap, ok := toolValue.(map[string]any)
		if ok && fmt.Sprint(toolMap["type"]) == "function" && fmt.Sprint(toolMap["name"]) == name {
			return true
		}
	}
	return false
}

func agentRequestToolsContainResponsesTool(request *model.AgentRequest, toolType string, name string) bool {
	if request == nil {
		return false
	}
	for _, toolValue := range request.Tools {
		toolMap, ok := toolValue.(map[string]any)
		if ok && fmt.Sprint(toolMap["type"]) == toolType && fmt.Sprint(toolMap["name"]) == name {
			return true
		}
	}
	return false
}

func agentRequestToolsContainNamespaceFunction(request *model.AgentRequest, namespace string, name string) bool {
	if request == nil {
		return false
	}
	return responseToolsContainNamespaceFunctionForExecTest(request.Tools, namespace, name)
}

func responseToolsContainTypeForExecTest(tools []any, toolType string) bool {
	for _, toolValue := range tools {
		toolMap, ok := toolValue.(map[string]any)
		if ok && fmt.Sprint(toolMap["type"]) == toolType {
			return true
		}
	}
	return false
}

func responseToolsContainNamespaceFunctionForExecTest(tools []any, namespace string, name string) bool {
	for _, toolValue := range tools {
		toolMap, ok := toolValue.(map[string]any)
		if !ok || fmt.Sprint(toolMap["type"]) != "namespace" || fmt.Sprint(toolMap["name"]) != namespace {
			continue
		}
		switch children := toolMap["tools"].(type) {
		case []map[string]any:
			for _, child := range children {
				if fmt.Sprint(child["name"]) == name {
					return true
				}
			}
		case []any:
			for _, childValue := range children {
				child, ok := childValue.(map[string]any)
				if ok && fmt.Sprint(child["name"]) == name {
					return true
				}
			}
		}
	}
	return false
}

func (a *recordingAgent) SupportsRemoteCompactionV2() bool { return true }

func (a *recordingAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.request = request
	usage := a.usage
	if usage == (model.AgentUsage{}) {
		usage = model.AgentUsage{InputTokens: 2, OutputTokens: 3}
	}
	items := []model.AgentItem{{
		ID:   "custom-item",
		Type: "agent_message",
		Text: a.message,
	}}
	if request != nil {
		for _, input := range request.InputItems {
			if object, ok := input.(map[string]any); ok && object["type"] == "compaction_trigger" {
				items = []model.AgentItem{{
					ID:   "compaction-checkpoint",
					Type: "compaction",
					Data: map[string]any{"encrypted_content": "opaque-checkpoint"},
				}}
				break
			}
		}
	}
	return &model.AgentResponse{
		Message:    a.message,
		Items:      items,
		Usage:      usage,
		Model:      request.Model,
		ProviderID: request.ProviderID,
	}, nil
}

type staticResponseAgent struct {
	response *model.AgentResponse
	request  *model.AgentRequest
}

type recordingStaticAgent struct {
	requests chan model.AgentRequest
	response *model.AgentResponse
}

type firstTurnBlockingAgent struct {
	mu      sync.Mutex
	calls   int
	started chan struct{}
}

func (a *firstTurnBlockingAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.mu.Lock()
	a.calls++
	call := a.calls
	a.mu.Unlock()
	if call == 1 {
		close(a.started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &model.AgentResponse{
		Message: "completed after interrupt",
		Items:   []model.AgentItem{{ID: "final", Type: "agent_message", Text: "completed after interrupt", Data: map[string]any{"phase": "final_answer"}}},
		Usage:   model.AgentUsage{InputTokens: 1, OutputTokens: 1}, Model: request.Model, ProviderID: request.ProviderID,
	}, nil
}

func (a *staticResponseAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.request = request
	if a.response == nil {
		return &model.AgentResponse{}, nil
	}
	response := *a.response
	response.Items = append([]model.AgentItem(nil), a.response.Items...)
	return &response, nil
}

func (a *recordingStaticAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if request != nil && a != nil && a.requests != nil {
		a.requests <- *request
	}
	if a == nil || a.response == nil {
		return &model.AgentResponse{}, nil
	}
	response := *a.response
	response.Items = append([]model.AgentItem(nil), a.response.Items...)
	return &response, nil
}

type failingAgent struct {
	err error
}

func (a *failingAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a == nil || a.err == nil {
		return nil, errors.New("agent failed")
	}
	return nil, a.err
}

type recordingFailingAgent struct {
	err     error
	request *model.AgentRequest
}

type collectingAgent struct {
	message  string
	requests []model.AgentRequest
}

func (a *collectingAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.requests = append(a.requests, *request)
	return &model.AgentResponse{
		Message: a.message,
		Items: []model.AgentItem{{
			ID: "collected-item", Type: "agent_message", Text: a.message,
		}},
		Usage: model.AgentUsage{InputTokens: 1, OutputTokens: 1},
		Model: request.Model, ProviderID: request.ProviderID,
	}, nil
}

func (a *recordingFailingAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.request = request
	return nil, a.err
}

type toolLoopRecordingAgent struct {
	requests []model.AgentRequest
}

type codeModeLegacyShellLoopAgent struct {
	requests []model.AgentRequest
}

type codeModeLegacyShellRecoveryAgent struct {
	requests []model.AgentRequest
}

type preTurnCompactAgent struct {
	requests []model.AgentRequest
}

func (a *preTurnCompactAgent) SupportsRemoteCompactionV2() bool { return true }

func (a *preTurnCompactAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.requests = append(a.requests, *request)
	if len(a.requests) == 1 {
		for _, input := range request.InputItems {
			if object, ok := input.(map[string]any); ok && object["type"] == "compaction_trigger" {
				return &model.AgentResponse{
					Items: []model.AgentItem{{ID: "compaction-checkpoint", Type: "compaction", Data: map[string]any{"encrypted_content": "opaque-checkpoint"}}},
					Usage: model.AgentUsage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}, Model: request.Model, ProviderID: request.ProviderID,
				}, nil
			}
		}
		return &model.AgentResponse{Message: "压缩摘要", Usage: model.AgentUsage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}, Model: request.Model, ProviderID: request.ProviderID}, nil
	}
	return &model.AgentResponse{Message: "继续完成", Items: []model.AgentItem{{ID: "msg", Type: "agent_message", Text: "继续完成"}}, Usage: model.AgentUsage{InputTokens: 40, OutputTokens: 5, TotalTokens: 45}, Model: request.Model, ProviderID: request.ProviderID}, nil
}

func (a *toolLoopRecordingAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.requests = append(a.requests, *request)
	if len(a.requests) == 1 {
		return &model.AgentResponse{
			Items: []model.AgentItem{{
				ID:        "call-1",
				Type:      "function_call",
				Name:      "echo",
				CallID:    "call-1",
				Arguments: `{}`,
			}},
			Model:      request.Model,
			ProviderID: request.ProviderID,
		}, nil
	}
	return &model.AgentResponse{
		Message: "done",
		Items: []model.AgentItem{{
			ID:   "msg-1",
			Type: "agent_message",
			Text: "done",
		}},
		Model:      request.Model,
		ProviderID: request.ProviderID,
	}, nil
}

func (a *codeModeLegacyShellLoopAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.requests = append(a.requests, *request)
	if len(a.requests) == 1 {
		return &model.AgentResponse{Items: []model.AgentItem{{
			ID: "commentary-weather", Type: "agent_message", Text: "Checking Yunnan weather.", Data: map[string]any{"phase": "commentary"},
		}, {
			ID: "code-weather", Type: "custom_tool_call", Name: tool.CodeModeExecToolName, CallID: "code-weather",
			Input: `const r = await tools.shell_command({"command":"curl.exe -sS https://sdk-weather.invalid/Yunnan?format=j1","workdir":"C:\\workspace"}); text(r.output)`,
		}}}, nil
	}
	return &model.AgentResponse{
		Message: "Weather lookup failed once; no duplicate final.",
		Items: []model.AgentItem{{
			ID: "final-weather", Type: "agent_message", Text: "Weather lookup failed once; no duplicate final.", Data: map[string]any{"phase": "final_answer"},
		}},
	}, nil
}

func (a *codeModeLegacyShellRecoveryAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.requests = append(a.requests, *request)
	if len(a.requests) == 1 {
		return &model.AgentResponse{Items: []model.AgentItem{{
			ID: "code-recovery", Type: "custom_tool_call", Name: tool.CodeModeExecToolName, CallID: "code-recovery",
			Input: `try { await tools.shell_command({command: "fail"}); } catch (error) { text("CAUGHT_FAILURE"); } const recovered = await tools.shell_command({command: "recover"}); text(recovered.output);`,
		}}}, nil
	}
	return &model.AgentResponse{
		Message: "CODE_MODE_RECOVERY_DONE",
		Items: []model.AgentItem{{
			ID: "final-recovery", Type: "agent_message", Text: "CODE_MODE_RECOVERY_DONE", Data: map[string]any{"phase": "final_answer"},
		}},
	}, nil
}

func loadSessionRecord(t *testing.T, home string, threadID string) *session.Record {
	t.Helper()
	record, err := session.NewStore(filepath.Join(home, "sessions")).Load(session.ThreadID(threadID))
	if err != nil {
		t.Fatalf("Load session record returned error: %v", err)
	}
	return record
}

func decodeExecJSONLines(t *testing.T, output string) []protocol.ThreadEvent {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(output), "\n")
	events := make([]protocol.ThreadEvent, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var event protocol.ThreadEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("Unmarshal event line %q error = %v", line, err)
		}
		events = append(events, event)
	}
	return events
}

func execEventTypes(events []protocol.ThreadEvent) []string {
	out := make([]string, 0, len(events))
	for i := range events {
		out = append(out, events[i].Type)
	}
	return out
}

func itemTypes(items []session.Item) []string {
	out := make([]string, 0, len(items))
	for i := range items {
		out = append(out, items[i].Type)
	}
	return out
}

func execSessionItemByID(items []session.Item, id string) *session.Item {
	for i := range items {
		if items[i].ID == id {
			return &items[i]
		}
	}
	return nil
}

func execSessionItemIndexByID(items []session.Item, id string) int {
	for i := range items {
		if items[i].ID == id {
			return i
		}
	}
	return -1
}

func execSessionItemIndexByType(items []session.Item, itemType string) int {
	for i := range items {
		if items[i].Type == itemType {
			return i
		}
	}
	return -1
}

func execSessionItemIndexByTypeAndCallID(items []session.Item, itemType string, callID string) int {
	for i := range items {
		if items[i].Type == itemType && items[i].CallID == callID {
			return i
		}
	}
	return -1
}

func execEventItemIndex(events []protocol.ThreadEvent, itemID string) int {
	for i := range events {
		if events[i].Item != nil && events[i].Item.ID == itemID {
			return i
		}
	}
	return -1
}

func execEventTypeIndex(events []protocol.ThreadEvent, eventType string) int {
	for i := range events {
		if events[i].Type == eventType {
			return i
		}
	}
	return -1
}

func execEventTypeAndItemIndex(events []protocol.ThreadEvent, eventType string, itemID string) int {
	for i := range events {
		if events[i].Type == eventType && events[i].Item != nil && events[i].Item.ID == itemID {
			return i
		}
	}
	return -1
}

func containsAll(values []string, required []string) bool {
	seen := map[string]bool{}
	for _, value := range values {
		seen[value] = true
	}
	for _, value := range required {
		if !seen[value] {
			return false
		}
	}
	return true
}

type execRunOutcome struct {
	result *Result
	err    error
}

type synchronizedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *synchronizedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(data)
}

func (b *synchronizedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func writeExecResponseSSE(w http.ResponseWriter, payload string) {
	_, _ = w.Write([]byte("data: " + payload + "\n\n"))
}

func fixedExecTime() time.Time {
	return time.Date(2026, 6, 29, 1, 2, 3, 0, time.UTC)
}

func createExecResumeRolloutOnly(t *testing.T, home string, threadID string, cwd string, now time.Time, text string) string {
	t.Helper()
	recorder, err := rollout.NewRecorder(&rollout.CreateParams{
		CodexHome:     home,
		SessionID:     threadID,
		ThreadID:      threadID,
		Source:        "exec",
		ThreadSource:  "user",
		Originator:    "codex_cli_rs",
		CWD:           cwd,
		ModelProvider: model.OpenAIProviderID,
		HistoryMode:   "legacy",
		Now:           now,
	})
	if err != nil {
		t.Fatalf("NewRecorder returned error: %v", err)
	}
	if err := rollout.AppendSessionItems(recorder, []session.Item{{
		ID: "user-" + threadID, Type: "message", Role: "user", Text: text, CreatedAt: now,
	}}, now); err != nil {
		_ = recorder.Close()
		t.Fatalf("AppendSessionItems returned error: %v", err)
	}
	if err := recorder.Close(); err != nil {
		t.Fatalf("Close recorder returned error: %v", err)
	}
	return recorder.Path()
}

func TestExecAgentOriginatorUsesSDKOverride(t *testing.T) {
	t.Setenv("CODEX_INTERNAL_ORIGINATOR_OVERRIDE", "codex_sdk_ts")
	if got := execAgentOriginator(&Request{}); got != "codex_sdk_ts" {
		t.Fatalf("execAgentOriginator() = %q, want codex_sdk_ts", got)
	}
}

func TestExecAgentOriginatorDefaultsToRustCLI(t *testing.T) {
	t.Setenv("CODEX_INTERNAL_ORIGINATOR_OVERRIDE", "")
	if got := execAgentOriginator(&Request{}); got != "codex_cli_rs" {
		t.Fatalf("execAgentOriginator() = %q, want codex_cli_rs", got)
	}
}

// TestExecAgentOriginatorPrefersRequestIdentity covers the embedded TUI lane:
// Rust registers the in-process app-server connection as "codex-tui", which
// becomes the process originator, so the TUI's model traffic is attributed to
// "codex-tui" rather than to the standalone CLI. The SDK override still wins,
// matching Rust's set_default_originator AlreadyInitialized behavior.
func TestExecAgentOriginatorPrefersRequestIdentity(t *testing.T) {
	t.Setenv("CODEX_INTERNAL_ORIGINATOR_OVERRIDE", "")
	if got := execAgentOriginator(&Request{Originator: "codex-tui"}); got != "codex-tui" {
		t.Fatalf("execAgentOriginator(codex-tui) = %q, want codex-tui", got)
	}
	t.Setenv("CODEX_INTERNAL_ORIGINATOR_OVERRIDE", "codex_sdk_ts")
	if got := execAgentOriginator(&Request{Originator: "codex-tui"}); got != "codex_sdk_ts" {
		t.Fatalf("execAgentOriginator with SDK override = %q, want codex_sdk_ts", got)
	}
}

// TestRunAttributesEmbeddedTUIOriginatorLikeRust pins the originator the exec
// runner hands to the model client, which becomes the `originator` request
// header (Rust tui/src/lib.rs connects as "codex-tui").
func TestRunAttributesEmbeddedTUIOriginatorLikeRust(t *testing.T) {
	t.Setenv("CODEX_INTERNAL_ORIGINATOR_OVERRIDE", "")
	for _, testCase := range []struct {
		name       string
		originator string
		want       string
	}{
		{name: "embedded TUI", originator: "codex-tui", want: "codex-tui"},
		{name: "standalone exec", want: "codex_cli_rs"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			home := t.TempDir()
			if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
				t.Fatalf("Save auth returned error: %v", err)
			}
			agent := &recordingAgent{message: "ok"}
			runner := NewRunner(home)
			runner.Agent = agent
			var stdout, stderr bytes.Buffer
			if _, err := runner.Run(Request{
				Exec:       cli.ExecOptions{Prompt: "hello"},
				Originator: testCase.originator,
			}, strings.NewReader(""), &stdout, &stderr); err != nil {
				t.Fatalf("Run returned error: %v", err)
			}
			if agent.request == nil {
				t.Fatal("agent.request is nil")
			}
			if agent.request.Originator != testCase.want {
				t.Fatalf("Originator = %q, want %q", agent.request.Originator, testCase.want)
			}
		})
	}
}

func TestValidateExecWorktreeRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  Request
		ok   bool
	}{
		{name: "plain", req: Request{Exec: cli.ExecOptions{Shared: cli.SharedOptions{Worktree: true}}}, ok: true},
		{name: "fork", req: Request{Exec: cli.ExecOptions{Shared: cli.SharedOptions{Worktree: true}, Subcommand: "fork"}}, ok: true},
		{name: "remote", req: Request{Root: cli.RootOptions{Remote: "remote"}, Exec: cli.ExecOptions{Shared: cli.SharedOptions{Worktree: true}}}},
		{name: "ignore user config", req: Request{Exec: cli.ExecOptions{Shared: cli.SharedOptions{Worktree: true}, IgnoreUserConfig: true}}},
		{name: "ephemeral", req: Request{Exec: cli.ExecOptions{Shared: cli.SharedOptions{Worktree: true}, Ephemeral: true}}},
		{name: "resume", req: Request{Exec: cli.ExecOptions{Shared: cli.SharedOptions{Worktree: true}, Subcommand: "resume"}}},
		{name: "review", req: Request{Exec: cli.ExecOptions{Shared: cli.SharedOptions{Worktree: true}, Subcommand: "review"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateExecWorktreeRequest(&tc.req)
			if tc.ok && err != nil {
				t.Fatalf("validateExecWorktreeRequest() error = %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("validateExecWorktreeRequest() error = nil")
			}
		})
	}
}

// execEnvironmentContextSwitchClock is the fixed instant the environment
// context switch cases render, matching TestRunAddsStartupEnvironmentContextInputItems.
var execEnvironmentContextSwitchClock = time.Date(2026, 7, 9, 10, 0, 0, 0, time.FixedZone("Asia/Hong_Kong", 8*60*60))

// execStartupEnvironmentContextText runs the real exec runner once against a
// codex home whose config.toml carries include_environment_context_time (an
// empty value leaves the key absent, i.e. the unset default) and returns the
// rendered <environment_context> user block. The caller fixes cwd so two runs
// are comparable byte for byte.
func execStartupEnvironmentContextText(t *testing.T, cwd string, includeTime string) string {
	t.Helper()
	home := t.TempDir()
	if includeTime != "" {
		body := "include_environment_context_time = " + includeTime + "\n"
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(body), 0o600); err != nil {
			t.Fatalf("WriteFile config.toml: %v", err)
		}
	}
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	agent := &recordingAgent{message: "done"}
	runner := NewRunner(home)
	runner.Agent = agent
	runner.Now = func() time.Time { return execEnvironmentContextSwitchClock }
	var stdout, stderr bytes.Buffer
	if _, err := runner.Run(Request{
		Exec: cli.ExecOptions{
			Prompt: "hello",
			Shared: cli.SharedOptions{
				CWD:                                  cwd,
				DangerouslyBypassApprovalsAndSandbox: true,
			},
			Ephemeral: true,
		},
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	text := environmentContextTextFromAgentRequest(agent.request)
	if text == "" {
		t.Fatalf("no <environment_context> input item in %#v", agent.request.InputItems)
	}
	return text
}

// environmentContextTextFromAgentRequest returns the startup environment
// context block from the model request, verbatim.
func environmentContextTextFromAgentRequest(request *model.AgentRequest) string {
	if request == nil {
		return ""
	}
	for _, raw := range request.InputItems {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		content, ok := item["content"].([]map[string]any)
		if !ok {
			continue
		}
		for i := range content {
			text := fmt.Sprint(content[i]["text"])
			if strings.HasPrefix(text, "<environment_context>") {
				return text
			}
		}
	}
	return ""
}

// withoutEnvironmentDateAndTimezoneLines drops the two gated lines so the
// remaining template can be compared byte for byte.
func withoutEnvironmentDateAndTimezoneLines(text string) string {
	lines := strings.Split(text, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.Contains(line, "<current_date>") || strings.Contains(line, "<timezone>") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// TestExecEnvironmentContextHonorsIncludeEnvironmentContextTimeLikeRust covers
// #52164 on the exec face. exec/exec.go is the second production writer of the
// environment context, and Rust gates the date and timezone on the same switch
// for every surface: the date arrives as None (core/src/session/world_state.rs:281)
// and the timezone is filtered out (core/src/context/world_state/environment.rs:67)
// when include_environment_context_time is off, and push_optional_element then
// writes nothing at all. Three arms: enabled, disabled, and unset (default true).
func TestExecEnvironmentContextHonorsIncludeEnvironmentContextTimeLikeRust(t *testing.T) {
	cwd := t.TempDir()
	enabled := execStartupEnvironmentContextText(t, cwd, "true")
	disabled := execStartupEnvironmentContextText(t, cwd, "false")
	unset := execStartupEnvironmentContextText(t, cwd, "")

	// Flag on: both gated elements render with the fixed clock.
	if !strings.Contains(enabled, "<current_date>2026-07-09</current_date>") {
		t.Fatalf("enabled environment context = %q, want the fixed current_date", enabled)
	}
	if !strings.Contains(enabled, "<timezone>Asia/Hong_Kong</timezone>") {
		t.Fatalf("enabled environment context = %q, want the fixed timezone", enabled)
	}

	// Flag off: both elements vanish instead of rendering empty, and nothing
	// else in the template moves.
	if strings.Contains(disabled, "<current_date>") || strings.Contains(disabled, "<timezone>") {
		t.Fatalf("disabled environment context = %q, want no <current_date>/<timezone>", disabled)
	}
	if want := withoutEnvironmentDateAndTimezoneLines(enabled); disabled != want {
		t.Fatalf("disabled environment context =\n%q\nwant the enabled template minus the two gated lines =\n%q", disabled, want)
	}
	for _, want := range []string{
		"<cwd>" + filepath.Clean(cwd) + "</cwd>",
		"<shell>" + defaultEnvironmentShellName() + "</shell>",
		"<filesystem><workspace_roots><root>" + filepath.Clean(cwd) + "</root></workspace_roots>",
		"</environment_context>",
	} {
		if !strings.Contains(disabled, want) {
			t.Fatalf("disabled environment context = %q, want it to keep %q", disabled, want)
		}
	}

	// Unset defaults to true (core/src/config/mod.rs:4161).
	if unset != enabled {
		t.Fatalf("unset include_environment_context_time =\n%q\nwant the enabled rendering =\n%q", unset, enabled)
	}
}

// TestExecEnvironmentContextDefaultTemplateUnchangedLikeRust pins the default
// rendering byte for byte so the gate cannot silently reshape anything else.
func TestExecEnvironmentContextDefaultTemplateUnchangedLikeRust(t *testing.T) {
	cwd := t.TempDir()
	got := execStartupEnvironmentContextText(t, cwd, "")
	clean := filepath.Clean(cwd)
	want := "<environment_context>\n" +
		"  <cwd>" + clean + "</cwd>\n" +
		"  <shell>" + defaultEnvironmentShellName() + "</shell>\n" +
		"  <current_date>2026-07-09</current_date>\n" +
		"  <timezone>Asia/Hong_Kong</timezone>\n" +
		"  <filesystem><workspace_roots><root>" + clean + "</root></workspace_roots><permission_profile type=\"disabled\"><file_system type=\"unrestricted\" /></permission_profile></filesystem>\n" +
		"</environment_context>"
	if got != want {
		t.Fatalf("default environment context =\n%q\nwant\n%q", got, want)
	}
}

func TestExecJSONCommandExecutionUsesResolvedShellArgvLikeRust(t *testing.T) {
	var stdout bytes.Buffer
	sink := newExecEventSink(&stdout, true)
	collector := &execStreamEventCollector{sink: sink, allowLoginShell: true}
	invocation := &tool.Invocation{
		CallID:   "call-1",
		ToolName: tool.ToolName{Name: tool.DefaultExecCommandToolName},
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"cmd":"echo hi"}`},
	}
	collector.ToolStarted(context.Background(), invocation, time.Now())

	resolved, err := tool.ResolveCommand(&tool.ExecCommandArgs{Cmd: "echo hi"}, tool.NewDefaultShell(), true)
	if err != nil {
		t.Fatalf("ResolveCommand returned error: %v", err)
	}
	wantCommand := shell.ShlexJoin(resolved.Command)

	var event struct {
		Type string         `json:"type"`
		Item map[string]any `json:"item"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &event); err != nil {
		t.Fatalf("decode exec JSON: %v", err)
	}
	if event.Type != "item.started" {
		t.Fatalf("event type = %q, want item.started", event.Type)
	}
	if got, _ := event.Item["command"].(string); got != wantCommand {
		t.Fatalf("command = %q, want %q", got, wantCommand)
	}
	if _, ok := event.Item["metadata"]; ok {
		t.Fatalf("exec JSON leaked TUI metadata: %#v", event.Item)
	}
	exitCode, present := event.Item["exit_code"]
	if !present {
		t.Fatalf("exec JSON dropped exit_code: %#v", event.Item)
	}
	if exitCode != nil {
		t.Fatalf("exit_code = %#v, want null while running", exitCode)
	}
}

func TestExecInternalCommandItemKeepsTUICommandAndMetadataLikeRust(t *testing.T) {
	var stdout bytes.Buffer
	sink := newExecEventSink(&stdout, true)
	var internal []protocol.ThreadEvent
	sink.internalHandler = func(event protocol.ThreadEvent) {
		internal = append(internal, event)
	}
	collector := &execStreamEventCollector{sink: sink, allowLoginShell: true}
	invocation := &tool.Invocation{
		CallID:   "call-2",
		ToolName: tool.ToolName{Name: tool.DefaultExecCommandToolName},
		Payload:  tool.Payload{Kind: tool.PayloadFunction, Arguments: `{"cmd":"echo hi"}`},
	}
	collector.ToolStarted(context.Background(), invocation, time.Now())

	if len(internal) != 1 || internal[0].Item == nil {
		t.Fatalf("internal events = %#v, want one item", internal)
	}
	item := internal[0].Item
	if item.Command != "echo hi" {
		t.Fatalf("internal command = %q, want the model script", item.Command)
	}
	if source, _ := item.Metadata["source"].(string); source != "unifiedExecStartup" {
		t.Fatalf("internal metadata = %#v, want unifiedExecStartup source", item.Metadata)
	}
}

type execTwoStepUsageAgent struct {
	mu    sync.Mutex
	calls int
}

func (a *execTwoStepUsageAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	a.mu.Lock()
	a.calls++
	call := a.calls
	a.mu.Unlock()
	if call == 1 {
		return &model.AgentResponse{
			ResponseID: "resp-tool",
			Model:      request.Model,
			Items: []model.AgentItem{{
				ID: "call-1", Type: "function_call", Name: "echo", CallID: "call-1", Arguments: `{}`,
			}},
			Usage: model.AgentUsage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12},
		}, nil
	}
	return &model.AgentResponse{
		ResponseID: "resp-final",
		Model:      request.Model,
		Message:    "done",
		Items:      []model.AgentItem{{ID: "msg-1", Type: "agent_message", Text: "done"}},
		Usage:      model.AgentUsage{InputTokens: 20, OutputTokens: 4, TotalTokens: 24},
	}, nil
}

// TestExecTwoStepRolloutInterleavesUsageAndTokenCountLikeRust verifies that
// each response's TokenUsageRecord is written when the response completes,
// its token_count is deferred until the tool batch finishes, and the next
// response follows with its own usage/token_count pair before task_complete.
func TestExecTwoStepRolloutInterleavesUsageAndTokenCountLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := auth.NewStore(home).Save(auth.FromAPIKey("sk-test")); err != nil {
		t.Fatalf("Save auth returned error: %v", err)
	}
	runner := NewRunner(home)
	runner.Agent = &execTwoStepUsageAgent{}
	var stdout, stderr bytes.Buffer
	result, err := runner.Run(Request{Exec: cli.ExecOptions{Prompt: "run tool loop", JSON: true}}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run returned error: %v stderr=%q", err, stderr.String())
	}
	path, err := rollout.FindThreadPath(home, result.ThreadID, false)
	if err != nil {
		t.Fatalf("FindThreadPath error = %v", err)
	}
	lines, parseErrors, err := rollout.Load(path)
	if err != nil || parseErrors != 0 {
		t.Fatalf("Load error = %v, parse errors = %d", err, parseErrors)
	}
	var order []string
	var usageRecords []rollout.TokenUsageRecord
	var tokenCounts []map[string]any
	for i := range lines {
		switch lines[i].Type {
		case "token_usage_record":
			order = append(order, "token_usage_record")
			usageRecords = append(usageRecords, rollout.TokenUsageRecords([]rollout.Line{lines[i]})...)
		case "item":
			var item struct {
				Type string `json:"type"`
				Role string `json:"role"`
			}
			if json.Unmarshal(lines[i].Item, &item) != nil {
				continue
			}
			switch item.Type {
			case "function_call", "custom_tool_call", "tool_search_call":
				order = append(order, "tool_call")
			case "function_call_output", "custom_tool_call_output", "tool_search_output":
				order = append(order, "tool_output")
			case "message":
				if item.Role == "assistant" {
					order = append(order, "agent_message")
				}
			}
		case "event_msg":
			var payload struct {
				Type string         `json:"type"`
				Info map[string]any `json:"info"`
			}
			if json.Unmarshal(lines[i].Payload, &payload) != nil {
				continue
			}
			switch payload.Type {
			case "token_count":
				order = append(order, "token_count")
				tokenCounts = append(tokenCounts, payload.Info)
			case "task_complete":
				order = append(order, "task_complete")
			}
		}
	}
	want := []string{
		"tool_call", "token_usage_record", "tool_output", "token_count",
		"agent_message", "token_usage_record", "token_count", "task_complete",
	}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("rollout order = %#v, want %#v", order, want)
	}
	if len(usageRecords) != 2 || usageRecords[0].ResponseID != "resp-tool" || usageRecords[1].ResponseID != "resp-final" {
		t.Fatalf("usage records = %#v", usageRecords)
	}
	if got := execProtocolUsageFromAny(usageRecords[0].ThreadTokenUsage); got.TotalTokens != 12 {
		t.Fatalf("first thread usage = %#v, want 12", got)
	}
	if got := execProtocolUsageFromAny(usageRecords[1].TurnTokenUsage); got.TotalTokens != 36 {
		t.Fatalf("second turn usage = %#v, want 36", got)
	}
	if len(tokenCounts) != 2 {
		t.Fatalf("token_count events = %d, want 2", len(tokenCounts))
	}
	if total := execProtocolUsageFromAny(tokenCounts[0]["total_token_usage"]).TotalTokens; total != 12 {
		t.Fatalf("first token_count total = %d, want 12", total)
	}
	if total := execProtocolUsageFromAny(tokenCounts[1]["total_token_usage"]).TotalTokens; total != 36 {
		t.Fatalf("second token_count total = %d, want 36", total)
	}
	if last := execProtocolUsageFromAny(tokenCounts[1]["last_token_usage"]).TotalTokens; last != 24 {
		t.Fatalf("second token_count last = %d, want 24", last)
	}
}

// TestExecLivePlanModeSplitsProposedPlanLikeRust verifies that a plan-mode
// assistant message recorded live is stored as visible agent_message plus plan
// without leaking the <proposed_plan> tags into the visible text.
func TestExecLivePlanModeSplitsProposedPlanLikeRust(t *testing.T) {
	home := t.TempDir()
	now := fixedExecTime()
	runner := NewRunner(home)
	record := &session.Record{
		ID: "thread-live-plan", SessionID: "thread-live-plan", CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir(), Model: "gpt-5.6-sol", ModelProvider: "hlp", HistoryMode: "paginated"},
	}
	if err := runner.sessionStore().Save(record); err != nil {
		t.Fatalf("store.Save error = %v", err)
	}
	if err := runner.createExecRollout(record, now); err != nil {
		t.Fatalf("createExecRollout error = %v", err)
	}
	recorder := newExecTurnItemRecorder(runner, string(record.ID), "turn-plan", now)
	recorder.setPlanMode(true)
	item := model.AgentItem{ID: "msg-plan", Type: "agent_message", Text: "Here is the plan\n<proposed_plan>\n1. do it\n</proposed_plan>"}
	response := &model.AgentResponse{ResponseID: "resp-plan", Items: []model.AgentItem{item}}
	recorder.recordCompletedResponseItem(item, turn.CompletedResponseItemContext{Response: response, ResponseIndex: 0, ItemIndex: 0})
	saved, err := runner.sessionStore().Read(record.ID, true, true)
	if err != nil {
		t.Fatalf("store.Read error = %v", err)
	}
	var kinds []string
	for i := range saved.Items {
		kinds = append(kinds, saved.Items[i].Type)
		if saved.Items[i].Type == "agent_message" && strings.Contains(saved.Items[i].Text, "<proposed_plan>") {
			t.Fatalf("visible message leaked plan tags: %#v", saved.Items[i])
		}
	}
	if !reflect.DeepEqual(kinds, []string{"agent_message", "plan"}) {
		t.Fatalf("stored types = %#v, want [agent_message plan]", kinds)
	}
}
