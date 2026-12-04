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

const legacyNotifyMacHelper = "/Applications/Codex Computer Use.app/Contents/SharedSupport/SkyComputerUseClient.app/Contents/MacOS/SkyComputerUseClient"

func legacyNotifyTestPayload() legacyNotifyPayload {
	client := "codex-tui"
	assistant := "Rename complete and verified `cargo build` succeeds."
	return legacyNotifyPayload{
		ThreadID:             "b5f6c1c2-1111-2222-3333-444455556666",
		TurnID:               "12345",
		CWD:                  "/Users/example/project",
		Client:               &client,
		InputMessages:        []string{"Rename `foo` to `bar` and update the callsites."},
		LastAssistantMessage: &assistant,
	}
}

// TestLegacyNotifyJSONMatchesHistoricalWireShapeLikeRust pins the payload the
// legacy `notify` program has always received.
func TestLegacyNotifyJSONMatchesHistoricalWireShapeLikeRust(t *testing.T) {
	document, err := legacyNotifyJSON(legacyNotifyTestPayload())
	if err != nil {
		t.Fatalf("legacyNotifyJSON() error = %v", err)
	}
	var actual map[string]any
	if err := json.Unmarshal([]byte(document), &actual); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	want := map[string]any{
		"type":                   "agent-turn-complete",
		"thread-id":              "b5f6c1c2-1111-2222-3333-444455556666",
		"turn-id":                "12345",
		"cwd":                    "/Users/example/project",
		"client":                 "codex-tui",
		"input-messages":         []any{"Rename `foo` to `bar` and update the callsites."},
		"last-assistant-message": "Rename complete and verified `cargo build` succeeds.",
	}
	if encoded, _ := json.Marshal(want); string(encoded) != string(legacyNotifyTestJSON(t, actual)) {
		t.Fatalf("payload = %s, want %s", legacyNotifyTestJSON(t, actual), encoded)
	}
}

func legacyNotifyTestJSON(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("Marshal error = %v", err)
	}
	return encoded
}

func legacyNotifySizedPayload(messageBytes int) string {
	document, err := legacyNotifyJSON(legacyNotifyPayload{
		ThreadID:      "b5f6c1c2-1111-2222-3333-444455556666",
		TurnID:        "12345",
		CWD:           `C:\repo`,
		InputMessages: []string{strings.Repeat("m", messageBytes)},
	})
	if err != nil {
		panic(err)
	}
	return document
}

// TestWindowsLegacyNotifyArgReducesOversizedPayloadsLikeRust covers Rust #65601:
// an oversized command line drops the messages, marks the payload, and uses the
// batch-file and cmd.exe ceilings for those programs.
func TestWindowsLegacyNotifyArgReducesOversizedPayloadsLikeRust(t *testing.T) {
	short := legacyNotifySizedPayload(16)
	if got := windowsLegacyNotifyArg([]string{`C:\tools\notify.exe`}, short); got != short {
		t.Fatalf("a short command line was rewritten: %q", got)
	}

	// ~20k UTF-16 units fits the native ceiling but not the batch and cmd.exe one.
	medium := legacyNotifySizedPayload(10_000)
	if got := windowsLegacyNotifyArg([]string{`C:\tools\notify.exe`}, medium); got != medium {
		t.Fatalf("a payload under the native ceiling was rewritten: %q", got)
	}
	for _, program := range []string{`C:\tools\notify.bat`, `C:\tools\NOTIFY.CMD`, "cmd.exe"} {
		got := windowsLegacyNotifyArg([]string{program}, medium)
		assertOmittedMessages(t, got, program)
	}

	// A native program gets the higher ceiling, so the same payload survives.
	large := legacyNotifySizedPayload(40_000)
	assertOmittedMessages(t, windowsLegacyNotifyArg([]string{`C:\tools\notify.exe`}, large), "native")
}

