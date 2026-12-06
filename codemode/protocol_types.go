package codemode

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

const (
	ProtocolPublicToolName                    = "exec"
	ProtocolWaitToolName                      = "wait"
	ProtocolDefaultExecYieldTimeMS            = uint64(10000)
	ProtocolDefaultWaitYieldTimeMS            = uint64(10000)
	ProtocolDefaultMaxOutputTokensPerExecCall = 10000
	ProtocolMaxFrameBytes                     = 64 * 1024 * 1024
	// ProtocolMinYieldTimeForGrace mirrors Rust MIN_YIELD_TIME_FOR_GRACE:
	// yield times at or above this get a one-second grace period before the
	// cell is observed as yielded.
	ProtocolMinYieldTimeForGrace = uint64(10000)
	// ProtocolYieldGracePeriodMS mirrors Rust YIELD_GRACE_PERIOD.
	ProtocolYieldGracePeriodMS = uint64(1000)
)

type CellID string

func NewCellID(value string) CellID {
	return CellID(value)
}

func (id *CellID) String() string {
	if id == nil {
		return ""
	}
	return string(*id)
}

type ToolName struct {
	Name      string  `json:"name"`
	Namespace *string `json:"namespace"`
}

func PlainToolName(name string) ToolName {
	return ToolName{Name: name}
}

func NamespacedToolName(namespace string, name string) ToolName {
	return ToolName{Name: name, Namespace: &namespace}
}

type ProtocolToolKind string

const (
	ProtocolToolKindFunction ProtocolToolKind = "function"
	ProtocolToolKindFreeform ProtocolToolKind = "freeform"
)

type ProtocolToolDefinition struct {
	Name        string           `json:"name"`
	ToolName    ToolName         `json:"tool_name"`
	Description string           `json:"description"`
	Kind        ProtocolToolKind `json:"kind"`
	// Signature is the rendered TypeScript signature a structured ALL_TOOLS
	// entry exposes separately from its description. Rust #64939 keeps it
	// optional and omits it from the wire when absent.
	Signature           *string         `json:"signature,omitempty"`
	InputSchema         json.RawMessage `json:"input_schema"`
	InputSchemaMaxBytes int             `json:"input_schema_max_bytes,omitempty"`
	OutputSchema        json.RawMessage `json:"output_schema"`
}

type ImageDetail string

const (
	ImageDetailAuto     ImageDetail = "auto"
	ImageDetailLow      ImageDetail = "low"
	ImageDetailHigh     ImageDetail = "high"
	ImageDetailOriginal ImageDetail = "original"
)

const DefaultImageDetail = ImageDetailHigh

type ContentItem struct {
	Type     string       `json:"type"`
	Text     string       `json:"text,omitempty"`
	ImageURL string       `json:"image_url,omitempty"`
	AudioURL string       `json:"audio_url,omitempty"`
	Detail   *ImageDetail `json:"detail,omitempty"`
}

func InputText(text string) ContentItem {
	return ContentItem{Type: "input_text", Text: text}
}

func InputImage(imageURL string, detail *ImageDetail) ContentItem {
	return ContentItem{Type: "input_image", ImageURL: imageURL, Detail: detail}
}

func InputAudio(audioURL string) ContentItem {
	return ContentItem{Type: "input_audio", AudioURL: audioURL}
}

// MarshalJSON mirrors Rust's code-mode protocol, where every content item is a
// distinct enum variant. `InputText` has no `skip_serializing_if`, so `text` is
// always on the wire: an empty tool-output text becomes
// {"type":"input_text","text":""} instead of a payload-less part, which a
// provider answers with HTTP 200 and a stream closed before response.completed.
// The image and audio variants carry only their own reference field.
func (c ContentItem) MarshalJSON() ([]byte, error) {
	switch c.Type {
	case "input_text":
		return json.Marshal(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{Type: c.Type, Text: c.Text})
	case "input_image":
		return json.Marshal(struct {
			Type     string       `json:"type"`
			ImageURL string       `json:"image_url"`
			Detail   *ImageDetail `json:"detail,omitempty"`
		}{Type: c.Type, ImageURL: c.ImageURL, Detail: c.Detail})
	case "input_audio":
		return json.Marshal(struct {
			Type     string `json:"type"`
			AudioURL string `json:"audio_url"`
		}{Type: c.Type, AudioURL: c.AudioURL})
	}
	type wireItem ContentItem
	return json.Marshal(wireItem(c))
}

