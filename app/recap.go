package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/cli"
	"codex_go/config"
	codexexec "codex_go/exec"
	"codex_go/sandbox"
	"codex_go/session"
	codextea "codex_go/tui/tea"
	"codex_go/turn"
)

const (
	temporaryStructuredTurnTimeout  = 30 * time.Second
	temporaryStructuredMaxBytes     = 8 * 1024
	temporaryStructuredTextKind     = "text"
	temporaryStructuredAgentMessage = "agentmessage"
	// temporaryStructuredReadOnlyPermissionProfile mirrors Rust's
	// BUILT_IN_PERMISSION_PROFILE_READ_ONLY.
	temporaryStructuredReadOnlyPermissionProfile = ":read-only"
)

// interactiveRemoteRecapGenerateHandler runs the temporary structured recap turn
// over the app-server websocket (Rust app/recap.rs +
// temporary_structured_request.rs): start an isolated ephemeral thread, submit a
// schema-constrained turn, collect the assistant response, and detach.
func interactiveRemoteRecapGenerateHandler(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint, root ...*cli.RootOptions) codextea.RecapGenerateFunc {
	var launchRoot *cli.RootOptions
	if len(root) > 0 {
		launchRoot = root[0]
	}
	return func(threadID string, options codextea.RecapThreadOptions, prompt string, schema map[string]any) (string, error) {
		client, err := openRemoteSessionClientWithRoot(ctx, endpoint, launchRoot)
		if err != nil {
			return "", err
		}
		defer client.close()
		runCtx, cancel := context.WithTimeout(ctx, temporaryStructuredTurnTimeout)
		defer cancel()
		temporaryThreadID, err := startRemoteTemporaryStructuredThread(runCtx, client, options)
		if err != nil {
			return "", err
		}
		defer unsubscribeRemoteTemporaryThread(client, temporaryThreadID)
		return runRemoteTemporaryStructuredTurn(runCtx, client, temporaryThreadID, prompt, schema, options.Effort)
	}
}

// cloudRecapUnavailableMessage mirrors Rust CLOUD_RECAP_UNAVAILABLE_MESSAGE
// (codex-rs/tui/src/app/recap.rs:43-44).
const cloudRecapUnavailableMessage = "Conversation recaps are not available for cloud conversations."

// recapGenerateFuncForMode mirrors Rust app/recap.rs:190-195 and
// app/thread_title.rs:71-77: a server-owned conversation never starts the local
// recap or title-generation thread, because the server owns summarization.
func recapGenerateFuncForMode(mode ThreadParamsMode, generate codextea.RecapGenerateFunc) codextea.RecapGenerateFunc {
	if mode.SettingsOwner() != ThreadSettingsOwnerServer {
		return generate
	}
	return func(string, codextea.RecapThreadOptions, string, map[string]any) (string, error) {
		return "", errors.New(cloudRecapUnavailableMessage)
	}
}

