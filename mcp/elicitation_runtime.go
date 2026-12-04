package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
)

type MCPElicitationAction string

const (
	MCPElicitationActionAccept  MCPElicitationAction = "accept"
	MCPElicitationActionDecline MCPElicitationAction = "decline"
	MCPElicitationActionCancel  MCPElicitationAction = "cancel"
)

type MCPElicitationRequest struct {
	ServerName      string          `json:"serverName"`
	ThreadID        string          `json:"threadId,omitempty"`
	TurnID          string          `json:"turnId,omitempty"`
	Method          string          `json:"method"`
	ID              json.RawMessage `json:"id,omitempty"`
	Message         string          `json:"message,omitempty"`
	RequestedSchema any             `json:"requestedSchema,omitempty"`
	// Mode is the OpenAI elicitation's kind when the request arrived on the
	// umbrella `openai/elicitation/create` method (Rust's payload mode).
	Mode string `json:"-"`
	// Title / Description / Challenge carry an `openai/userVerification`
	// elicitation's fields (Rust's Elicitation::UserVerification).
	Title         string `json:"title,omitempty"`
	Description   string `json:"description,omitempty"`
	Challenge     string `json:"challenge,omitempty"`
	URL           string `json:"url,omitempty"`
	ElicitationID string `json:"elicitationId,omitempty"`
	Meta          any    `json:"_meta,omitempty"`
	// Traceparent carries the callback's W3C parent when its `_meta` named one.
	// Rust #65254 keeps it out of the approval payload and off every user prompt,
	// so it is never marshalled with the request.
	Traceparent string `json:"-"`
}

type MCPElicitationResponse struct {
	Action  MCPElicitationAction `json:"action"`
	Content any                  `json:"content,omitempty"`
	Meta    any                  `json:"_meta,omitempty"`
}

type MCPElicitationHandler interface {
	HandleMCPElicitation(ctx context.Context, request *MCPElicitationRequest) (*MCPElicitationResponse, error)
}

type MCPElicitationHandlerFunc func(ctx context.Context, request *MCPElicitationRequest) (*MCPElicitationResponse, error)

func (f MCPElicitationHandlerFunc) HandleMCPElicitation(ctx context.Context, request *MCPElicitationRequest) (*MCPElicitationResponse, error) {
	if f == nil {
		return nil, nil
	}
	return f(ctx, request)
}

func mcpElicitationResult(ctx context.Context, serverName string, handler MCPElicitationHandler, method string, id json.RawMessage, params json.RawMessage) any {
	request := parseMCPElicitationRequest(serverName, method, id, params)
	userVerification := IsUserVerificationElicitation(request)
	// A cancelled request answers `cancel` for every elicitation kind rather
	// than waiting on a response that will never be used (Rust #44238).
	if mcpContextCancelled(ctx) {
		if userVerification {
			return mcpUserVerificationCancel(UserVerificationReasonInterrupted)
		}
		return &MCPElicitationResponse{Action: MCPElicitationActionCancel}
	}
	request.ThreadID, request.TurnID = mcpElicitationContextFromContext(ctx)
	// Rust #65254: strip the transport tracing fields before the metadata reaches
	// approval handling or a user prompt, and keep the parent for verification.
	request.Traceparent = request.TakeTraceparent()
	if handler == nil {
		if userVerification {
			return mcpUserVerificationCancel(UserVerificationReasonApprovalUnavailable)
		}
		return &MCPElicitationResponse{Action: MCPElicitationActionCancel}
	}
	response, err := handler.HandleMCPElicitation(ctx, request)
	if mcpContextCancelled(ctx) {
		// The handler raced the cancellation; the caller no longer wants the
		// answer, so report cancellation instead of a late accept/decline.
		if userVerification {
			return mcpUserVerificationCancel(UserVerificationReasonInterrupted)
		}
		return &MCPElicitationResponse{Action: MCPElicitationActionCancel}
	}
	if err != nil {
		if userVerification {
			return mcpUserVerificationCancel(UserVerificationReasonResponseError)
		}
		return &MCPElicitationResponse{
			Action: MCPElicitationActionDecline,
			Meta:   map[string]any{"message": err.Error()},
		}
	}
	if userVerification {
		return NormalizeUserVerificationResponse(response)
	}
	return normalizeMCPElicitationResponse(response)
}

// TakeTraceparent removes `traceparent` and `tracestate` from the elicitation
// metadata and returns the parent when it was a string (Rust #65254
// `Elicitation::take_traceparent`). Every other metadata entry is preserved for
// the form and URL prompts, and non-object metadata has no transport fields.
func (r *MCPElicitationRequest) TakeTraceparent() string {
	if r == nil {
		return ""
	}
	meta, ok := r.Meta.(map[string]any)
	if !ok {
		return ""
	}
	delete(meta, "tracestate")
	parent, ok := meta["traceparent"].(string)
	delete(meta, "traceparent")
	if !ok {
		return ""
	}
	return parent
}