type ExecuteRequest struct {
	ToolCallID      string                   `json:"tool_call_id"`
	EnabledTools    []ProtocolToolDefinition `json:"enabled_tools"`
	Source          string                   `json:"source"`
	YieldTimeMS     *uint64                  `json:"yield_time_ms"`
	MaxOutputTokens *int                     `json:"max_output_tokens"`
	// CatalogRevision references a session-local catalog installed by an
	// earlier execute request (Rust #61846). A nonempty EnabledTools installs
	// the revision; an empty list reuses it.
	CatalogRevision *uint64 `json:"catalog_revision,omitempty"`
	// TraceContext carries the W3C traceparent for this execution across the
	// code-mode gRPC boundary (Rust #41017), so nested tool callback spans stay
	// connected.
	TraceContext *CodeModeTraceContext `json:"traceContext,omitempty"`
}

// CodeModeTraceContext carries the W3C traceparent/tracestate across the
// code-mode gRPC boundary (Rust protocol::W3cTraceContext, #41017).
type CodeModeTraceContext struct {
	Traceparent string `json:"traceparent,omitempty"`
	Tracestate  string `json:"tracestate,omitempty"`
}

func (r *ExecuteRequest) Validate() error {
	if r == nil {
		return fmt.Errorf("execute request is nil")
	}
	if strings.TrimSpace(r.ToolCallID) == "" {
		return fmt.Errorf("tool_call_id is required")
	}
	if r.MaxOutputTokens != nil && *r.MaxOutputTokens < 0 {
		return fmt.Errorf("max_output_tokens must be non-negative")
	}
	return nil
}

type WaitRequest struct {
	CellID      CellID `json:"cell_id"`
	YieldTimeMS uint64 `json:"yield_time_ms"`
	// MaxOutputTokens limits this observation when the session uses server
	// output truncation; client mode ignores it (Rust #57272). The stdio wire
	// carries the budget on the enclosing host request, not this payload.
	MaxOutputTokens *int `json:"-"`
}

// TerminateRequest stops a cell and optionally bounds its final observation
// (Rust #57272).
type TerminateRequest struct {
	CellID          CellID
	MaxOutputTokens *int
}

// TerminateRequestForCell builds the default terminate request for a cell.
func TerminateRequestForCell(cellID CellID) TerminateRequest {
	return TerminateRequest{CellID: cellID}
}

// OutputTruncation names who applies the output budget for exec and wait
// observations (Rust CodeModeOutputTruncation).
type OutputTruncation string

const (
	// OutputTruncationClient returns raw output and lets the caller truncate it.
	OutputTruncationClient OutputTruncation = "client"
	// OutputTruncationServer asks the host to apply each observation's budget
	// before transmission. Requires the bounded-output-v1 host capability.
	OutputTruncationServer OutputTruncation = "server"
)

// SessionOptions are the settings shared by every cell in one code-mode
// session (Rust CodeModeSessionOptions).
type SessionOptions struct {
	CellExecutionLimits *CellExecutionLimits
	OutputTruncation    OutputTruncation
	// MCPResultDedup asks the host's text() helper to omit an MCP text
	// fallback that duplicates structuredContent (Rust #63540).
	MCPResultDedup bool
	// HeartbeatIntervalSeconds requests idle stream heartbeats. Zero (the
	// default) disables heartbeats and keeps the legacy wire shape.
	HeartbeatIntervalSeconds uint32
}

// ValidateSessionOptions rejects malformed truncation settings. Whether a
// provider can honor server truncation depends on the host's bounded-output-v1
// capability and is negotiated when the session opens (Rust #58125).
func ValidateSessionOptions(options SessionOptions) error {
	switch options.OutputTruncation {
	case "", OutputTruncationClient, OutputTruncationServer:
		return nil
	default:
		return fmt.Errorf("unknown code-mode output truncation %q", options.OutputTruncation)
	}
}

// CellExecutionLimits carries the optional per-cell resource limits shared by
// every cell in one code-mode session (Rust 9d00bb01c0, #37114).
type CellExecutionLimits struct {
	MaxYieldTimeMS   *uint64 `json:"max_yield_time_ms,omitempty"`
	MaxHeapSizeBytes *uint64 `json:"max_heap_size_bytes,omitempty"`
}

func (l *CellExecutionLimits) IsZero() bool {
	return l == nil || (l.MaxYieldTimeMS == nil && l.MaxHeapSizeBytes == nil)
}

// maxYieldTimeMS bounds a yield time so the converted Duration cannot
// overflow.
const maxYieldTimeMS = uint64(math.MaxInt64 / int64(time.Millisecond))

