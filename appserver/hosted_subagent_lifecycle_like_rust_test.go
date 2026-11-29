package appserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

type hostedLifecycleAgent struct {
	mu       sync.Mutex
	requests []model.AgentRequest
	seen     chan model.AgentRequest
}

func newHostedLifecycleAgent() *hostedLifecycleAgent {
	return &hostedLifecycleAgent{seen: make(chan model.AgentRequest, 2)}
}

func (a *hostedLifecycleAgent) Run(ctx context.Context, request *model.AgentRequest) (*model.AgentResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.requests = append(a.requests, *request)
	call := len(a.requests)
	a.mu.Unlock()
	a.seen <- *request
	message := "worker done once"
	if call > 1 {
		message = "worker done after hook"
	}
	return &model.AgentResponse{
		ResponseID: fmt.Sprintf("hosted-response-%d", call),
		Message:    message,
		Items:      []model.AgentItem{{ID: fmt.Sprintf("hosted-message-%d", call), Type: "agent_message", Text: message}},
	}, nil
}

func TestHostedSubagentRunsStartAndStopLifecycleLikeRust(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	rootSessionID := "root-session-64310"
	parentID := session.ThreadID("immediate-parent-64310")
	workerID := session.ThreadID("hosted-worker-64310")
	now := time.Now().UTC()
	store := session.NewStore(filepath.Join(home, "sessions"))
	threadRouter := NewRouter(store)
	t.Cleanup(func() { _ = threadRouter.Close() })

	parent := &session.Record{
		ID: parentID, SessionID: rootSessionID, CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: cwd, Model: "gpt-hosted", Source: string(SessionSourceAppServer), ThreadSource: string(ThreadSourceUser)},
	}
	worker := &session.Record{
		ID: workerID, SessionID: rootSessionID, ParentThreadID: parentID, CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: cwd, Model: "gpt-hosted", Source: string(SessionSourceAppServer), ThreadSource: string(ThreadSourceSubagent)},
	}
	setThreadRecordPendingSessionStartSource(worker, SessionStartSourceStartup)
	for _, record := range []*session.Record{parent, worker} {
		if err := store.Create(record); err != nil {
			t.Fatalf("Create(%s) error = %v", record.ID, err)
		}
		if err := threadRouter.createThreadRollout(record, now); err != nil {
			t.Fatalf("createThreadRollout(%s) error = %v", record.ID, err)
		}
		if err := threadRouter.retainLiveThread(record); err != nil {
			t.Fatalf("retainLiveThread(%s) error = %v", record.ID, err)
		}
	}

	startPayload := filepath.Join(home, "subagent-start.json")
	stopPayloads := filepath.Join(home, "subagent-stop.jsonl")
	stopState := filepath.Join(home, "subagent-stop.state")
	hooks := NewHookRegistry()
	for _, hook := range []HookMetadata{
		hookRunnerMetadata("ordinary-session-start", HookEventSessionStart, "", 0),
		hostedLifecycleHookMetadata("hosted-subagent-start", HookEventSubagentStart, "default", 1,
			hostedLifecycleCaptureCommand(startPayload, `{"hookSpecificOutput":{"additionalContext":"hosted start context"}}`)),
		hookRunnerMetadata("ordinary-stop", HookEventStop, "", 2),
		hostedLifecycleHookMetadata("hosted-subagent-stop", HookEventSubagentStop, "default", 3,
			hostedLifecycleBlockingStopCommand(stopPayloads, stopState)),
	} {
		if err := hooks.Add(cwd, hook); err != nil {
			t.Fatalf("Hooks.Add(%s) error = %v", hook.Key, err)
		}
	}

	agent := newHostedLifecycleAgent()
	sink := NewNotificationBuffer()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: threadRouter,
		Turns:        turn.NewTurnService(),
		Agent:        agent,
		ThreadStatus: NewThreadStatusManager(),
		Hooks:        hooks,
		HookRunner:   NewHookRunner(),
		DefaultCWD:   cwd,
	})
	router.SetNotificationSink(sink)
	started := router.Handle(requestWithParams(t, IntID(1), MethodTurnStart, turn.TurnStartParams{
		ThreadID: string(workerID), Prompt: "finish hosted work", CWD: cwd, Model: "gpt-hosted",
	}))
	if started.Error != nil {
		t.Fatalf("turn/start error = %+v", started.Error)
	}
	turnID := started.Result.(*turn.TurnStartResponse).Turn.ID
	firstRequest := waitForHostedLifecycleRequest(t, agent)
	secondRequest := waitForHostedLifecycleRequest(t, agent)
	waitForTurnCompletedStatus(t, sink, turnID, TurnStatusCompleted)
	startInput := readLifecycleHookJSON(t, startPayload)

	if !strings.Contains(firstRequest.Instructions, "hosted start context") {
		t.Fatalf("first request did not receive SubagentStart context: start=%#v counts=%#v instructions=%q", startInput, completedHookEventCounts(sink), firstRequest.Instructions)
	}
	if !hostedLifecycleInputItemsContainText(secondRequest.InputItems, `<hook_prompt hook_run_id="subagent-stop:3:/tmp/hooks.json">do more</hook_prompt>`) {
		t.Fatalf("second request did not receive stop hook prompt: %#v", secondRequest.InputItems)
	}

	stopInputs := readLifecycleHookJSONLines(t, stopPayloads)
	if len(stopInputs) != 2 {
		t.Fatalf("SubagentStop inputs = %d, want 2", len(stopInputs))
	}
	for _, input := range append([]map[string]any{startInput}, stopInputs...) {
		if input["session_id"] != rootSessionID || input["agent_id"] != string(workerID) || input["agent_type"] != "default" {
			t.Fatalf("hook identity = %#v", input)
		}
	}
	workerPath := filepath.Clean(threadRouter.threadRolloutPath(worker))
	parentPath := filepath.Clean(threadRouter.threadRolloutPath(parent))
	if got := filepath.Clean(hostedLifecycleStringValue(startInput["transcript_path"])); got != workerPath {
		t.Fatalf("SubagentStart transcript = %q, want worker %q", got, workerPath)
	}
	if got := filepath.Clean(hostedLifecycleStringValue(stopInputs[0]["agent_transcript_path"])); got != workerPath {
		t.Fatalf("SubagentStop agent transcript = %q, want %q", got, workerPath)
	}
	if got := filepath.Clean(hostedLifecycleStringValue(stopInputs[0]["transcript_path"])); got != parentPath {
		t.Fatalf("SubagentStop parent transcript = %q, want immediate parent %q", got, parentPath)
	}
	if stopInputs[0]["last_assistant_message"] != "worker done once" || stopInputs[0]["stop_hook_active"] != false {
		t.Fatalf("first SubagentStop input = %#v", stopInputs[0])
	}
	if stopInputs[1]["last_assistant_message"] != "worker done after hook" || stopInputs[1]["stop_hook_active"] != true {
		t.Fatalf("second SubagentStop input = %#v", stopInputs[1])
	}

	counts := completedHookEventCounts(sink)
	if counts[HookEventSubagentStart] != 1 || counts[HookEventSubagentStop] != 2 || counts[HookEventSessionStart] != 0 || counts[HookEventStop] != 0 {
		t.Fatalf("completed lifecycle hooks = %#v", counts)
	}
}

