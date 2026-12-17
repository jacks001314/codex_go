package turn

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"codex_go/jsonschema"
	"codex_go/tool"
)

const dynamicToolServerRequestMethod = "item/tool/call"
const remoteImageURLError = "remote image URLs are not supported; use an inline data URL instead"
const dynamicToolSearchSourceName = "Dynamic tools"

// dynamicToolCancelledMessage is the terminal error a dynamic tool reports when
// its invocation is cancelled before a response arrives (Rust #51556:
// "dynamic tool call was cancelled before receiving a response"). The call still
// settles with a failed item instead of being dropped.
const dynamicToolCancelledMessage = "dynamic tool call was cancelled before receiving a response"

type DynamicToolCaller interface {
	Request(ctx context.Context, method string, params any, target any) error
}

type DynamicToolRegistryOptions struct {
	Caller    DynamicToolCaller
	ThreadID  string
	TurnID    string
	Tools     []DynamicToolSpec
	Now       func() time.Time
	EnableAll bool
}

type dynamicToolEntry struct {
	namespace *DynamicToolNamespaceSpec
	function  *DynamicToolFunctionSpec
}

// dynamicToolEntries flattens a catalog into registrable tools, treating a
// namespace's members as individual tools (Rust #57553 registers the same
// entries for replacement as for thread start).
func dynamicToolEntries(tools []DynamicToolSpec) []dynamicToolEntry {
	var entries []dynamicToolEntry
	for i := range tools {
		spec := &tools[i]
		if spec.Namespace != nil || strings.EqualFold(spec.Type, "namespace") {
			namespace := spec.Namespace
			if namespace == nil {
				namespace = &DynamicToolNamespaceSpec{Name: spec.Name, Description: spec.Description, Tools: spec.Tools}
			}
			for j := range namespace.Tools {
				entries = append(entries, dynamicToolEntry{namespace: namespace, function: &namespace.Tools[j]})
			}
			continue
		}
		function := spec.Function
		if function == nil {
			function = &DynamicToolFunctionSpec{
				Name:         spec.Name,
				Description:  spec.Description,
				InputSchema:  spec.InputSchema,
				DeferLoading: spec.DeferLoading,
			}
		}
		entries = append(entries, dynamicToolEntry{function: function})
	}
	return entries
}

type DynamicToolCallParams struct {
	SupportedResultFormat *DynamicToolResultFormat `json:"supportedResultFormat,omitempty"`
	ThreadID              string                   `json:"threadId"`
	TurnID                string                   `json:"turnId"`
	CallID                string                   `json:"callId"`
	Namespace             any                      `json:"namespace"`
	Tool                  string                   `json:"tool"`
	Arguments             any                      `json:"arguments"`
}

type DynamicToolResultFormat string

const DynamicToolResultFormatStructuredContent DynamicToolResultFormat = "structuredContent"

type DynamicToolCallResponse struct {
	ContentItems      []DynamicToolCallOutputContentItem `json:"contentItems,omitempty"`
	StructuredContent any                                `json:"structuredContent,omitempty"`
	ErrorMessage      string                             `json:"errorMessage,omitempty"`
	Success           bool                               `json:"success"`
	resultKind        dynamicToolResultKind
}

type dynamicToolResultKind uint8

const (
	dynamicToolResultContentItems dynamicToolResultKind = iota + 1
	dynamicToolResultStructuredContent
	dynamicToolResultError
)