// YieldTimeout mirrors Rust's InProcessCodeModeSession::resolve_yield_timeout
// (code-mode-runtime/src/service.rs): a yield time at or above
// MIN_YIELD_TIME_FOR_GRACE gets a one-second grace so output published just
// after the deadline still lands in this observation, and the session's
// max_yield_time_ms then caps the result. A zero yield stays immediate and is
// never raised by the limit.
func (l *CellExecutionLimits) YieldTimeout(yieldMS uint64) time.Duration {
	if yieldMS > maxYieldTimeMS {
		yieldMS = maxYieldTimeMS
	}
	timeout := time.Duration(yieldMS) * time.Millisecond
	if yieldMS >= ProtocolMinYieldTimeForGrace {
		timeout += time.Duration(ProtocolYieldGracePeriodMS) * time.Millisecond
	}
	if l == nil || l.MaxYieldTimeMS == nil {
		return timeout
	}
	if limit := time.Duration(*l.MaxYieldTimeMS) * time.Millisecond; timeout > limit {
		return limit
	}
	return timeout
}

type WaitToPendingRequest struct {
	CellID CellID `json:"cell_id"`
}

type RuntimeResponse struct {
	Variant      string        `json:"-"`
	CellID       CellID        `json:"cell_id"`
	ContentItems []ContentItem `json:"content_items"`
	ErrorText    *string       `json:"error_text,omitempty"`
	// ResultBufferedForNS measures how long a completed Result waited for
	// retrieval (Rust #55653's `result_buffered_for`). Immediate delivery
	// reports zero, and non-Result responses never carry a measurement.
	ResultBufferedForNS uint64 `json:"result_buffered_for_ns,omitempty"`
	// CodeModeHostDurationNS is the host's own measurement of the request
	// (Rust #46288's `code_mode_host_duration_ns`): elapsed monotonic time from
	// receipt of the Execute/Wait/Terminate request until its outcome is ready,
	// before serialization. It always carries a measurement, and zero is a valid
	// value.
	CodeModeHostDurationNS uint64 `json:"code_mode_host_duration_ns"`
}

func Yielded(cellID CellID, items []ContentItem) RuntimeResponse {
	return RuntimeResponse{Variant: "Yielded", CellID: cellID, ContentItems: cloneContentItems(items)}
}

func Terminated(cellID CellID, items []ContentItem) RuntimeResponse {
	return RuntimeResponse{Variant: "Terminated", CellID: cellID, ContentItems: cloneContentItems(items)}
}

func Result(cellID CellID, items []ContentItem, errorText *string) RuntimeResponse {
	return RuntimeResponse{Variant: "Result", CellID: cellID, ContentItems: cloneContentItems(items), ErrorText: errorText}
}

func (r RuntimeResponse) MarshalJSON() ([]byte, error) {
	variant := r.Variant
	if variant == "" {
		variant = "Result"
	}
	body := map[string]any{
		"cell_id":                    r.CellID,
		"content_items":              r.ContentItems,
		"code_mode_host_duration_ns": r.CodeModeHostDurationNS,
	}
	if variant == "Result" {
		body["error_text"] = r.ErrorText
		// Rust's wire payload always serializes the buffering measurement for a
		// Result and defaults it to zero when an older host omits it (#55653).
		body["result_buffered_for_ns"] = r.ResultBufferedForNS
	}
	return json.Marshal(map[string]any{variant: body})
}

func (r *RuntimeResponse) UnmarshalJSON(data []byte) error {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	if len(envelope) != 1 {
		return fmt.Errorf("runtime response must contain exactly one variant")
	}
	for variant, body := range envelope {
		var decoded struct {
			CellID       CellID        `json:"cell_id"`
			ContentItems []ContentItem `json:"content_items"`
			ErrorText    *string       `json:"error_text"`
			// Optional for compatibility with older hosts; absent decodes as zero
			// (Rust's `#[serde(default)]`).
			ResultBufferedForNS *uint64 `json:"result_buffered_for_ns"`
			// Rust's host payload requires the measurement; zero is valid but
			// absent is not (MissingCodeModeHostDuration).
			CodeModeHostDurationNS *uint64 `json:"code_mode_host_duration_ns"`
		}
		if err := json.Unmarshal(body, &decoded); err != nil {
			return err
		}
		switch variant {
		case "Yielded", "Terminated", "Result":
			if decoded.CodeModeHostDurationNS == nil {
				return fmt.Errorf("runtime response is missing code_mode_host_duration_ns")
			}
			r.Variant = variant
			r.CellID = decoded.CellID
			r.ContentItems = decoded.ContentItems
			r.ErrorText = decoded.ErrorText
			r.ResultBufferedForNS = 0
			if decoded.ResultBufferedForNS != nil {
				r.ResultBufferedForNS = *decoded.ResultBufferedForNS
			}
			r.CodeModeHostDurationNS = *decoded.CodeModeHostDurationNS
			return nil
		default:
			return fmt.Errorf("unknown runtime response variant %q", variant)
		}
	}
	return nil
}

