package appserver

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os/exec"
	"runtime"
	"strings"
	"unicode/utf16"

	"codex_go/envutil"
	"codex_go/eventmap"
	"codex_go/turn"
)

// legacyNotifyInputMessageKey is Rust's `input-messages` field: the user-role
// message texts of the turn's first sampling request.
const (
	legacyNotifyMessagesOmittedKey      = "messages-omitted"
	legacyNotifyInputMessagesKey        = "input-messages"
	legacyNotifyLastAssistantMessageKey = "last-assistant-message"
	// legacyNotifyBatchCommandLineLimit and legacyNotifyCommandLineLimit are
	// Rust #65601's limits: cmd.exe rejects long command lines, and a batch file
	// runs through cmd.exe with the script path counted twice, so it gets the
	// cmd.exe ceiling minus the room the interpreter needs.
	legacyNotifyBatchCommandLineLimit    = 8191 - 30
	legacyNotifyCommandLineLimit         = 32766
	legacyNotifyBatchScriptPathAllowance = 260
)

// legacyNotifyPayload mirrors Rust's UserNotification::AgentTurnComplete, the
// wire shape the legacy `notify` program has received since before hooks.
type legacyNotifyPayload struct {
	Type                 string   `json:"type"`
	ThreadID             string   `json:"thread-id"`
	TurnID               string   `json:"turn-id"`
	CWD                  string   `json:"cwd"`
	Client               *string  `json:"client,omitempty"`
	InputMessages        []string `json:"input-messages"`
	LastAssistantMessage *string  `json:"last-assistant-message"`
}

// legacyNotifyJSON renders the payload appended as the hook's final argument.
func legacyNotifyJSON(payload legacyNotifyPayload) (string, error) {
	payload.Type = "agent-turn-complete"
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// legacyNotifyHelperMetadata mirrors Rust's ComputerUseTurnCompletion: the
// Computer Use helper only needs the turn identity, because Core launches the
// user's notifier itself.
type legacyNotifyHelperMetadata struct {
	Type     string `json:"type"`
	ThreadID string `json:"thread-id"`
	TurnID   string `json:"turn-id"`
}

// legacyNotifyCommand is one prepared invocation: the argv and the environment
// the child inherits.
type legacyNotifyCommand struct {
	Argv []string
}

// legacyNotifyCommands mirrors Rust's notify_commands: a Computer Use helper
// receives only turn metadata, and the notifier it displaced through
// `--previous-notify` still receives the full payload. Every other program gets
// the full payload directly.
func legacyNotifyCommands(argv []string, payload legacyNotifyPayload) (legacyNotifyCommand, *legacyNotifyCommand) {
	prepare := func(args []string, document string) *legacyNotifyCommand {
		if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
			return nil
		}
		command := append([]string(nil), args...)
		document = legacyNotifyArgForPlatform(command, document)
		return &legacyNotifyCommand{Argv: append(command, document)}
	}
	if len(argv) >= 2 && argv[1] == "turn-ended" && isLegacyNotifyComputerUseHelper(argv[0]) {
		metadata, err := json.Marshal(legacyNotifyHelperMetadata{
			Type:     "agent-turn-complete",
			ThreadID: payload.ThreadID,
			TurnID:   payload.TurnID,
		})
		if err != nil {
			return legacyNotifyCommand{}, nil
		}
		helper := prepare(argv[:2], string(metadata))
		if helper == nil {
			return legacyNotifyCommand{}, nil
		}
		var previous *legacyNotifyCommand
		if saved, ok := legacyNotifyPreviousNotifier(argv[2:]); ok {
			document, err := legacyNotifyJSON(payload)
			if err != nil {
				return legacyNotifyCommand{}, nil
			}
			previous = prepare(saved, document)
		}
		return *helper, previous
	}
	document, err := legacyNotifyJSON(payload)
	if err != nil {
		return legacyNotifyCommand{}, nil
	}
	direct := prepare(argv, document)
	if direct == nil {
		return legacyNotifyCommand{}, nil
	}
	return *direct, nil
}