func assertOmittedMessages(t *testing.T, document string, label string) {
	t.Helper()
	var event map[string]any
	if err := json.Unmarshal([]byte(document), &event); err != nil {
		t.Fatalf("%s: payload is not JSON: %v", label, err)
	}
	if omitted, _ := event["messages-omitted"].(bool); !omitted {
		t.Fatalf("%s: payload was not marked: %#v", label, event)
	}
	if messages, _ := event["input-messages"].([]any); len(messages) != 0 {
		t.Fatalf("%s: input messages = %#v, want none", label, event["input-messages"])
	}
	if value, present := event["last-assistant-message"]; !present || value != nil {
		t.Fatalf("%s: last assistant message = %#v, want null", label, value)
	}
	if event["turn-id"] != "12345" || event["type"] != "agent-turn-complete" {
		t.Fatalf("%s: payload lost the turn identity: %#v", label, event)
	}
}

// TestWindowsLegacyNotifyArgKeepsTheShorterPayloadLikeRust covers the guard: the
// compact payload is used only when it is shorter in UTF-16 code units.
func TestWindowsLegacyNotifyArgKeepsTheShorterPayloadLikeRust(t *testing.T) {
	long := `C:\` + strings.Repeat("d", 20_000)
	document, err := legacyNotifyJSON(legacyNotifyPayload{
		ThreadID:      "thread",
		TurnID:        "turn",
		CWD:           long,
		InputMessages: []string{},
	})
	if err != nil {
		t.Fatalf("legacyNotifyJSON() error = %v", err)
	}
	if got := windowsLegacyNotifyArg([]string{`C:\tools\notify.exe`}, document); got != document {
		t.Fatalf("the longer compact payload replaced the original: %q", got)
	}
}

// TestLegacyNotifyHelpersReceiveOnlyMetadataLikeRust mirrors Rust's helper test:
// a Computer Use helper receives only the turn identity, the notifier it
// displaced through `--previous-notify` still receives the full payload, and an
// unrelated program keeps its own arguments followed by the payload.
func TestLegacyNotifyHelpersReceiveOnlyMetadataLikeRust(t *testing.T) {
	payload := legacyNotifyTestPayload()
	custom := []string{`C:\My Tools\notify.exe`, "turn-ended", `a "quoted" argument`, ""}
	direct, previous := legacyNotifyCommands(custom, payload)
	if previous != nil {
		t.Fatalf("custom notifier reported a previous notifier: %#v", previous)
	}
	if direct.Argv[0] != custom[0] {
		t.Fatalf("program = %q, want %q", direct.Argv[0], custom[0])
	}
	for index, want := range custom[1:] {
		if direct.Argv[index+1] != want {
			t.Fatalf("argument %d = %q, want %q", index, direct.Argv[index+1], want)
		}
	}
	var directPayload map[string]any
	if err := json.Unmarshal([]byte(direct.Argv[len(direct.Argv)-1]), &directPayload); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	if directPayload["type"] != "agent-turn-complete" || directPayload["turn-id"] != "12345" {
		t.Fatalf("payload = %#v", directPayload)
	}

	encoded := string(legacyNotifyTestJSON(t, custom))
	nestedWindows := string(legacyNotifyTestJSON(t, []string{"codex-computer-use.exe", "turn-ended", "--previous-notify", encoded}))
	nestedMac := string(legacyNotifyTestJSON(t, []string{legacyNotifyMacHelper, "turn-ended", "--previous-notify", encoded}))
	for _, program := range []string{
		`C:\Program Files\Codex\codex-computer-use.exe`,
		"C:/Program Files/Codex/CODEX-COMPUTER-USE-ARM64.EXE",
		legacyNotifyMacHelper,
	} {
		for _, saved := range []string{"", encoded, nestedWindows, nestedMac} {
			argv := []string{program, "turn-ended"}
			if saved != "" {
				argv = append(argv, "--previous-notify", saved)
			}
			helper, previous := legacyNotifyCommands(argv, payload)
			if len(helper.Argv) != 3 {
				t.Fatalf("%s: helper argv = %#v, want program, action and metadata", program, helper.Argv)
			}
			if helper.Argv[1] != "turn-ended" {
				t.Fatalf("%s: helper action = %q", program, helper.Argv[1])
			}
			var metadata map[string]any
			if err := json.Unmarshal([]byte(helper.Argv[2]), &metadata); err != nil {
				t.Fatalf("%s: metadata is not JSON: %v", program, err)
			}
			if len(metadata) != 3 || metadata["type"] != "agent-turn-complete" ||
				metadata["thread-id"] != "b5f6c1c2-1111-2222-3333-444455556666" || metadata["turn-id"] != "12345" {
				t.Fatalf("%s: metadata = %#v", program, metadata)
			}
			if (previous != nil) != (saved != "") {
				t.Fatalf("%s: previous notifier = %v, want %v", program, previous != nil, saved != "")
			}
			if previous != nil {
				if previous.Argv[0] != direct.Argv[0] {
					t.Fatalf("%s: previous program = %q, want %q", program, previous.Argv[0], direct.Argv[0])
				}
				if strings.Join(previous.Argv[1:], "\x00") != strings.Join(direct.Argv[1:], "\x00") {
					t.Fatalf("%s: previous arguments = %#v, want %#v", program, previous.Argv[1:], direct.Argv[1:])
				}
			}
		}
	}
}

// TestLegacyNotifyUnrelatedMacCommandsKeepTheFullNotificationLikeRust keeps the
// helper detection on the registered app bundle.
func TestLegacyNotifyUnrelatedMacCommandsKeepTheFullNotificationLikeRust(t *testing.T) {
	payload := legacyNotifyTestPayload()
	for _, tc := range [][2]string{
		{"/usr/local/bin/SkyComputerUseClient", "turn-ended"},
		{"/tmp/OtherSkyComputerUseClient.app/Contents/MacOS/SkyComputerUseClient", "turn-ended"},
		{legacyNotifyMacHelper, "other-action"},
	} {
		custom, previous := legacyNotifyCommands([]string{tc[0], tc[1]}, payload)
		if previous != nil {
			t.Fatalf("%s %s: unexpected previous notifier", tc[0], tc[1])
		}
		if len(custom.Argv) != 3 || custom.Argv[1] != tc[1] {
			t.Fatalf("%s %s: argv = %#v", tc[0], tc[1], custom.Argv)
		}
		var document map[string]any
		if err := json.Unmarshal([]byte(custom.Argv[2]), &document); err != nil {
			t.Fatalf("%s %s: payload is not JSON: %v", tc[0], tc[1], err)
		}
		if document["type"] != "agent-turn-complete" || document["thread-id"] != "b5f6c1c2-1111-2222-3333-444455556666" {
			t.Fatalf("%s %s: payload = %#v", tc[0], tc[1], document)
		}
	}
}

// TestLegacyNotifyMalformedChainsOnlyRunCleanupLikeRust mirrors Rust's
// `malformed_or_ambiguous_chains_only_run_cleanup`: an unreadable saved
// notifier leaves the helper with its metadata payload and no second launch.
func TestLegacyNotifyMalformedChainsOnlyRunCleanupLikeRust(t *testing.T) {
	payload := legacyNotifyTestPayload()
	base := []string{"codex-computer-use.exe", "turn-ended"}
	cleanup, _ := legacyNotifyCommands(base, payload)
	tails := [][]string{
		{},
		{"invalid"},
		{"[]"},
		{`[""]`},
		{`["notify", 1]`},
		{`["codex-computer-use-arm64.exe", "unexpected"]`},
		{`["codex-computer-use.exe", "turn-ended"]`},
		{`["/tmp/SkyComputerUseClient.app/Contents/MacOS/SkyComputerUseClient","turn-ended","--previous-notify","bad-json"]`},
		{`["a"]`, "--previous-notify", `["b"]`},
	}
	for _, tail := range tails {
		argv := append(append([]string(nil), base...), "--previous-notify")
		argv = append(argv, tail...)
		helper, previous := legacyNotifyCommands(argv, payload)
		if previous != nil {
			t.Fatalf("tail %#v: unexpected previous notifier", tail)
		}
		if strings.Join(helper.Argv, "\x00") != strings.Join(cleanup.Argv, "\x00") {
			t.Fatalf("tail %#v: argv = %#v, want %#v", tail, helper.Argv, cleanup.Argv)
		}
	}
}

// TestLegacyNotifyInputMessagesLikeRust covers Rust's
// legacy_notify_input_messages: one string per user message, runtime context
// left out, and non-text parts dropped.
func TestLegacyNotifyInputMessagesLikeRust(t *testing.T) {
	items := []any{
		map[string]any{"type": "message", "role": "developer", "content": []any{map[string]any{"type": "input_text", "text": "instructions"}}},
		map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "today"}}},
		map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "<environment_context>cwd</environment_context>"}}},
		map[string]any{"type": "message", "role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": "re"},
			map[string]any{"type": "input_image", "image_url": "data:image/png;base64,AA"},
			map[string]any{"type": "input_text", "text": "quest"},
		}},
		map[string]any{"type": "function_call", "name": "shell"},
	}
	got := legacyNotifyInputMessages(items)
	want := []string{"today", "request"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("input messages = %#v, want %#v", got, want)
	}
}

// TestLegacyNotifySuppressionFollowsStopOutcomeLikeRust covers Rust's
// TurnCompletionHooks::run_stop: a Stop hook that ends the turn drops the
// captured notify messages, a hook that blocks the turn keeps them for the
// turn's eventual completion, and an unblocked turn notifies.
func TestLegacyNotifySuppressionFollowsStopOutcomeLikeRust(t *testing.T) {
	continuing := &turn.CompletionHookResult{Continue: []any{map[string]any{"type": "message", "role": "user", "content": []any{}}}}
	cases := []struct {
		name       string
		completion *turn.CompletionHookResult
		want       bool
	}{
		{name: "no stop hook result", completion: nil},
		{name: "stop hook allowed the turn to end", completion: &turn.CompletionHookResult{}},
		{name: "stop hook ended the turn", completion: &turn.CompletionHookResult{ShouldStop: true}, want: true},
		{name: "stop hook blocked the turn", completion: continuing, want: true},
		{name: "stop hook blocked and ended the turn", completion: &turn.CompletionHookResult{ShouldStop: true, Continue: continuing.Continue}, want: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := legacyNotifySuppressedByStopHook(testCase.completion); got != testCase.want {
				t.Fatalf("legacyNotifySuppressedByStopHook() = %t, want %t", got, testCase.want)
			}
		})
	}
}

// TestTurnStopHookCallbackRunsForLegacyNotifyAloneLikeRust covers the
// registration half: a turn with only the legacy `notify` configured still gets
// a terminal callback, while a turn with neither hooks nor notify gets none.
func TestTurnStopHookCallbackRunsForLegacyNotifyAloneLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(config.ConfigPath(home), []byte("notify = [\"C:\\\\tools\\\\notify.exe\", \"turn-ended\"]\n"), 0o600); err != nil {
		t.Fatalf("write config error = %v", err)
	}
	cwd := t.TempDir()
	store := session.NewStore(filepath.Join(home, "sessions"))
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(store),
		Config:       config.NewConfigService(home),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
		DefaultCWD:   cwd,
	})
	threadStart := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{CWD: cwd}))
	if threadStart.Error != nil {
		t.Fatalf("thread start error: %+v", threadStart.Error)
	}
	threadID := threadStart.Result.(*ThreadStartResponse).Thread.ID
	if callback := router.turnStopHookCallback(&turn.TurnStartParams{ThreadID: threadID, CWD: cwd}, &appTurnRunConfig{}); callback == nil {
		t.Fatal("legacy notify without a hook runner produced no callback")
	}

	emptyHome := t.TempDir()
	if err := os.WriteFile(config.ConfigPath(emptyHome), []byte(""), 0o600); err != nil {
		t.Fatalf("write config error = %v", err)
	}
	emptyRouter := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(session.NewStore(filepath.Join(emptyHome, "sessions"))),
		Config:       config.NewConfigService(emptyHome),
		Turns:        turn.NewTurnService(),
		ThreadStatus: NewThreadStatusManager(),
		DefaultCWD:   cwd,
	})
	if callback := emptyRouter.turnStopHookCallback(&turn.TurnStartParams{ThreadID: threadID, CWD: cwd}, &appTurnRunConfig{}); callback != nil {
		t.Fatal("a turn without hooks or notify produced a callback")
	}
}