func (r *DynamicToolCallResponse) UnmarshalJSON(data []byte) error {
	var wire struct {
		Success bool `json:"success"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	_, hasContentItems := fields["contentItems"]
	_, hasStructuredContent := fields["structuredContent"]
	_, hasErrorMessage := fields["errorMessage"]
	if countTrue(hasContentItems, hasStructuredContent, hasErrorMessage) != 1 {
		return fmt.Errorf("expected exactly one of contentItems, structuredContent or errorMessage")
	}
	*r = DynamicToolCallResponse{Success: wire.Success}
	switch {
	case hasContentItems:
		r.resultKind = dynamicToolResultContentItems
		if string(fields["contentItems"]) == "null" {
			return nil
		}
		return json.Unmarshal(fields["contentItems"], &r.ContentItems)
	case hasStructuredContent:
		r.resultKind = dynamicToolResultStructuredContent
		return json.Unmarshal(fields["structuredContent"], &r.StructuredContent)
	default:
		if r.Success {
			return fmt.Errorf("a dynamic tool error requires success: false")
		}
		r.resultKind = dynamicToolResultError
		return json.Unmarshal(fields["errorMessage"], &r.ErrorMessage)
	}
}

func countTrue(values ...bool) int {
	count := 0
	for _, value := range values {
		if value {
			count++
		}
	}
	return count
}

type DynamicToolCallOutputContentItem struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"imageUrl,omitempty"`
	// FileID is the uploaded-file form of an image output (Rust #45794): a
	// dynamic tool may reference a file instead of inlining a data URL.
	FileID   string `json:"fileId,omitempty"`
	AudioURL string `json:"audioUrl,omitempty"`
}

func RegisterDynamicToolHandlers(registry *tool.Registry, options *DynamicToolRegistryOptions) error {
	if registry == nil || options == nil || len(options.Tools) == 0 {
		return nil
	}
	if err := ValidateDynamicTools(options.Tools); err != nil {
		return err
	}
	for i := range options.Tools {
		spec := &options.Tools[i]
		if spec.Namespace != nil || strings.EqualFold(spec.Type, "namespace") {
			namespace := spec.Namespace
			if namespace == nil {
				namespace = &DynamicToolNamespaceSpec{Name: spec.Name, Description: spec.Description, Tools: spec.Tools}
			}
			for j := range namespace.Tools {
				if err := registerDynamicToolHandler(registry, options, namespace, &namespace.Tools[j]); err != nil {
					return err
				}
			}
			continue
		}
		function := spec.Function
		if function == nil {
			function = &DynamicToolFunctionSpec{
				Name:         spec.Name,
				Description:  spec.Description,
				InputSchema:  spec.InputSchema,
				DeferLoading: spec.DeferLoading,
			}
		}
		if err := registerDynamicToolHandler(registry, options, nil, function); err != nil {
			return err
		}
	}
	return nil
}

func registerDynamicToolHandler(registry *tool.Registry, options *DynamicToolRegistryOptions, namespace *DynamicToolNamespaceSpec, function *DynamicToolFunctionSpec) error {
	executor, _, err := newDynamicToolExecutor(options, namespace, function)
	if err != nil || executor == nil {
		return err
	}
	_, err = registry.RegisterExternal(executor)
	return err
}

// newDynamicToolExecutor builds the executor and model-visible spec for one
// dynamic tool. Replacement uses it to publish a new catalog without rebuilding
// the turn's router (Rust #57553).
func newDynamicToolExecutor(options *DynamicToolRegistryOptions, namespace *DynamicToolNamespaceSpec, function *DynamicToolFunctionSpec) (*dynamicToolExecutor, tool.Spec, error) {
	if options == nil {
		options = &DynamicToolRegistryOptions{}
	}
	if function == nil {
		return nil, tool.Spec{}, nil
	}
	name := tool.PlainName(function.Name)
	if namespace != nil {
		name = tool.NamespacedName(namespace.Name, function.Name)
	}
	inputSchema, inferredTypes, schemaHints, ok := dynamicToolInputSchemaWithCodeModeHints(function.InputSchema)
	if !ok {
		return nil, tool.Spec{}, fmt.Errorf("%w: dynamic tool input schema is not an object: %s", ErrInvalidTurnRequest, function.Name)
	}
	exposure := tool.ExposureModelVisible
	if function.DeferLoading {
		exposure = tool.ExposureDiscoverable
	}
	spec := tool.Spec{
		Name:                     name,
		Description:              function.Description,
		InputSchema:              inputSchema,
		InputSchemaInferredTypes: inferredTypes,
		CodeModeSchemaHints:      schemaHints,
		OutputSchema:             dynamicToolOutputSchema(function.OutputSchema),
		Exposure:                 exposure,
		ThirdParty:               true,
		// Rust DynamicToolHandler overrides `supports_parallel_tool_calls` with
		// true (#54654): dynamic tool calls stay independent while waiting for
		// client responses, so one pending call does not block another from
		// reaching the client (code mode can issue them with `Promise.all`).
		Parallel: true,
		// Rust DynamicToolHandler overrides `finishes_on_cancellation` (#51556):
		// the handler observes the invocation's cancellation token and publishes
		// its own terminal item, so dispatch lets it finish.
		FinishesOnCancellation: true,
		NamespaceDescription:   dynamicToolNamespaceDescription(namespace),
		Search: &tool.SearchInfo{
			Source: &tool.SearchSourceInfo{
				Name:        dynamicToolSearchSourceName,
				Description: "Tools provided by the current Codex thread.",
			},
		},
	}
	return &dynamicToolExecutor{
		spec:      spec,
		caller:    options.Caller,
		threadID:  strings.TrimSpace(options.ThreadID),
		turnID:    strings.TrimSpace(options.TurnID),
		namespace: dynamicToolNamespaceName(namespace),
		tool:      function.Name,
		now:       options.Now,
	}, spec, nil
}

type dynamicToolExecutor struct {
	spec      tool.Spec
	caller    DynamicToolCaller
	threadID  string
	turnID    string
	namespace *string
	tool      string
	now       func() time.Time
}

func (e *dynamicToolExecutor) Spec() tool.Spec {
	if e == nil {
		return tool.Spec{}
	}
	return e.spec
}

func (e *dynamicToolExecutor) Execute(ctx context.Context, invocation *tool.Invocation) (*tool.Output, error) {
	if e == nil || invocation == nil {
		return nil, fmt.Errorf("%w: dynamic tool invocation is nil", tool.ErrToolInvalidCall)
	}
	if invocation.Payload.Kind != tool.PayloadFunction {
		return nil, tool.RespondToModel("dynamic tool handler received unsupported payload")
	}
	if e.caller == nil {
		return nil, tool.RespondToModel("dynamic tool request sink is not configured")
	}
	arguments := dynamicToolArguments(invocation.Payload.Arguments)
	started := e.timeNow()
	// Rust #51556: a call cancelled before the request is sent (including before
	// dispatch admission) settles with a failed item instead of hanging.
	if ctx != nil && ctx.Err() != nil {
		return e.fallbackOutput(invocation, arguments, started, dynamicToolCancelledMessage), nil
	}
	params := &DynamicToolCallParams{
		SupportedResultFormat: dynamicToolResultFormatPointer(DynamicToolResultFormatStructuredContent),
		ThreadID:              e.threadID,
		TurnID:                e.turnID,
		CallID:                invocation.CallID,
		Namespace:             e.namespace,
		Tool:                  e.tool,
		Arguments:             arguments,
	}
	response, err := requestDynamicToolResponse(ctx, e.caller, params)
	if err != nil {
		// Rust #51556: a request aborted by cancellation is reported with the
		// cancellation message so it is distinguishable from a generic failure.
		message := "dynamic tool request failed"
		if ctx != nil && ctx.Err() != nil {
			message = dynamicToolCancelledMessage
		}
		return e.fallbackOutput(invocation, arguments, started, message), nil
	}
	// Rust #51556: once the turn is cancelled, a response that arrives late must
	// not be fed back into the model context.
	if ctx != nil && ctx.Err() != nil {
		return e.fallbackOutput(invocation, arguments, started, dynamicToolCancelledMessage), nil
	}
	if response.resultKind == dynamicToolResultStructuredContent || response.StructuredContent != nil {
		return e.structuredOutput(invocation, arguments, started, response.StructuredContent, response.Success), nil
	}
	if response.resultKind == dynamicToolResultError || response.ErrorMessage != "" {
		message := response.ErrorMessage
		if strings.TrimSpace(message) == "" {
			message = "dynamic tool response was invalid"
		}
		return e.structuredErrorOutput(invocation, arguments, started, message), nil
	}
	var valid bool
	response.ContentItems, valid = normalizeDynamicToolContentItems(response.ContentItems)
	if !valid {
		response.Success = false
	}
	body := dynamicToolContentItemsText(response.ContentItems)
	if body == "" && !response.Success {
		body = "dynamic tool response was invalid"
		response.ContentItems = []DynamicToolCallOutputContentItem{{Type: "inputText", Text: body}}
	}
	return &tool.Output{
		CallID:      invocation.CallID,
		ToolName:    invocation.ToolName,
		Success:     response.Success,
		Body:        body,
		Data:        e.outputData(arguments, response.ContentItems, response.Success, started),
		CompletedAt: e.timeNow(),
	}, nil
}

func dynamicToolResultFormatPointer(value DynamicToolResultFormat) *DynamicToolResultFormat {
	return &value
}

func (e *dynamicToolExecutor) structuredOutput(invocation *tool.Invocation, arguments any, started time.Time, structured any, success bool) *tool.Output {
	encoded, err := json.Marshal(structured)
	if err != nil {
		return e.structuredErrorOutput(invocation, arguments, started, "dynamic tool response was invalid")
	}
	text := string(encoded)
	item := DynamicToolCallOutputContentItem{Type: "inputText", Text: text}
	data := e.outputData(arguments, []DynamicToolCallOutputContentItem{item}, success, started)
	data["structuredContent"] = structured
	return &tool.Output{
		CallID:      invocation.CallID,
		ToolName:    invocation.ToolName,
		Success:     success,
		Body:        text,
		Data:        data,
		CompletedAt: e.timeNow(),
		// Rust #63540: a dynamic tool that declares the structured-content
		// result format returns an MCP call result to Code Mode.
		CodeModeResultFormat: tool.CodeModeToolResultFormatMCPCallToolResult,
		ResultBodySource: &tool.ResultBodySource{
			Content:           []any{map[string]any{"type": "text", "text": text}},
			StructuredContent: structured,
			IsError:           !success,
		},
	}
}

func (e *dynamicToolExecutor) structuredErrorOutput(invocation *tool.Invocation, arguments any, started time.Time, message string) *tool.Output {
	item := DynamicToolCallOutputContentItem{Type: "inputText", Text: message}
	data := e.outputData(arguments, []DynamicToolCallOutputContentItem{item}, false, started)
	data["errorMessage"] = message
	return &tool.Output{
		CallID:      invocation.CallID,
		ToolName:    invocation.ToolName,
		Success:     false,
		Body:        message,
		Error:       message,
		Data:        data,
		CompletedAt: e.timeNow(),
		ResultBodySource: &tool.ResultBodySource{
			Content: []any{map[string]any{"type": "text", "text": message}},
			IsError: true,
		},
	}
}

// dynamicToolResponseResult carries the outcome of a dynamic tool request so the
// waiter can abandon it as soon as the turn is cancelled.
type dynamicToolResponseResult struct {
	response DynamicToolCallResponse
	err      error
}

// requestDynamicToolResponse waits for a dynamic tool response while honouring
// cancellation. Rust #51556 requires cancellation to win the race: a caller that
// writes a successful response after the context is done must not be observed.
func requestDynamicToolResponse(
	ctx context.Context,
	caller DynamicToolCaller,
	params *DynamicToolCallParams,
) (DynamicToolCallResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return DynamicToolCallResponse{}, context.Canceled
	}
	done := make(chan dynamicToolResponseResult, 1)
	go func() {
		var response DynamicToolCallResponse
		err := caller.Request(ctx, dynamicToolServerRequestMethod, params, &response)
		done <- dynamicToolResponseResult{response: response, err: err}
	}()
	select {
	case <-ctx.Done():
		return DynamicToolCallResponse{}, context.Canceled
	case result := <-done:
		if ctx.Err() != nil {
			return DynamicToolCallResponse{}, context.Canceled
		}
		return result.response, result.err
	}
}