// interactiveLocalStructuredGenerator runs the temporary structured recap and
// thread-title turn in-process. The embedded TUI drives turns through
// codexexec instead of the app server, so this mirrors Rust's
// temporary_structured_request path locally: an ephemeral read-only turn with
// every tool and extension disabled, a schema-constrained prompt, and only the
// final agent message collected.
func interactiveLocalStructuredGenerator(root *cli.RootOptions, runner *codexexec.Runner) codextea.RecapGenerateFunc {
	return func(_ string, options codextea.RecapThreadOptions, prompt string, schema map[string]any) (string, error) {
		if runner == nil {
			return "", errors.New("interactive runner is nil")
		}
		ctx, cancel := context.WithTimeout(context.Background(), temporaryStructuredTurnTimeout)
		defer cancel()
		turnRoot := cli.RootOptions{}
		if root != nil {
			turnRoot = *root
			turnRoot.ConfigOverrides = append([]string(nil), root.ConfigOverrides...)
		}
		turnRoot.ConfigOverrides = append(turnRoot.ConfigOverrides, temporaryStructuredLocalOverrides()...)
		if cwd := strings.TrimSpace(options.CWD); cwd != "" {
			turnRoot.Shared.CWD = cwd
		}
		if model := strings.TrimSpace(options.Model); model != "" {
			turnRoot.Shared.Model = model
		}
		if effort := strings.TrimSpace(options.Effort); effort != "" {
			turnRoot.Shared.ModelReasoningEffort = effort
		}
		turnRoot.Shared.Sandbox = "read-only"
		turnRoot.Shared.ApprovalPolicy = "never"
		schemaPath, cleanup, err := temporaryStructuredSchemaFile(schema)
		if err != nil {
			return "", err
		}
		defer cleanup()
		threadSource := strings.TrimSpace(options.ThreadSource)
		if threadSource == "" {
			threadSource = "thread_title"
		}
		// Rust start_temporary_thread passes an empty tool allowlist, so the
		// hidden structured turn never advertises a tool to the model.
		emptyTools := []string{}
		result, err := runner.RunContext(ctx, &codexexec.Request{
			Root:         turnRoot,
			AllowedTools: &emptyTools,
			Exec: cli.ExecOptions{
				Prompt:           prompt,
				Shared:           turnRoot.Shared,
				ThreadSource:     threadSource,
				SkipGitRepoCheck: true,
				Ephemeral:        true,
				OutputSchema:     schemaPath,
				Color:            "never",
			},
			HistoryInitialization:   string(session.HistoryInitializationNew),
			OmitTurnTrigger:         true,
			OmitSearchMCPPreference: true,
			Originator:              tuiClientName,
			UserAgent:               interactiveTUIUserAgent(),
		}, strings.NewReader(""), io.Discard, io.Discard)
		if err != nil {
			return "", err
		}
		if result == nil {
			return "", errors.New("temporary structured turn returned no result")
		}
		response := strings.TrimSpace(result.LastMessage)
		if response == "" {
			return "", errors.New("temporary structured turn completed without a response")
		}
		if len(response) > temporaryStructuredMaxBytes {
			return "", fmt.Errorf("temporary structured response exceeds %d bytes", temporaryStructuredMaxBytes)
		}
		return response, nil
	}
}

// temporaryStructuredLocalOverrides carries temporaryStructuredConfigOverrides
// as exec config overrides, plus the read-only permission profile Rust forces
// for the temporary thread unless a custom profile was selected.
func temporaryStructuredLocalOverrides() []string {
	overrides := []string{
		`web_search="disabled"`,
		`default_permissions=":read-only"`,
		`tools.history=false`,
		`tools.notes.enabled=false`,
		`tools.notes.recent="none"`,
	}
	keys := append([]string(nil), temporaryStructuredDisabledFeatures...)
	sort.Strings(keys)
	for _, key := range keys {
		overrides = append(overrides, key+"=false")
	}
	return overrides
}

// temporaryStructuredSchemaFile materializes the structured-output schema for
// exec's --output-schema, which reads a file rather than an in-memory value.
func temporaryStructuredSchemaFile(schema map[string]any) (string, func(), error) {
	if len(schema) == 0 {
		return "", func() {}, nil
	}
	data, err := json.Marshal(schema)
	if err != nil {
		return "", func() {}, err
	}
	file, err := os.CreateTemp("", "codex-structured-*.json")
	if err != nil {
		return "", func() {}, err
	}
	path := file.Name()
	cleanup := func() { _ = os.Remove(path) }
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		cleanup()
		return "", func() {}, err
	}
	if err := file.Close(); err != nil {
		cleanup()
		return "", func() {}, err
	}
	return path, cleanup, nil
}

