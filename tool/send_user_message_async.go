package tool

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	codexctx "codex_go/context"
)

// DefaultSendUserMessageAsyncToolName is the tool key the app-server runtime
// uses to recognize async user message completions (#39319).
const DefaultSendUserMessageAsyncToolName = "send_user_message_async"

// DefaultSendMessageToUserAsyncToolName is the free-form async message tool
// added by Rust #42354; model catalogs opt in through
// experimental_supported_tools exactly matching this name.
const DefaultSendMessageToUserAsyncToolName = "send_message_to_user_async"

// defaultSendUserMessageAsyncDescription is the built-in tool description used
// when the model catalog does not supply a model-owned description (#41461).
const defaultSendUserMessageAsyncDescription = "Send a concise message that needs the user's attention during ongoing work. The tool returns immediately without ending the turn or waiting for a reply; any reply arrives asynchronously as a new user message. Use this tool to ask for missing information, preferences, constraints, clarification, or approval; report a critical blocker or a finding that may change the task's direction; or answer a user question or status request received while work is still in progress. Use this tool when a message needs the user's immediate attention; use commentary for routine progress and intermediate context. Use clear formatting, such as bolding questions, to make requests easy to notice and answer."

// defaultSendMessageToUserAsyncDescription is the built-in free-form tool
// description from Rust #42354 send_message_to_user_async.rs.
const defaultSendMessageToUserAsyncDescription = "Send a concise message that needs the user's attention during ongoing work. The tool returns immediately without ending the turn or waiting for a reply; any reply arrives asynchronously as a new user message. Use this tool to report a critical blocker or a finding that may change the task's direction, or to answer a user question or status request received while work is still in progress. Use this tool when a message needs the user's immediate attention; use commentary for routine progress and intermediate context. Use clear formatting, such as bolding questions, to make requests easy to notice and answer."

// SendUserMessageAsyncHandler mirrors Rust
// core/src/tools/handlers/send_user_message_async.rs (#39319/#39601): the
// model can send a concise, user-visible update or blocking question without
// ending the turn. The handler is DirectModelOnly so it stays out of code
// mode; the runtime emits the supplied text as an asynchronous agent message
// and the tool returns immediately. ToolName overrides the registered name so
// the same executor backs the free-form send_message_to_user_async tool
// (#42354) while preserving the legacy key.
type SendUserMessageAsyncHandler struct {
	// ToolName, when set, overrides the legacy tool key.
	ToolName string
	// EmitAsyncMessage, when set, lets the app-server runtime emit the
	// message item. The tool surface stays testable without the runtime.
	EmitAsyncMessage func(message string)
	// Description overrides the built-in tool description from the model
	// catalog (#41461). A non-nil value (including an empty string) replaces
	// the built-in description; nil falls back to it.
	Description *string
	// Parameters overrides the bundled parameter schema from the model catalog
	// (Rust #65401). A missing, invalid or non-object schema keeps the bundled
	// one.
	Parameters *string
}

// NewSendMessageToUserAsyncHandler returns the free-form async message
// executor registered under the Rust #42354 tool key.
func NewSendMessageToUserAsyncHandler(emit func(message string)) *SendUserMessageAsyncHandler {
	return &SendUserMessageAsyncHandler{
		ToolName:         DefaultSendMessageToUserAsyncToolName,
		EmitAsyncMessage: emit,
	}
}

type sendUserMessageAsyncArgs struct {
	Message string `json:"message"`
}

func (h *SendUserMessageAsyncHandler) Spec() Spec {
	return Spec{
		Name:        h.toolName(),
		Description: sendUserMessageAsyncDescription(h.toolName(), h.Description),
		InputSchema: sendMessageToUserAsyncInputSchema(h.toolName(), h.Parameters),
		Exposure:    ExposureDirectModelOnly,
	}
}

// sendMessageToUserAsyncInputSchema uses the catalog schema when it parses into
// an object schema, and keeps the bundled parameters otherwise (Rust #65401).
func sendMessageToUserAsyncInputSchema(toolName ToolName, override *string) map[string]any {
	if override != nil {
		if schema, err := catalogParametersParse(*override); err == nil {
			return schema
		} else {
			slog.Warn(
				"Invalid catalog tool parameters; using bundled parameters",
				"tool", toolName.Key(),
				"reason", err,
			)
		}
	}
	return sendMessageToUserAsyncBundledSchema(toolName)
}

// sendMessageToUserAsyncBundledSchema mirrors the bundled parameters of the
// handler a name came from. Rust #42354's freeform tool asks for a question or
// an update; the legacy #41461 tool only asks questions.
func sendMessageToUserAsyncBundledSchema(toolName ToolName) map[string]any {
	messageDescription := "The concise question to send to the user."
	if toolName == PlainName(DefaultSendMessageToUserAsyncToolName) {
		messageDescription = "The concise question or update to send to the user."
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"message": map[string]any{
				"type":        "string",
				"description": messageDescription,
			},
		},
		"required":             []string{"message"},
		"additionalProperties": false,
	}
}

func (h *SendUserMessageAsyncHandler) toolName() ToolName {
	if h == nil || h.ToolName == "" {
		return PlainName(DefaultSendUserMessageAsyncToolName)
	}
	return PlainName(h.ToolName)
}

func sendUserMessageAsyncDescription(toolName ToolName, override *string) string {
	if override != nil {
		return *override
	}
	if toolName == PlainName(DefaultSendMessageToUserAsyncToolName) {
		return defaultSendMessageToUserAsyncDescription
	}
	return defaultSendUserMessageAsyncDescription
}

func (h *SendUserMessageAsyncHandler) Execute(ctx context.Context, invocation *Invocation) (*Output, error) {
	_ = ctx
	if invocation == nil {
		return nil, fmt.Errorf("%s handler received unsupported payload", h.toolName())
	}
	var args sendUserMessageAsyncArgs
	if err := invocation.DecodeArguments(&args); err != nil {
		return nil, err
	}
	message := strings.TrimSpace(args.Message)
	if message == "" {
		return nil, RespondToModel("message must not be empty")
	}
	if h.EmitAsyncMessage != nil {
		h.EmitAsyncMessage(message)
	}
	output := &Output{
		Success: true,
		Body:    `{"accepted":true}`,
		Data: map[string]any{
			"accepted": true,
			"async_message": map[string]any{
				"message":  message,
				"delivery": "async",
			},
		},
	}
	// Rust #66314: a successful built-in delivery keeps the text the user saw so
	// a later reply ("Yes") still has its question in the Guardian transcript.
	// Only the free-form built-in is trusted for this; the legacy question tool
	// and any external tool that reuses the name never record delivery evidence.
	if h.toolName() == PlainName(DefaultSendMessageToUserAsyncToolName) {
		bounded, _ := codexctx.GuardianTruncateText(message, guardianDeliveredAssistantMessageTokens)
		output.DeliveredAssistantMessage = bounded
	}
	return output, nil
}