func parseMCPElicitationRequest(serverName string, method string, id json.RawMessage, params json.RawMessage) *MCPElicitationRequest {
	request := &MCPElicitationRequest{
		ServerName: strings.TrimSpace(serverName),
		Method:     strings.TrimSpace(method),
		ID:         append(json.RawMessage(nil), id...),
	}
	raw, ok := decodeMCPElicitationObject(params)
	if !ok {
		return request
	}
	request.Message = stringFromAnyMap(raw, "message")
	// The OpenAI elicitation arrives on the umbrella method
	// `openai/elicitation/create` with its kind in the payload's mode.
	request.Mode = stringFromAnyMap(raw, "mode")
	if request.Mode == "" && request.Method == UserVerificationMode {
		request.Mode = request.Method
	}
	request.Title = stringFromAnyMap(raw, "title")
	request.Description = stringFromAnyMap(raw, "description")
	request.Challenge = stringFromAnyMap(raw, "challenge")
	request.URL = stringFromAnyMap(raw, "url")
	request.ElicitationID = stringFromAnyMap(raw, "elicitationId")
	if request.ElicitationID == "" {
		request.ElicitationID = stringFromAnyMap(raw, "elicitation_id")
	}
	if value, ok := raw["requestedSchema"]; ok {
		request.RequestedSchema = cloneMCPElicitationValue(value)
	} else if value, ok := raw["requested_schema"]; ok {
		request.RequestedSchema = cloneMCPElicitationValue(value)
	}
	if value, ok := raw["_meta"]; ok {
		request.Meta = cloneMCPElicitationValue(value)
	} else if value, ok := raw["meta"]; ok {
		request.Meta = cloneMCPElicitationValue(value)
	}
	if IsUserVerificationElicitation(request) {
		// Rust restore_context_meta (#46952) drops the transport progress token
		// from user-verification metadata before forwarding it to clients.
		request.Meta = userVerificationMetaWithoutProgressToken(request.Meta)
	}
	return request
}

// decodeMCPElicitationObject decodes one elicitation payload with exact numeric
// tokens. A form bound or default is a JSON number on the wire, so decoding
// into float64 would round a large integer such as 9007199254740993 and let the
// form reject its own bound (Rust #65600 keeps these values as exact numbers).
func decodeMCPElicitationObject(params json.RawMessage) (map[string]any, bool) {
	if len(bytes.TrimSpace(params)) == 0 {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(params))
	decoder.UseNumber()
	var raw map[string]any
	if err := decoder.Decode(&raw); err != nil || raw == nil {
		return nil, false
	}
	return raw, true
}

// cloneMCPElicitationValue deep-copies a decoded elicitation value without
// losing numeric precision: every number keeps its original token.
func cloneMCPElicitationValue(value any) any {
	data, err := json.Marshal(value)
	if err != nil {
		return value
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var cloned any
	if err := decoder.Decode(&cloned); err != nil {
		return value
	}
	return cloned
}

func userVerificationMetaWithoutProgressToken(meta any) any {
	object, ok := meta.(map[string]any)
	if !ok {
		return meta
	}
	stripped := make(map[string]any, len(object))
	for key, value := range object {
		if key == "progressToken" || key == "progress_token" {
			continue
		}
		stripped[key] = value
	}
	return stripped
}

type mcpElicitationContextKey struct{}

type mcpElicitationContextValue struct {
	ThreadID string
	TurnID   string
	ItemID   string
	Roots    []MCPRoot
}

func contextWithMCPElicitationContext(ctx context.Context, threadID string, turnID string) context.Context {
	return contextWithMCPClientContext(ctx, threadID, turnID, "")
}

func contextWithMCPClientContext(ctx context.Context, threadID string, turnID string, itemID string) context.Context {
	return contextWithMCPClientContextAndRoots(ctx, threadID, turnID, itemID, nil)
}

func contextWithMCPClientContextAndRoots(ctx context.Context, threadID string, turnID string, itemID string, roots []MCPRoot) context.Context {
	threadID = strings.TrimSpace(threadID)
	turnID = strings.TrimSpace(turnID)
	itemID = strings.TrimSpace(itemID)
	clonedRoots := cloneMCPRoots(roots)
	if threadID == "" && turnID == "" && itemID == "" && len(clonedRoots) == 0 {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, mcpElicitationContextKey{}, &mcpElicitationContextValue{ThreadID: threadID, TurnID: turnID, ItemID: itemID, Roots: clonedRoots})
}

func mcpElicitationContextFromContext(ctx context.Context) (string, string) {
	threadID, turnID, _ := mcpClientContextFromContext(ctx)
	return threadID, turnID
}

func mcpClientContextFromContext(ctx context.Context) (string, string, string) {
	if ctx == nil {
		return "", "", ""
	}
	value, ok := ctx.Value(mcpElicitationContextKey{}).(*mcpElicitationContextValue)
	if !ok || value == nil {
		return "", "", ""
	}
	return value.ThreadID, value.TurnID, value.ItemID
}

func mcpRootsFromContext(ctx context.Context) []MCPRoot {
	if ctx == nil {
		return []MCPRoot{}
	}
	value, ok := ctx.Value(mcpElicitationContextKey{}).(*mcpElicitationContextValue)
	if !ok || value == nil {
		return []MCPRoot{}
	}
	roots := cloneMCPRoots(value.Roots)
	if roots == nil {
		return []MCPRoot{}
	}
	return roots
}

func normalizeMCPElicitationResponse(response *MCPElicitationResponse) *MCPElicitationResponse {
	if response == nil {
		return &MCPElicitationResponse{Action: MCPElicitationActionCancel}
	}
	out := &MCPElicitationResponse{
		Action:  response.Action,
		Content: cloneJSONValue(response.Content),
		Meta:    cloneJSONValue(response.Meta),
	}
	switch out.Action {
	case MCPElicitationActionAccept, MCPElicitationActionDecline, MCPElicitationActionCancel:
	default:
		out.Action = MCPElicitationActionCancel
	}
	return out
}