// startRemoteTemporaryStructuredThread reads the effective configuration and
// starts an isolated ephemeral thread that disables every tool, MCP server, and
// feature the recap does not need (Rust start_temporary_thread).
func startRemoteTemporaryStructuredThread(ctx context.Context, client *remoteAppServerTUIClient, options codextea.RecapThreadOptions) (string, error) {
	cwd := strings.TrimSpace(options.CWD)
	readParams := config.ConfigReadParams{IncludeLayers: false}
	if cwd != "" {
		readParams.CWD = &cwd
	}
	var effective config.ConfigReadResponse
	if err := remoteSessionRequest(ctx, client, appserver.MethodConfigRead, readParams, &effective); err != nil {
		return "", fmt.Errorf("could not read the effective configuration: %w", err)
	}
	customProfile := ""
	if profile := strings.TrimSpace(options.PermissionProfile); profile != "" && !strings.HasPrefix(profile, ":") {
		customProfile = profile
	}
	overrides := temporaryStructuredConfigOverrides()
	if customProfile == "" {
		// Rust #46844: managed permission profiles take precedence over the
		// legacy sandbox override, so a managed `:workspace` default would
		// otherwise start the temporary thread with write access.
		overrides["default_permissions"] = temporaryStructuredReadOnlyPermissionProfile
	}
	if names := mcpServerNamesFromEffectiveConfig(effective.Config); len(names) > 0 {
		servers := make(map[string]any, len(names))
		for _, name := range names {
			servers[name] = map[string]any{"enabled": false}
		}
		overrides["mcp_servers"] = servers
	}
	// Rust #49912: the temporary thread inherits the app server's approval
	// policy instead of forcing `never`, which can contradict managed
	// approval requirements.
	params := appserver.ThreadStartParams{
		Model:         strings.TrimSpace(options.Model),
		ModelProvider: strings.TrimSpace(options.ModelProvider),
		CWD:           cwd,
		Ephemeral:     true,
		Config:        overrides,
		// Rust #66907: temporary structured requests intentionally have no
		// environments, so a local daemon preference must leave the choice unset.
		Environments: []map[string]any{},
	}
	source := strings.TrimSpace(options.ThreadSource)
	if source == "" {
		source = "temporary"
	}
	threadSource := appserver.ThreadSource(source)
	params.ThreadSource = &threadSource
	if customProfile != "" {
		params.Permissions = &customProfile
	} else {
		params.Sandbox = "read-only"
	}
	var started appserver.ThreadStartResponse
	if err := remoteSessionRequest(ctx, client, appserver.MethodThreadStart, params, &started); err != nil {
		return "", err
	}
	if customProfile != "" {
		if started.ActivePermissionProfile == nil || started.ActivePermissionProfile.ID != customProfile {
			return "", fmt.Errorf("temporary structured thread did not preserve permission profile %s", customProfile)
		}
	} else if !temporaryStructuredSandboxIsReadOnly(started.Sandbox) {
		return "", errors.New("temporary structured thread did not start with read-only permissions")
	}
	if started.Thread == nil || strings.TrimSpace(started.Thread.ID) == "" {
		return "", errors.New("temporary structured thread start returned no thread")
	}
	return strings.TrimSpace(started.Thread.ID), nil
}

// runRemoteTemporaryStructuredTurn submits the schema-constrained prompt and
// waits for the turn's assistant message (Rust start_structured_turn +
// collect_structured_response).
func runRemoteTemporaryStructuredTurn(ctx context.Context, client *remoteAppServerTUIClient, threadID string, prompt string, schema map[string]any, effort string) (string, error) {
	params := turn.TurnStartParams{
		ThreadID:     threadID,
		Input:        []turn.TurnUserInput{{Type: temporaryStructuredTextKind, Text: prompt}},
		OutputSchema: schema,
	}
	if value := strings.TrimSpace(effort); value != "" {
		params.Effort = &value
	}
	var started turn.TurnStartResponse
	if err := remoteSessionRequest(ctx, client, appserver.MethodTurnStart, params, &started); err != nil {
		return "", err
	}
	if strings.TrimSpace(started.Turn.ID) == "" {
		return "", errors.New("temporary structured turn start returned no turn")
	}
	return collectRemoteStructuredResponse(ctx, client, started.Turn.ID)
}

// collectRemoteStructuredResponse consumes notifications until the requested
// turn completes, returning its last assistant message.
func collectRemoteStructuredResponse(ctx context.Context, client *remoteAppServerTUIClient, turnID string) (string, error) {
	response := ""
	for {
		message, err := client.readRemoteMessage(ctx)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(message.Method) == "" {
			continue
		}
		if len(message.ID) > 0 {
			// Rust #49912: a hidden structured thread must never prompt, so its
			// tool and user-interaction requests are rejected instead of being
			// answered with the client default.
			_ = client.rejectTemporaryStructuredServerRequest(ctx, message)
			continue
		}
		switch appserver.NotificationMethod(strings.TrimSpace(message.Method)) {
		case appserver.NotificationItemCompleted:
			var payload appserver.ItemCompletedNotification
			if err := json.Unmarshal(message.Params, &payload); err != nil {
				return "", err
			}
			if strings.TrimSpace(payload.TurnID) != strings.TrimSpace(turnID) {
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(remoteTUIAnyString(payload.Item["type"])), temporaryStructuredAgentMessage) {
				continue
			}
			text := strings.TrimSpace(remoteTUIAnyString(payload.Item["text"]))
			if len(text) > temporaryStructuredMaxBytes {
				return "", fmt.Errorf("temporary structured response exceeds %d bytes", temporaryStructuredMaxBytes)
			}
			response = text
		case appserver.NotificationTurnCompleted:
			var payload appserver.TurnCompletedNotification
			if err := json.Unmarshal(message.Params, &payload); err != nil {
				return "", err
			}
			if strings.TrimSpace(payload.Turn.ID) != strings.TrimSpace(turnID) {
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(string(payload.Turn.Status)), string(appserver.TurnStatusCompleted)) {
				return "", fmt.Errorf("temporary structured turn ended with status %s", payload.Turn.Status)
			}
			if response == "" {
				return "", errors.New("temporary structured turn completed without a response")
			}
			return response, nil
		}
	}
}