func (e *dynamicToolExecutor) fallbackOutput(invocation *tool.Invocation, arguments any, started time.Time, message string) *tool.Output {
	if strings.TrimSpace(message) == "" {
		message = "dynamic tool request failed"
	}
	items := []DynamicToolCallOutputContentItem{{Type: "inputText", Text: message}}
	return &tool.Output{
		CallID:      invocation.CallID,
		ToolName:    invocation.ToolName,
		Success:     false,
		Body:        message,
		Error:       message,
		Data:        e.outputData(arguments, items, false, started),
		CompletedAt: e.timeNow(),
	}
}

func (e *dynamicToolExecutor) outputData(arguments any, contentItems []DynamicToolCallOutputContentItem, success bool, started time.Time) map[string]any {
	data := map[string]any{
		"dynamicToolCall": true,
		"namespace":       e.namespace,
		"tool":            e.tool,
		"arguments":       arguments,
		"contentItems":    dynamicToolContentItemsAny(contentItems),
		"content_items":   dynamicToolModelContentItemsAny(contentItems),
		"success":         success,
	}
	if !started.IsZero() {
		data["durationMs"] = e.timeNow().Sub(started).Milliseconds()
		data["duration_ms"] = data["durationMs"]
	}
	return data
}

func (e *dynamicToolExecutor) timeNow() time.Time {
	if e != nil && e.now != nil {
		return e.now().UTC()
	}
	return time.Now().UTC()
}

