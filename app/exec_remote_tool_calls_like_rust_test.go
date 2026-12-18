package app

import (
	"bytes"
	"context"
	"testing"

	"codex_go/appserver"
	codexexec "codex_go/exec"
)

func TestRemoteExecJSONRawAndTypedToolLifecycleLikeRust(t *testing.T) {
	var stdout bytes.Buffer
	renderer := codexexec.NewRemoteTurnRenderer(&stdout, nil, true, "never", "")
	current := remoteExecTurn{threadID: "root", turnID: "turn-1"}
	state := &remoteExecState{started: map[string]bool{}}
	var usage *appserver.TokenUsage
	var errorSeen bool
	send := func(method appserver.NotificationMethod, params string) {
		t.Helper()
		_, _, err := handleRemoteExecNotification(context.Background(), nil, remoteAppServerMessage{
			Method: string(method),
			Params: []byte(params),
		}, renderer, current, state, nil, &usage, &errorSeen)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
	}
	raw := func(item string) {
		t.Helper()
		send(appserver.NotificationRawResponseItemCompleted, `{"threadId":"root","turnId":"turn-1","item":`+item+`}`)
	}
	call := `{"type":"function_call","call_id":"dynamic-1","namespace":"widget.","name":"open","arguments":"private input"}`
	raw(call)
	send(appserver.NotificationItemStarted, `{"threadId":"root","turnId":"turn-1","item":{"type":"dynamicToolCall","id":"dynamic-1","namespace":"widget.","tool":"open","arguments":"private input"}}`)
	raw(call)
	send(appserver.NotificationItemCompleted, `{"threadId":"root","turnId":"turn-1","item":{"type":"dynamicToolCall","id":"dynamic-1","namespace":"widget.","tool":"open","contentItems":["private result"]}}`)
	raw(`{"type":"function_call_output","call_id":"dynamic-1","output":"private result"}`)
	raw(`{"type":"function_call","call_id":"dynamic-2","name":"alias"}`)
	send(appserver.NotificationItemCompleted, `{"threadId":"root","turnId":"turn-1","item":{"type":"dynamicToolCall","id":"stored-output","tool":"alias"}}`)
	raw(`{"id":"stored-output","type":"function_call_output","call_id":"dynamic-2","output":"private result"}`)
	raw(`{"type":"custom_tool_call","call_id":"code-1","namespace":"functions","name":"exec","input":"private script"}`)
	raw(`{"type":"tool_search_call","call_id":"code-1"}`)
	raw(`{"type":"custom_tool_call_output","call_id":"code-1","output":"private result"}`)
	raw(`{"type":"tool_search_output","call_id":"code-1"}`)
	send(appserver.NotificationRawResponseItemCompleted, `{"threadId":"child","turnId":"other","item":{"type":"tool_search_call"}}`)
	raw(`{"type":"function_call","name":"first","call_id":"aborted-1","arguments":"private input"}`)
	raw(`{"type":"custom_tool_call","name":"second","call_id":"aborted-2","input":"private input"}`)
	send(appserver.NotificationItemCompleted, `{"threadId":"root","turnId":"turn-1","item":{"id":"named","type":"functionCallOutput","namespace":"agent.","name":"automation_run","output":"private output"}}`)
	send(appserver.NotificationItemCompleted, `{"threadId":"root","turnId":"turn-1","item":{"id":"hook","type":"hookPrompt","fragments":[{"text":"private hook"}]}}`)
	send(appserver.NotificationItemCompleted, `{"threadId":"root","turnId":"turn-1","item":{"id":"activity","type":"subAgentActivity","kind":"interrupted","agentThreadId":"private thread"}}`)
	send(appserver.NotificationTurnCompleted, `{"threadId":"root","turn":{"id":"turn-1","status":"interrupted","itemsView":"full","items":[]}}`)

	want := `{"type":"item.started","item":{"id":"item_0","type":"tool_call","tool":"widget.open"}}
{"type":"item.completed","item":{"id":"item_0","type":"tool_call","tool":"widget.open"}}
{"type":"item.completed","item":{"id":"item_1","type":"tool_call","tool":"alias"}}
{"type":"item.started","item":{"id":"item_2","type":"tool_call","tool":"exec"}}
{"type":"item.completed","item":{"id":"item_2","type":"tool_call","tool":"exec"}}
{"type":"item.completed","item":{"id":"item_3","type":"tool_call","tool":"tool_search"}}
{"type":"item.completed","item":{"id":"item_4","type":"function_call_output","name":"agent.automation_run"}}
{"type":"item.completed","item":{"id":"item_5","type":"hook_prompt"}}
{"type":"item.completed","item":{"id":"item_6","type":"sub_agent_activity","kind":"interrupted"}}
{"type":"item.started","item":{"id":"item_7","type":"tool_call","tool":"first"}}
{"type":"item.started","item":{"id":"item_8","type":"tool_call","tool":"second"}}
`
	if got := stdout.String(); got != want {
		t.Fatalf("JSONL =\n%s\nwant\n%s", got, want)
	}
}