// Rust #49912: hidden structured threads reject tool and user-interaction
// requests with this app-server error code and message.
const (
	temporaryStructuredRejectionCode    = -32000
	temporaryStructuredRejectionMessage = "temporary structured threads cannot request tools or user interaction"
)

// rejectTemporaryStructuredServerRequest answers a server-initiated request on
// the recap's hidden thread with the Rust #49912 error, so tool and
// user-interaction requests fail fast instead of prompting for a thread the
// user cannot see.
func (c *remoteAppServerTUIClient) rejectTemporaryStructuredServerRequest(ctx context.Context, message remoteAppServerMessage) error {
	var id appserver.RequestID
	if err := json.Unmarshal(message.ID, &id); err != nil {
		return err
	}
	return c.writeJSON(ctx, appserver.ErrorResponse(id, temporaryStructuredRejectionCode, temporaryStructuredRejectionMessage, nil))
}

// unsubscribeRemoteTemporaryThread makes a bounded best-effort attempt to detach
// the ephemeral thread (Rust unsubscribe_temporary_thread).
func unsubscribeRemoteTemporaryThread(client *remoteAppServerTUIClient, threadID string) {
	if client == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), temporaryStructuredTurnTimeout)
	defer cancel()
	var response appserver.ThreadUnsubscribeResponse
	_ = remoteSessionRequest(ctx, client, appserver.MethodThreadUnsubscribe, appserver.ThreadUnsubscribeParams{ThreadID: threadID}, &response)
}

// mcpServerNamesFromEffectiveConfig lists the MCP servers the effective config
// would enable, so the temporary thread can disable each by name.
func mcpServerNamesFromEffectiveConfig(effective map[string]any) []string {
	servers, ok := effective["mcp_servers"].(map[string]any)
	if !ok {
		return nil
	}
	names := make([]string, 0, len(servers))
	for name := range servers {
		if strings.TrimSpace(name) != "" {
			names = append(names, name)
		}
	}
	return names
}

// temporaryStructuredConfigOverrides disables every feature, tool, and extension
// the isolated recap turn must not reach (Rust start_temporary_thread).
func temporaryStructuredConfigOverrides() map[string]any {
	overrides := map[string]any{
		"web_search":          "disabled",
		"tools.history":       false,
		"tools.notes.enabled": false,
		"tools.notes.recent":  "none",
	}
	for _, key := range temporaryStructuredDisabledFeatures {
		overrides[key] = false
	}
	return overrides
}

// temporaryStructuredSandboxIsReadOnly reports whether the started thread's
// effective sandbox is read-only. An omitted sandbox defaults to read-only in
// the app-server response, so a missing value is accepted (Rust #46844).
func temporaryStructuredSandboxIsReadOnly(value any) bool {
	if value == nil {
		return true
	}
	data, err := json.Marshal(value)
	if err != nil {
		return false
	}
	var policy sandbox.SandboxPolicy
	if err := json.Unmarshal(data, &policy); err != nil {
		return false
	}
	return policy.Kind == sandbox.SandboxReadOnly
}

var temporaryStructuredDisabledFeatures = []string{
	"features.apps",
	"features.code_mode",
	"features.code_mode_only",
	"features.context_management",
	"features.current_time_reminder",
	"features.deferred_executor",
	"features.enable_fanout",
	"features.goals",
	"features.hooks",
	"features.image_generation",
	"features.memories",
	"features.multi_agent",
	"features.multi_agent_v2",
	"features.plugins",
	"features.request_permissions_tool",
	"features.shell_snapshot",
	"features.shell_tool",
	"features.standalone_web_search",
	"features.token_budget",
	"features.tool_suggest",
	"features.unified_exec",
	"features.view_image",
	"orchestrator.skills.enabled",
	"skills.include_instructions",
	"tools.experimental_request_user_input.enabled",
	"tools.update_plan.enabled",
}