func dynamicToolInputSchema(value any) (map[string]any, bool) {
	schema, _, _, ok := dynamicToolInputSchemaWithCodeModeHints(value)
	return schema, ok
}

func dynamicToolInputSchemaWithInferredTypes(value any) (map[string]any, []string, bool) {
	schema, inferred, _, ok := dynamicToolInputSchemaWithCodeModeHints(value)
	return schema, inferred, ok
}

// dynamicToolOutputSchema converts a dynamic tool's declared result schema
// into the Code Mode output type (Rust #66371). Code Mode renders object
// schemas, so a value that is not an object is dropped rather than rejected: Rust
// keeps any JsonValue but only reads `properties` from it.
func dynamicToolOutputSchema(value any) map[string]any {
	if value == nil {
		return nil
	}
	if schema, ok := value.(map[string]any); ok {
		return cloneMapAny(schema)
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var schema map[string]any
	if err := json.Unmarshal(data, &schema); err != nil {
		return nil
	}
	return schema
}

// dynamicToolInputSchemaWithCodeModeHints also reports the inferred type paths
// and provider constraints removed from the Responses schema subset. Code Mode
// uses the inferred paths in compositions (Rust #65597) and the constraints in
// input signatures (Rust #68753).
func dynamicToolInputSchemaWithCodeModeHints(value any) (map[string]any, []string, []jsonschema.CodeModeSchemaHint, bool) {
	if value == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}, nil, nil, true
	}
	if schema, ok := value.(map[string]any); ok {
		// Mirrors Rust parse_dynamic_tool: the model-visible parameters go
		// through the JsonSchema subset policy (sanitize, prune unreachable
		// $defs, drop non-subset fields, compact oversized schemas).
		normalized, inferred, hints := jsonschema.NormalizeWithBudgetAndCodeModeHints(cloneMapAny(schema), 0)
		return normalized, inferred, hints, true
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, nil, nil, false
	}
	var schema map[string]any
	if err := json.Unmarshal(data, &schema); err != nil {
		return nil, nil, nil, false
	}
	normalized, inferred, hints := jsonschema.NormalizeWithBudgetAndCodeModeHints(schema, 0)
	return normalized, inferred, hints, true
}