type WaitOutcome struct {
	Variant  string          `json:"-"`
	Response RuntimeResponse `json:"-"`
}

func LiveCell(response RuntimeResponse) WaitOutcome {
	return WaitOutcome{Variant: "LiveCell", Response: response}
}

func MissingCell(response RuntimeResponse) WaitOutcome {
	return WaitOutcome{Variant: "MissingCell", Response: response}
}

func (o *WaitOutcome) RuntimeResponse() RuntimeResponse {
	if o == nil {
		return RuntimeResponse{}
	}
	return o.Response
}

// ResultBufferedFor reports how long a completed result waited for retrieval
// (Rust #55653's `WaitOutcome::result_buffered_for`). ok is false when this wait
// did not retrieve a completed result.
func (o *WaitOutcome) ResultBufferedFor() (time.Duration, bool) {
	if o == nil || o.Variant != "LiveCell" || o.Response.Variant != "Result" {
		return 0, false
	}
	return time.Duration(o.Response.ResultBufferedForNS), true
}

func (o WaitOutcome) MarshalJSON() ([]byte, error) {
	variant := o.Variant
	if variant == "" {
		variant = "LiveCell"
	}
	return json.Marshal(map[string]RuntimeResponse{variant: o.Response})
}

func (o *WaitOutcome) UnmarshalJSON(data []byte) error {
	var envelope map[string]RuntimeResponse
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	if len(envelope) != 1 {
		return fmt.Errorf("wait outcome must contain exactly one variant")
	}
	for variant, response := range envelope {
		switch variant {
		case "LiveCell", "MissingCell":
			o.Variant = variant
			o.Response = response
			return nil
		default:
			return fmt.Errorf("unknown wait outcome variant %q", variant)
		}
	}
	return nil
}

type ExecuteToPendingOutcome struct {
	Variant            string        `json:"-"`
	CellID             CellID        `json:"cell_id,omitempty"`
	ContentItems       []ContentItem `json:"content_items,omitempty"`
	PendingToolCallIDs []string      `json:"pending_tool_call_ids,omitempty"`
	Response           RuntimeResponse
}

type WaitToPendingOutcome struct {
	Variant  string
	Outcome  ExecuteToPendingOutcome
	Response RuntimeResponse
}

type NestedToolCall struct {
	CellID            CellID           `json:"cell_id"`
	RuntimeToolCallID string           `json:"runtime_tool_call_id"`
	ToolName          ToolName         `json:"tool_name"`
	ProtocolToolKind  ProtocolToolKind `json:"tool_kind"`
	Input             json.RawMessage  `json:"input"`
}

type EnabledToolMetadata struct {
	ToolName    ToolName         `json:"tool_name"`
	GlobalName  string           `json:"global_name"`
	Description string           `json:"description"`
	Kind        ProtocolToolKind `json:"kind"`
}

func IsProtocolNestedTool(toolName string) bool {
	return toolName != "" && toolName != ProtocolPublicToolName && toolName != ProtocolWaitToolName
}

func NormalizeIdentifier(toolKey string) string {
	var b strings.Builder
	for index, ch := range toolKey {
		valid := false
		if index == 0 {
			valid = ch == '_' || ch == '$' || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		} else {
			valid = ch == '_' || ch == '$' || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
		}
		if valid {
			b.WriteRune(ch)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "_"
	}
	return b.String()
}

func EnabledMetadata(definition ProtocolToolDefinition) EnabledToolMetadata {
	return EnabledToolMetadata{
		ToolName:    definition.ToolName,
		GlobalName:  NormalizeIdentifier(definition.Name),
		Description: definition.Description,
		Kind:        definition.Kind,
	}
}

func SortProtocolToolDefinitions(definitions []ProtocolToolDefinition) []ProtocolToolDefinition {
	out := append([]ProtocolToolDefinition(nil), definitions...)
	sort.SliceStable(out, func(i int, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

func cloneContentItems(items []ContentItem) []ContentItem {
	out := make([]ContentItem, len(items))
	copy(out, items)
	return out
}