// isLegacyNotifyComputerUseHelper mirrors Rust's is_computer_use_helper. The
// macOS service registers its client inside the app bundle, so a program with
// the same file name outside that bundle is an unrelated custom notifier.
func isLegacyNotifyComputerUseHelper(program string) bool {
	if legacyNotifyPathHasSuffix(program, []string{
		"SkyComputerUseClient.app", "Contents", "MacOS", "SkyComputerUseClient",
	}) {
		return true
	}
	name := program
	if index := strings.LastIndexAny(name, `/\`); index >= 0 {
		name = name[index+1:]
	}
	name = strings.TrimRight(name, " .")
	if strings.EqualFold(name, "codex-computer-use.exe") || strings.EqualFold(name, "codex-computer-use-arm64.exe") {
		return true
	}
	// Windows resolves an executable even when its extension is omitted.
	return runtime.GOOS == "windows" &&
		(strings.EqualFold(name, "codex-computer-use") || strings.EqualFold(name, "codex-computer-use-arm64"))
}

// legacyNotifyPathHasSuffix reports whether program ends with the components,
// the way Path::ends_with compares components instead of bytes.
func legacyNotifyPathHasSuffix(program string, components []string) bool {
	parts := strings.FieldsFunc(program, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) < len(components) {
		return false
	}
	offset := len(parts) - len(components)
	for index, component := range components {
		if parts[offset+index] != component {
			return false
		}
	}
	return true
}

// legacyNotifyPreviousNotifier mirrors Rust's previous_notifier: only the exact
// `--previous-notify <encoded argv>` writer format unwraps, and older
// configurations may nest helpers.
func legacyNotifyPreviousNotifier(args []string) ([]string, bool) {
	if len(args) != 2 || args[0] != "--previous-notify" {
		return nil, false
	}
	argv, ok := legacyNotifyDecodeArgv(args[1])
	if !ok {
		return nil, false
	}
	for len(argv) > 0 && isLegacyNotifyComputerUseHelper(argv[0]) {
		if len(argv) != 4 || argv[1] != "turn-ended" || argv[2] != "--previous-notify" {
			return nil, false
		}
		argv, ok = legacyNotifyDecodeArgv(argv[3])
		if !ok {
			return nil, false
		}
	}
	return argv, true
}

func legacyNotifyDecodeArgv(encoded string) ([]string, bool) {
	var argv []string
	if err := json.Unmarshal([]byte(encoded), &argv); err != nil {
		return nil, false
	}
	return argv, true
}

// legacyNotifyArgForPlatform applies Rust's Windows command-line reduction.
// Windows rejects long command lines and cmd.exe can silently skip a script, so
// an oversized payload loses the messages it carried.
func legacyNotifyArgForPlatform(argv []string, document string) string {
	if runtime.GOOS != "windows" {
		return document
	}
	return windowsLegacyNotifyArg(argv, document)
}

// windowsLegacyNotifyArg mirrors Rust's windows_notify_arg (#65601): estimate
// the escaped command line, and when it exceeds the applicable limit replace
// `input-messages` with an empty array and `last-assistant-message` with null,
// marking the compact payload so the notifier knows messages were dropped.
func windowsLegacyNotifyArg(argv []string, document string) string {
	if len(argv) == 0 {
		return document
	}
	program := strings.ToLower(argv[0])
	batch := strings.HasSuffix(program, ".cmd") || strings.HasSuffix(program, ".bat")
	name := program
	if index := strings.LastIndexAny(name, `/\`); index >= 0 {
		name = name[index+1:]
	}
	cmd := name == "cmd" || name == "cmd.exe"
	limit := legacyNotifyCommandLineLimit
	if batch || cmd {
		limit = legacyNotifyBatchCommandLineLimit
	}
	length := len(argv)
	if batch && !legacyNotifyIsAbsolute(program) {
		length += legacyNotifyBatchScriptPathAllowance
	}
	escapeAllowance := 0
	if batch {
		escapeAllowance = 7
	}
	arguments := append(append([]string(nil), argv...), document)
	for _, argument := range arguments {
		for _, part := range strings.Split(argument, `"`) {
			length += legacyNotifyUTF16Length(part) + 2 + escapeAllowance*strings.Count(part, "%")
			length += len(part) - len(strings.TrimRight(part, `\`))
		}
	}
	if length <= limit {
		return document
	}
	var event map[string]any
	if err := json.Unmarshal([]byte(document), &event); err != nil {
		return document
	}
	event[legacyNotifyInputMessagesKey] = []any{}
	event[legacyNotifyLastAssistantMessageKey] = nil
	event[legacyNotifyMessagesOmittedKey] = true
	compact, err := json.Marshal(event)
	if err != nil {
		return document
	}
	// The compact payload is used only when it is genuinely shorter.
	if legacyNotifyUTF16Length(string(compact)) < legacyNotifyUTF16Length(document) {
		return string(compact)
	}
	return document
}

// legacyNotifyIsAbsolute mirrors Path::is_relative for the batch-script case: a
// drive-qualified or UNC path is absolute, everything else runs through the
// current directory.
func legacyNotifyIsAbsolute(path string) bool {
	if strings.HasPrefix(path, `\\`) || strings.HasPrefix(path, "//") {
		return true
	}
	return len(path) >= 2 && path[1] == ':'
}

func legacyNotifyUTF16Length(text string) int {
	return len(utf16.Encode([]rune(text)))
}

// legacyNotifyInputMessages mirrors Rust's legacy_notify_input_messages: the
// first sampling request's user messages, one concatenated string per message,
// with hidden runtime context left out.
func legacyNotifyInputMessages(items []any) []string {
	messages := make([]string, 0, len(items))
	for _, item := range items {
		role, contents, ok := legacyNotifyUserMessage(item)
		if !ok || role != "user" || eventmap.IsContextualUserMessageContent(contents) {
			continue
		}
		var builder strings.Builder
		for _, content := range contents {
			if content.Kind == eventmap.ContentInputText {
				builder.WriteString(content.Text)
			}
		}
		messages = append(messages, builder.String())
	}
	return messages
}

// legacyNotifyUserMessage decodes one model input item into its role and text
// content, accepting both decoded maps and raw JSON.
func legacyNotifyUserMessage(item any) (string, []eventmap.ContentItem, bool) {
	var decoded map[string]any
	switch typed := item.(type) {
	case map[string]any:
		decoded = typed
	case json.RawMessage:
		if err := json.Unmarshal(typed, &decoded); err != nil {
			return "", nil, false
		}
	case []byte:
		if err := json.Unmarshal(typed, &decoded); err != nil {
			return "", nil, false
		}
	default:
		encoded, err := json.Marshal(item)
		if err != nil {
			return "", nil, false
		}
		if err := json.Unmarshal(encoded, &decoded); err != nil {
			return "", nil, false
		}
	}
	if strings.TrimSpace(stringFromAny(decoded["type"])) != "message" {
		return "", nil, false
	}
	role := strings.TrimSpace(stringFromAny(decoded["role"]))
	parts, ok := decoded["content"].([]any)
	if !ok {
		if single, singleOK := decoded["content"].(map[string]any); singleOK {
			parts = []any{single}
		} else {
			return "", nil, false
		}
	}
	contents := make([]eventmap.ContentItem, 0, len(parts))
	for _, part := range parts {
		block, ok := part.(map[string]any)
		if !ok {
			continue
		}
		switch strings.TrimSpace(stringFromAny(block["type"])) {
		case "input_text":
			contents = append(contents, eventmap.ContentItem{Kind: eventmap.ContentInputText, Text: stringFromAny(block["text"])})
		case "input_image":
			contents = append(contents, eventmap.ContentItem{Kind: eventmap.ContentInputImage})
		case "input_audio":
			contents = append(contents, eventmap.ContentItem{Kind: eventmap.ContentInputAudio})
		case "output_text":
			contents = append(contents, eventmap.ContentItem{Kind: eventmap.ContentOutputText, Text: stringFromAny(block["text"])})
		}
	}
	return role, contents, true
}

// legacyNotifyArgv resolves the configured legacy notifier for one turn. The
// effective config is reread per turn, so a reloaded `notify` reaches the next
// turn the way Rust's per-turn config does.
func (r *RuntimeRouter) legacyNotifyArgv(params *turn.TurnStartParams) []string {
	if r == nil || params == nil {
		return nil
	}
	cfg, err := r.effectiveConfigForTurn(params)
	if err != nil || cfg == nil {
		return nil
	}
	return cfg.Notify()
}

// turnAppServerClientName mirrors Rust's `app_server_client_name`: the
// initializing client of the connection that owns the turn, which the legacy
// payload reports as `client`.
func (r *RuntimeRouter) turnAppServerClientName(threadID string, turnID string) string {
	if r == nil {
		return ""
	}
	active := r.activeRuntimeTurnStateSnapshot(strings.TrimSpace(threadID), strings.TrimSpace(turnID))
	if active == nil {
		return ""
	}
	info, ok := r.connectionClientInfo(active.ConnectionID)
	if !ok {
		return ""
	}
	return strings.TrimSpace(info.Name)
}

// runLegacyNotify spawns the configured legacy notifier for one completed turn.
// Rust launches both the Computer Use helper and the notifier it displaced before
// returning, so a one-shot CLI can exit.
func (r *RuntimeRouter) runLegacyNotify(ctx context.Context, argv []string, payload legacyNotifyPayload) {
	if r == nil || len(argv) == 0 {
		return
	}
	command, previous := legacyNotifyCommands(argv, payload)
	if len(command.Argv) == 0 {
		return
	}
	if err := r.spawnLegacyNotify(command.Argv); err != nil {
		slog.Warn("legacy notify hook failed", "program", command.Argv[0], "error", err)
		return
	}
	if previous == nil || len(previous.Argv) == 0 {
		return
	}
	if err := r.spawnLegacyNotify(previous.Argv); err != nil {
		slog.Warn("legacy notify hook failed", "program", previous.Argv[0], "error", err)
	}
}

// spawnLegacyNotify starts one notifier with the session's captured environment.
// The child inherits no launch context and no console window, and it runs to
// completion in the background because the hook only waits for the spawn.
func (r *RuntimeRouter) spawnLegacyNotify(argv []string) error {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return errors.New("legacy notify program is empty")
	}
	command := exec.Command(argv[0], argv[1:]...)
	command.Env = envutil.ScrubSlice(r.legacyNotifyEnvironment())
	// Rust #48483: a hook is a piped helper, so it must not allocate a console
	// window when the app server itself has no console.
	envutil.SuppressConsoleWindow(command)
	// Rust c4513cb982: hook children must not inherit Codex launch context.
	envutil.ScrubCommandEnv(command)
	if err := command.Start(); err != nil {
		return err
	}
	go func() {
		_ = command.Wait()
	}()
	return nil
}

// legacyNotifyEnvironment returns the session environment the hook registry
// replays, falling back to the live process environment.
func (r *RuntimeRouter) legacyNotifyEnvironment() []string {
	if r != nil {
		if runner := r.services.HookRunner; runner != nil {
			return runner.hookEnvironment()
		}
	}
	if runner := NewHookRunner(); runner != nil {
		return runner.hookEnvironment()
	}
	return nil
}