func dynamicToolNamespaceName(namespace *DynamicToolNamespaceSpec) *string {
	if namespace == nil || strings.TrimSpace(namespace.Name) == "" {
		return nil
	}
	value := strings.TrimSpace(namespace.Name)
	return &value
}

func dynamicToolNamespaceDescription(namespace *DynamicToolNamespaceSpec) string {
	if namespace == nil || strings.TrimSpace(namespace.Description) == "" {
		return ""
	}
	return strings.TrimSpace(namespace.Description)
}

func dynamicToolArguments(arguments string) any {
	if strings.TrimSpace(arguments) == "" {
		return map[string]any{}
	}
	var value any
	if err := json.Unmarshal([]byte(arguments), &value); err != nil {
		return arguments
	}
	return value
}

func normalizeDynamicToolContentItems(items []DynamicToolCallOutputContentItem) ([]DynamicToolCallOutputContentItem, bool) {
	out := make([]DynamicToolCallOutputContentItem, 0, len(items))
	for i := range items {
		item := items[i]
		switch item.Type {
		case "inputImage", "input_image":
			item.Type = "inputImage"
			// Rust #45794: a file reference carries no URL, so it skips the
			// inline/remote URL checks.
			if strings.TrimSpace(item.FileID) == "" && isRemoteImageURL(item.ImageURL) {
				return []DynamicToolCallOutputContentItem{{Type: "inputText", Text: remoteImageURLError}}, false
			}
		case "inputAudio", "input_audio":
			item.Type = "inputAudio"
			if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(item.AudioURL)), "data:audio/") {
				return []DynamicToolCallOutputContentItem{{Type: "inputText", Text: "audio output must use an inline data:audio URL"}}, false
			}
		default:
			item.Type = "inputText"
		}
		out = append(out, item)
	}
	if out == nil {
		return []DynamicToolCallOutputContentItem{}, true
	}
	return out, true
}