func hostedLifecycleHookMetadata(key string, event HookEventName, matcher string, order int64, command string) HookMetadata {
	metadata := hookRunnerMetadata(key, event, matcher, order)
	metadata.Command = &command
	return metadata
}

func hostedLifecycleCaptureCommand(path string, output string) string {
	if runtime.GOOS == "windows" {
		script := `$data = [Console]::In.ReadToEnd(); [IO.File]::WriteAllText(` + powerShellSingleQuote(path) + `, $data); [Console]::Out.Write(` + powerShellSingleQuote(output) + `)`
		return powershellEncodedCommand(script)
	}
	return `data=$(cat); printf %s "$data" > ` + shellQuote(path) + `; printf %s ` + shellQuote(output)
}

func hostedLifecycleBlockingStopCommand(payloads string, state string) string {
	block := `{"decision":"block","reason":"do more"}`
	if runtime.GOOS == "windows" {
		script := `$data = [Console]::In.ReadToEnd(); [IO.File]::AppendAllText(` + powerShellSingleQuote(payloads) + `, $data + [Environment]::NewLine); if ([IO.File]::Exists(` + powerShellSingleQuote(state) + `)) { [Console]::Out.Write('{}') } else { [IO.File]::WriteAllText(` + powerShellSingleQuote(state) + `, 'blocked'); [Console]::Out.Write(` + powerShellSingleQuote(block) + `) }`
		return powershellEncodedCommand(script)
	}
	return `data=$(cat); printf '%s\n' "$data" >> ` + shellQuote(payloads) + `; if [ -f ` + shellQuote(state) + ` ]; then printf %s '{}'; else : > ` + shellQuote(state) + `; printf %s ` + shellQuote(block) + `; fi`
}

func waitForHostedLifecycleRequest(t *testing.T, agent *hostedLifecycleAgent) model.AgentRequest {
	t.Helper()
	select {
	case request := <-agent.seen:
		return request
	case <-time.After(asyncTestWaitTimeout):
		t.Fatal("timed out waiting for hosted lifecycle request")
	}
	return model.AgentRequest{}
}

func hostedLifecycleInputItemsContainText(items []any, want string) bool {
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch content := item["content"].(type) {
		case []map[string]any:
			for _, part := range content {
				if part["text"] == want {
					return true
				}
			}
		case []any:
			for _, rawPart := range content {
				if part, ok := rawPart.(map[string]any); ok && part["text"] == want {
					return true
				}
			}
		}
	}
	return false
}

func readLifecycleHookJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", path, err)
	}
	var input map[string]any
	if err := json.Unmarshal(data, &input); err != nil {
		t.Fatalf("Unmarshal(%s) error = %v; data=%q", path, err, data)
	}
	return input
}

func readLifecycleHookJSONLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", path, err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	out := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var input map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &input); err != nil {
			t.Fatalf("Unmarshal JSONL line error = %v; line=%q", err, line)
		}
		out = append(out, input)
	}
	return out
}

func completedHookEventCounts(sink *NotificationBuffer) map[HookEventName]int {
	counts := map[HookEventName]int{}
	for _, notification := range sink.List() {
		if notification.Method != NotificationHookCompleted {
			continue
		}
		if completed, ok := notification.Params.(*HookRunCompletedNotification); ok && completed != nil {
			counts[completed.Run.EventName]++
		}
	}
	return counts
}

func hostedLifecycleStringValue(value any) string {
	text, _ := value.(string)
	return text
}