func dynamicToolContentItemsText(items []DynamicToolCallOutputContentItem) string {
	parts := make([]string, 0, len(items))
	for i := range items {
		if items[i].Type != "inputText" {
			continue
		}
		if strings.TrimSpace(items[i].Text) != "" {
			parts = append(parts, items[i].Text)
		}
	}
	return strings.Join(parts, "\n")
}

func dynamicToolContentItemsAny(items []DynamicToolCallOutputContentItem) []any {
	out := make([]any, 0, len(items))
	for i := range items {
		if items[i].Type == "inputImage" {
			if fileID := strings.TrimSpace(items[i].FileID); fileID != "" {
				out = append(out, map[string]any{"type": "inputImage", "fileId": fileID})
				continue
			}
			out = append(out, map[string]any{"type": "inputImage", "imageUrl": items[i].ImageURL})
			continue
		}
		if items[i].Type == "inputAudio" {
			out = append(out, map[string]any{"type": "inputAudio", "audioUrl": items[i].AudioURL})
			continue
		}
		out = append(out, map[string]any{"type": "inputText", "text": items[i].Text})
	}
	return out
}

func dynamicToolModelContentItemsAny(items []DynamicToolCallOutputContentItem) []any {
	out := make([]any, 0, len(items))
	for i := range items {
		if items[i].Type == "inputImage" {
			if fileID := strings.TrimSpace(items[i].FileID); fileID != "" {
				out = append(out, map[string]any{"type": "input_image", "file_id": fileID, "detail": "auto"})
				continue
			}
			out = append(out, map[string]any{"type": "input_image", "image_url": items[i].ImageURL, "detail": "auto"})
			continue
		}
		if items[i].Type == "inputAudio" {
			out = append(out, map[string]any{"type": "input_audio", "audio_url": items[i].AudioURL})
			continue
		}
		out = append(out, map[string]any{"type": "input_text", "text": items[i].Text})
	}
	return out
}

func isRemoteImageURL(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func cloneMapAny(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}

// DynamicToolSpecNames reports the registry names the host-supplied dynamic
// tools register under. Rust #67973 keeps an explicitly isolated session to
// exactly these tools, so the caller needs the same names the registry will
// hold.
func DynamicToolSpecNames(specs []DynamicToolSpec) []string {
	names := make([]string, 0, len(specs))
	for i := range specs {
		spec := &specs[i]
		if spec.Namespace != nil || strings.EqualFold(spec.Type, "namespace") {
			namespace := spec.Namespace
			if namespace == nil {
				namespace = &DynamicToolNamespaceSpec{Name: spec.Name, Description: spec.Description, Tools: spec.Tools}
			}
			for j := range namespace.Tools {
				name := tool.NamespacedName(namespace.Name, namespace.Tools[j].Name)
				names = append(names, name.Key())
			}
			continue
		}
		function := spec.Function
		if function == nil {
			function = &DynamicToolFunctionSpec{Name: spec.Name}
		}
		name := tool.PlainName(function.Name)
		names = append(names, name.Key())
	}
	return names
}
