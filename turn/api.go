package turn

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"codex_go/protocol"
	"codex_go/sandbox"

	"github.com/google/uuid"
)

var (
	ErrInvalidTurnRequest   = errors.New("invalid turn request")
	ErrNoActiveTurnToSteer  = errors.New("no active turn to steer")
	ErrExpectedTurnMismatch = errors.New("expected active turn mismatch")
	ErrEmptyTurnSteerInput  = errors.New("empty turn steer input")
	// ErrNoActiveTurnToInterrupt reports a turn/interrupt for a thread whose
	// requested turn has already terminated (Rust app-server "no active turn to
	// interrupt").
	ErrNoActiveTurnToInterrupt = errors.New("no active turn to interrupt")
	// ErrInterruptTurnMismatch reports an interrupt for a turn other than the
	// thread's active turn.
	ErrInterruptTurnMismatch = errors.New("interrupt turn mismatch")
)

const (
	MaxUserInputTextChars = 1 << 20
	InputTooLargeCode     = "input_too_large"
)

type InputTooLargeError struct {
	MaxChars    int
	ActualChars int
}

// CyberAccessProgram is the app-server v2 `turn/start.cyberAccessProgram`
// selection (Rust app-server-protocol `CyberAccessProgram`, camelCase on the
// wire). It is a distinct type from the core value that reaches the request
// body and the rollout record (Rust `turn_input::CyberAccessProgram`,
// snake_case, modelled as `model.CyberAccessProgram`); CoreValue performs the
// mapping.
type CyberAccessProgram string

const (
	CyberAccessProgramStandard     CyberAccessProgram = "standard"
	CyberAccessProgramDaybreakBlue CyberAccessProgram = "daybreakBlue"
	CyberAccessProgramDaybreakRed  CyberAccessProgram = "daybreakRed"
)

// CoreValue maps the app-server selection onto the core snake_case value used by
// the Responses request body and the persisted turn context
// (Rust `impl From<CyberAccessProgram> for CoreCyberAccessProgram`). An unknown
// selection has no core value, so it is dropped: Rust's v2 enum rejects it
// during deserialization instead.
func (p CyberAccessProgram) CoreValue() string {
	switch p {
	case CyberAccessProgramStandard:
		return "standard"
	case CyberAccessProgramDaybreakBlue:
		return "daybreak_blue"
	case CyberAccessProgramDaybreakRed:
		return "daybreak_red"
	default:
		return ""
	}
}

func (e *InputTooLargeError) Error() string {
	maxChars := MaxUserInputTextChars
	if e != nil && e.MaxChars > 0 {
		maxChars = e.MaxChars
	}
	return fmt.Sprintf("Input exceeds the maximum length of %d characters.", maxChars)
}

func (e *InputTooLargeError) Unwrap() error {
	return ErrInvalidTurnRequest
}

func (e *InputTooLargeError) JSONRPCErrorData() map[string]any {
	maxChars := MaxUserInputTextChars
	actualChars := 0
	if e != nil {
		if e.MaxChars > 0 {
			maxChars = e.MaxChars
		}
		actualChars = e.ActualChars
	}
	return map[string]any{
		"input_error_code": InputTooLargeCode,
		"max_chars":        maxChars,
		"actual_chars":     actualChars,
	}
}

type TurnUserInput struct {
	Type         string        `json:"type,omitempty"`
	Text         string        `json:"text,omitempty"`
	TextElements []TextElement `json:"text_elements,omitempty"`
	Path         string        `json:"path,omitempty"`
	URL          string        `json:"url,omitempty"`
	// FileID references an uploaded file instead of an inline URL (Rust
	// #45794): the app-server accepts `fileId` alongside `url` for image
	// inputs and the reference is forwarded to the Responses API as `file_id`.
	FileID   string  `json:"fileId,omitempty"`
	Name     string  `json:"name,omitempty"`
	Detail   *string `json:"detail,omitempty"`
	MimeType string  `json:"mimeType,omitempty"`
	// Local attachment payloads captured by the submitting host before the
	// input enters a session queue (Rust #61962 ResolvedUserInput). Queued
	// input can outlive its source files, so the model message renders from
	// these payloads while Path keeps naming the original file for display,
	// labels, and diagnostics. LocalMediaResolved distinguishes "not captured"
	// from a captured empty payload.
	LocalImageBytes    []byte `json:"-"`
	LocalImageError    string `json:"-"`
	LocalAudioURL      string `json:"-"`
	LocalAudioError    string `json:"-"`
	LocalMediaResolved bool   `json:"-"`
}

// TurnToolOutput carries a standalone named function-call output used to start
// or steer a turn without a user prompt (Rust TurnToolOutput, #41002).
type TurnToolOutput struct {
	Name      string             `json:"name"`
	Namespace string             `json:"namespace,omitempty"`
	Output    TurnToolOutputBody `json:"output"`
	// Kind is the sender-provided display classification (Rust
	// FunctionCallOutputKind). Delegation and automation prompts must be text.
	Kind any `json:"kind,omitempty"`
	// Retain marks a client-submitted tool output that must be retained as
	// client-authored history (Rust #52671 `retain` annotation). The marker is
	// stored as harness metadata and never reaches a model request.
	Retain bool `json:"retain,omitempty"`
}

// TurnToolOutputKind returns the canonical camelCase classification, or empty
// when the sender omitted it or supplied an unsupported value.
func (o *TurnToolOutput) KindValue() string {
	if o == nil {
		return ""
	}
	value, _ := o.Kind.(string)
	switch value {
	case "toolResult", "delegation", "automation":
		return value
	default:
		return ""
	}
}

// IsPrompt reports whether the classification identifies a delivered prompt.
func (o *TurnToolOutput) IsPrompt() bool {
	kind := o.KindValue()
	return kind == "delegation" || kind == "automation"
}

// TurnToolOutputBody is the on-wire FunctionCallOutputBody of a standalone tool
// output: either plain text or a structured list of content items (text and
// inline images), mirroring Rust FunctionCallOutputBody (#41002).
type TurnToolOutputBody struct {
	Text  string
	Items []FunctionCallOutputContentItem
}

// ToolOutputText returns a plain-text tool output body.
func ToolOutputText(text string) TurnToolOutputBody {
	return TurnToolOutputBody{Text: text}
}

// ToolOutputContentItems returns a structured tool output body.
func ToolOutputContentItems(items ...FunctionCallOutputContentItem) TurnToolOutputBody {
	return TurnToolOutputBody{Items: items}
}

func (b *TurnToolOutputBody) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err == nil {
		*b = TurnToolOutputBody{Text: text}
		return nil
	}
	var items []FunctionCallOutputContentItem
	if err := json.Unmarshal(data, &items); err != nil {
		return fmt.Errorf("%w: toolOutput.output must be a string or a list of content items", ErrInvalidTurnRequest)
	}
	*b = TurnToolOutputBody{Items: items}
	return nil
}

func (b TurnToolOutputBody) MarshalJSON() ([]byte, error) {
	if b.Items != nil {
		return json.Marshal(b.Items)
	}
	return json.Marshal(b.Text)
}

// TextCharCount mirrors Rust's text-char accounting: text entries count, image
// entries do not.
func (b TurnToolOutputBody) TextCharCount() int {
	if b.Items == nil {
		return utf8.RuneCountInString(b.Text)
	}
	total := 0
	for _, item := range b.Items {
		if item.Type == "" || item.Type == "input_text" {
			total += utf8.RuneCountInString(item.Text)
		}
	}
	return total
}

// WireValue returns the function_call_output body as the model consumes it.
func (b TurnToolOutputBody) WireValue() any {
	if b.Items != nil {
		return b.Items
	}
	return b.Text
}

type ByteRange struct {
	Start uint `json:"start"`
	End   uint `json:"end"`
}

type TextElement struct {
	ByteRange   ByteRange `json:"byteRange"`
	Placeholder *string   `json:"placeholder,omitempty"`
}

func (e TextElement) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ByteRange   ByteRange `json:"byteRange"`
		Placeholder *string   `json:"placeholder"`
	}{
		ByteRange:   e.ByteRange,
		Placeholder: cloneStringPtr(e.Placeholder),
	})
}

func (i *TurnUserInput) MarshalJSON() ([]byte, error) {
	inputType := strings.TrimSpace(i.Type)
	if inputType == "" {
		switch {
		case strings.TrimSpace(i.Text) != "":
			inputType = "text"
		case strings.TrimSpace(i.URL) != "":
			inputType = "image"
		case strings.TrimSpace(i.Path) != "":
			inputType = "localImage"
		}
	}
	switch inputType {
	case "text":
		textElements := append([]TextElement(nil), i.TextElements...)
		if textElements == nil {
			textElements = []TextElement{}
		}
		return json.Marshal(struct {
			Type         string        `json:"type"`
			Text         string        `json:"text"`
			TextElements []TextElement `json:"text_elements"`
		}{
			Type:         "text",
			Text:         i.Text,
			TextElements: textElements,
		})
	case "image":
		return json.Marshal(struct {
			Type   string  `json:"type"`
			Detail *string `json:"detail,omitempty"`
			URL    string  `json:"url"`
		}{
			Type:   "image",
			Detail: cloneStringPtr(i.Detail),
			URL:    i.URL,
		})
	case "localImage":
		return json.Marshal(struct {
			Type   string  `json:"type"`
			Detail *string `json:"detail,omitempty"`
			Path   string  `json:"path"`
		}{
			Type:   "localImage",
			Detail: cloneStringPtr(i.Detail),
			Path:   i.Path,
		})
	case "audio":
		// Rust #58430: the untagged audio input keeps both arms on the wire -
		// the inline payload and the uploaded file reference - so a client that
		// round-trips the input does not lose the file id.
		return json.Marshal(struct {
			Type   string `json:"type"`
			URL    string `json:"url,omitempty"`
			FileID string `json:"fileId,omitempty"`
		}{Type: "audio", URL: i.URL, FileID: i.FileID})
	case "localAudio":
		return json.Marshal(struct {
			Type string `json:"type"`
			Path string `json:"path"`
		}{Type: "localAudio", Path: i.Path})
	case "skill", "mention":
		return json.Marshal(struct {
			Type string `json:"type"`
			Name string `json:"name"`
			Path string `json:"path"`
		}{
			Type: inputType,
			Name: i.Name,
			Path: i.Path,
		})
	default:
		return json.Marshal(struct {
			Type         string        `json:"type,omitempty"`
			Text         string        `json:"text,omitempty"`
			TextElements []TextElement `json:"text_elements,omitempty"`
			Path         string        `json:"path,omitempty"`
			URL          string        `json:"url,omitempty"`
			Name         string        `json:"name,omitempty"`
			Detail       *string       `json:"detail,omitempty"`
			MimeType     string        `json:"mimeType,omitempty"`
		}{
			Type:         inputType,
			Text:         i.Text,
			TextElements: append([]TextElement(nil), i.TextElements...),
			Path:         i.Path,
			URL:          i.URL,
			Name:         i.Name,
			Detail:       cloneStringPtr(i.Detail),
			MimeType:     i.MimeType,
		})
	}
}

type TurnStartParams struct {
	ThreadID string `json:"threadId"`
	// DisabledPluginIDs replaces this thread's disabled plugin IDs. Omitted or
	// null preserves the saved list; an empty list clears it (Rust #44905).
	DisabledPluginIDs   *[]string       `json:"disabledPluginIds,omitempty"`
	Input               []TurnUserInput `json:"input,omitempty"`
	ToolOutput          *TurnToolOutput `json:"toolOutput,omitempty"`
	Prompt              string          `json:"prompt,omitempty"`
	ClientUserMessageID string          `json:"clientUserMessageId,omitempty"`
	// ClientTurnID is the caller's opaque ID for the turn this submission starts
	// (Rust #65369 `TurnStartOptions::client_turn_id`). Rust never puts it on the
	// app-server wire: the queue extension carries it beside the queued input, so
	// it stays host-only and reaches the turn through Request.InternalParams.
	ClientTurnID string `json:"-"`
	// AdmittedUserItemUUID is assigned by TurnService when a nonempty
	// TurnInput::UserInput enters the turn (Rust #70194 core admission).
	// Hosts never set it; the service overwrites or clears it on every Start
	// call. AdmittedUserStatus distinguishes a raw Responses item (no new id)
	// from an empty input.
	AdmittedUserItemUUID string `json:"-"`
	admittedTurnID       string
	admittedUUID         string
	// ToolOutputResponseItemID is the core-assigned Responses identity for a
	// standalone toolOutput (Rust ResponseItem::id_prefix -> `fco_<uuidv7>`).
	// Hosts cannot inject it; TurnService clears it and mints one on admission.
	ToolOutputResponseItemID string `json:"-"`
	// UsedDictation records the per-input provenance removed from Responses
	// metadata before sampling (Rust #61215 codex_app_used_dictation).
	UsedDictation *bool `json:"-"`
	// UserInputExtensionData is host-only data delivered with this input's
	// completion callback (Rust #59455). It never enters model input, the
	// app-server wire, or persisted history.
	UserInputExtensionData map[string]any `json:"-"`
	// RealtimeHandoffProvenance is the host-only realtime provenance of the input
	// this turn accepts (Rust #62251 CodexHarnessMetadata::realtime_handoff). It is
	// persisted beside the model user message so a receipt can be derived later,
	// and never crosses the app-server wire.
	RealtimeHandoffProvenance map[string]any `json:"-"`
	// MilestoneWatches is the host registration this turn binds to receive a
	// critical-path snapshot at a selected milestone (Rust #65560
	// TurnMilestoneWatches in the turn's extension data). It is single-use and
	// host-only: it never enters model input, the app-server wire, or history.
	MilestoneWatches *TurnMilestoneWatches `json:"-"`
	// HookEncryptedContexts carries ciphertext a synchronous MCP SessionStart
	// hook returned. Host-only: it reaches the model as standalone encrypted
	// function_call_output items and never crosses the app-server wire
	// (Rust #63474).
	HookEncryptedContexts []HookEncryptedContext `json:"-"`
	ResponsesAPIMetadata  map[string]string      `json:"responsesapiClientMetadata,omitempty"`
	// ResponsesAPIMetadataPatch adds or overwrites individual client
	// metadata entries without replacing the map. It is applied after
	// ResponsesAPIMetadata when both are supplied (Rust #54053).
	ResponsesAPIMetadataPatch map[string]string `json:"responsesapiClientMetadataPatch,omitempty"`
	CWD                       string            `json:"cwd,omitempty"`
	Model                     string            `json:"model,omitempty"`
	Originator                string            `json:"originator,omitempty"`
	TurnTrigger               string            `json:"turnTrigger,omitempty"`
	ApprovalPolicy            any               `json:"approvalPolicy,omitempty"`
	ApprovalsReviewer         *string           `json:"approvalsReviewer,omitempty"`
	SandboxPolicy             any               `json:"sandboxPolicy,omitempty"`
	Permissions               *string           `json:"permissions,omitempty"`
	// InheritedPermissionProfileJSON carries an admitted live named selection,
	// distinct from an explicit request override and the unnamed rollout base.
	InheritedPermissionProfileJSON  string   `json:"-"`
	InheritedPermissionProfileID    string   `json:"-"`
	InheritedPermissionProfileCWD   string   `json:"-"`
	InheritedPermissionProfileRoots []string `json:"-"`
	// PersistedPermissionProfile is the unnamed runtime profile recovered from
	// the thread-owned rollout snapshot. It is a fallback only: explicit
	// permission overrides and managed requirements take priority, and it is
	// never serialized on the turn wire (Rust #53419).
	PersistedPermissionProfile *sandbox.PermissionProfile `json:"-"`
	RuntimeWorkspaceRoots      []string                   `json:"runtimeWorkspaceRoots,omitempty"`
	Environments               []map[string]any           `json:"environments,omitempty"`
	ServiceTier                *string                    `json:"serviceTier,omitempty"`
	ServiceTierSet             bool                       `json:"-"`
	// PromptCacheTTL requests a minimum Responses prompt-cache lifetime for the
	// turn this request starts ("30m" or "12h"). It is scoped to the started
	// turn and omitted when unset (Rust #59480).
	PromptCacheTTL *string `json:"promptCacheTtl,omitempty"`
	// ServiceTierForTurn overrides the service tier only for the turn this
	// request starts ("default" for standard speed); it does not change the
	// thread's tier and is ignored when the request steers a turn (Rust
	// TurnStartParams::service_tier_for_turn).
	ServiceTierForTurn *string `json:"serviceTierForTurn,omitempty"`
	// RequestCountry overrides the trusted host country for this turn's
	// Codex-backend Responses requests ("XX" means explicitly unknown).
	RequestCountry *string `json:"requestCountry,omitempty"`
	// DirectOnlyToolNamespaces overrides the thread's direct-only Code Mode
	// namespaces for the turn this request starts. A nil pointer inherits the
	// thread configuration; a non-nil empty slice clears it for this turn.
	// Steering ignores the option because it targets an already-built turn.
	DirectOnlyToolNamespaces *[]string      `json:"-"`
	Effort                   *string        `json:"effort,omitempty"`
	Summary                  *string        `json:"summary,omitempty"`
	OutputSchema             any            `json:"outputSchema,omitempty"`
	CollaborationMode        map[string]any `json:"collaborationMode,omitempty"`
	// Deprecated: accepted for old app-server clients, but ignored by runtime.
	MultiAgentMode *string `json:"multiAgentMode,omitempty"`
	// CyberAccessProgram requests a workspace-authorized cyber program for this
	// turn (Rust `turn/start.cyberAccessProgram`, EXPERIMENTAL). Omission
	// preserves the backend's automatic behavior; the value never grants access,
	// and only the OpenAI provider records it (Rust TurnContext).
	CyberAccessProgram *CyberAccessProgram `json:"cyberAccessProgram,omitempty"`
	// CoreCyberAccessProgram is the core snake_case program an internally started
	// turn inherits (Rust `TurnStartOptions.cyber_access_program`): a spawned or
	// continued subagent turn copies the initiating turn's program. It is the
	// resolved, provider-gated value, so it is not a client-settable field.
	CoreCyberAccessProgram string                            `json:"-"`
	Personality            *string                           `json:"personality,omitempty"`
	PersonalitySet         bool                              `json:"-"`
	Config                 map[string]any                    `json:"config,omitempty"`
	BaseInstructions       *string                           `json:"baseInstructions,omitempty"`
	DeveloperInstructions  *string                           `json:"developerInstructions,omitempty"`
	AdditionalContext      map[string]AdditionalContextEntry `json:"additionalContext"`
	DynamicTools           []DynamicToolSpec                 `json:"dynamicTools,omitempty"`
	ExperimentalRawEvents  bool                              `json:"-"`
	// ParentTurnID is the turn that caused this new turn to start; RootTurnID
	// is the first turn in the chain of work that led to it (Rust #51415). Both
	// are optional client inputs on `turn/start` and are ignored when the
	// request adds input to an already-active turn.
	ParentTurnID string `json:"parentTurnId,omitempty"`
	RootTurnID   string `json:"rootTurnId,omitempty"`
	// InitiatingAgentPath is the agent path that initiated this turn (Rust
	// #51402 `TurnStartOptions.initiating_agent_path`): a turn started by a
	// triggered inter-agent communication records the sender's path. It is
	// harness-owned rather than a client input, so it is not serialized on the
	// wire (matching Rust, which never sends it in the Responses metadata).
	InitiatingAgentPath  string `json:"-"`
	AdditionalInputItems []any  `json:"-"`
	// AgentCommunicationTriggerTurns mirrors Rust's per-communication
	// `InterAgentCommunication::trigger_turn`. It is aligned with
	// AdditionalInputItems, so the accepted agent mail is recorded with the
	// same boundary flag Rust persists. Harness-owned, never serialized.
	AgentCommunicationTriggerTurns []bool `json:"-"`
	// AutomaticWake marks an internal turn started by queue-only inter-agent
	// mail (Rust `TurnStartKind::Automatic`). The runtime revalidates the
	// reservation after model discovery before any of its mail is consumed.
	AutomaticWake bool `json:"-"`
	// Trace carries the W3C trace context of the request that started this turn
	// (Rust TurnInputRequest::with_trace), so the model request continues the
	// caller's trace.
	Trace *protocol.W3CTraceContext `json:"-"`
}

func (p *TurnStartParams) CloneDynamicTools() []DynamicToolSpec {
	if p == nil || len(p.DynamicTools) == 0 {
		return nil
	}
	out := make([]DynamicToolSpec, len(p.DynamicTools))
	copy(out, p.DynamicTools)
	return out
}

func (p *TurnStartParams) MarshalJSON() ([]byte, error) {
	type turnStartParamsAlias TurnStartParams
	copied := turnStartParamsAlias(*p)
	// The host-side Prompt is a shorthand for an extra text input; the wire
	// shape carries it inside `input` and omits the internal `prompt` field.
	copied.Input = userInputsForJSONWithPrompt(p.Input, p.Prompt)
	if copied.Input == nil {
		copied.Input = []TurnUserInput{}
	}
	copied.Prompt = ""
	encoded, err := json.Marshal(&copied)
	if err != nil {
		return nil, err
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &object); err != nil {
		return nil, err
	}
	// These host-side/legacy fields are not part of the app-server turn/start
	// wire even though they retain JSON tags for local callers.
	for _, key := range []string{
		"responsesapiClientMetadata", "responsesapiClientMetadataPatch",
		"originator", "runtimeWorkspaceRoots", "multiAgentMode",
	} {
		delete(object, key)
	}
	if p.ServiceTierSet && p.ServiceTier == nil {
		// ServiceTierSet distinguishes an omitted field from an explicit null.
		object["serviceTier"] = json.RawMessage("null")
	}
	return json.Marshal(object)
}

func (p *TurnStartParams) UnmarshalJSON(data []byte) error {
	type turnStartParamsAlias TurnStartParams
	var decoded turnStartParamsAlias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if serviceTierRaw, ok := raw["serviceTier"]; ok {
		decoded.ServiceTierSet = true
		if strings.TrimSpace(string(serviceTierRaw)) == "null" {
			decoded.ServiceTier = nil
		} else {
			var serviceTier string
			if err := json.Unmarshal(serviceTierRaw, &serviceTier); err != nil {
				return err
			}
			decoded.ServiceTier = &serviceTier
		}
	}
	if _, ok := raw["personality"]; ok {
		decoded.PersonalitySet = true
	}
	*p = TurnStartParams(decoded)
	return nil
}

func (p *TurnStartParams) Validate() error {
	if p == nil || strings.TrimSpace(p.ThreadID) == "" {
		return fmt.Errorf("%w: threadId is required", ErrInvalidTurnRequest)
	}
	if err := ValidateDynamicTools(p.DynamicTools); err != nil {
		return err
	}
	if p.PromptCacheTTL != nil {
		ttl := strings.TrimSpace(*p.PromptCacheTTL)
		if ttl != "30m" && ttl != "12h" {
			return fmt.Errorf("%w: promptCacheTtl must be 30m or 12h", ErrInvalidTurnRequest)
		}
		p.PromptCacheTTL = &ttl
	}
	if err := validateRuntimeWorkspaceRoots(p.RuntimeWorkspaceRoots); err != nil {
		return err
	}
	if err := validateTurnEnvironmentCWDs(p.Environments); err != nil {
		return err
	}
	if p.RequestCountry != nil {
		if _, err := protocol.ParseRequestCountry(*p.RequestCountry); err != nil {
			return err
		}
	}
	if p.ToolOutput != nil {
		if strings.TrimSpace(p.ToolOutput.Name) == "" {
			return fmt.Errorf("%w: toolOutput.name must not be empty", ErrInvalidTurnRequest)
		}
		if strings.TrimSpace(p.Prompt) != "" || len(p.Input) > 0 {
			return fmt.Errorf("%w: toolOutput cannot be combined with nonempty input", ErrInvalidTurnRequest)
		}
		if p.ToolOutput.Kind != nil {
			value, ok := p.ToolOutput.Kind.(string)
			if !ok || value != p.ToolOutput.KindValue() || p.ToolOutput.KindValue() == "" {
				return fmt.Errorf("%w: toolOutput.kind must be toolResult, delegation, or automation", ErrInvalidTurnRequest)
			}
		}
		if p.ToolOutput.IsPrompt() && p.ToolOutput.Output.Items != nil {
			return fmt.Errorf("%w: toolOutput.output must be a string when toolOutput.kind is delegation or automation", ErrInvalidTurnRequest)
		}
		if p.ToolOutput.Output.Items != nil && p.ToolOutput.Output.Text != "" {
			return fmt.Errorf("%w: toolOutput.output must be either text or content items", ErrInvalidTurnRequest)
		}
		if actualChars := p.ToolOutput.Output.TextCharCount(); actualChars > MaxUserInputTextChars {
			return &InputTooLargeError{
				MaxChars:    MaxUserInputTextChars,
				ActualChars: actualChars,
			}
		}
		for _, item := range p.ToolOutput.Output.Items {
			if item.Type != "input_image" {
				continue
			}
			if strings.TrimSpace(item.FileID) == "" && isRemoteImageURL(item.ImageURL) {
				return fmt.Errorf("%w: %s", ErrInvalidTurnRequest, remoteImageURLError)
			}
		}
	}
	if err := validateUserInputTextLimit(p.Prompt, p.Input); err != nil {
		return err
	}
	if err := rejectConfigurationUpdateInput(p.Input); err != nil {
		return err
	}
	// Rust validates context names after the app-server's input-length checks.
	if err := ValidateAdditionalContext(p.AdditionalContext); err != nil {
		return err
	}
	return nil
}

// maxTurnEnvironmentCWDBytes mirrors Rust ThreadManager's
// MAX_TURN_ENVIRONMENT_CWD_BYTES (8 KiB, #39040): pathological selected working
// directories are rejected at the environment-selection boundary.
const maxTurnEnvironmentCWDBytes = 8 * 1024

func validateTurnEnvironmentCWDs(environments []map[string]any) error {
	for _, environment := range environments {
		cwd, _ := environment["cwd"].(string)
		if len(cwd) > maxTurnEnvironmentCWDBytes {
			return fmt.Errorf("%w: turn environment working directory exceeds the maximum size", ErrInvalidTurnRequest)
		}
	}
	return nil
}

func validateRuntimeWorkspaceRoots(roots []string) error {
	for _, root := range roots {
		if !isAbsoluteRuntimeWorkspaceRoot(root) {
			return fmt.Errorf("%w: runtimeWorkspaceRoots must contain absolute paths: %s", ErrInvalidTurnRequest, strings.TrimSpace(root))
		}
	}
	return nil
}

// isAbsoluteRuntimeWorkspaceRoot applies the host's path rules. Rust #62377
// keeps the roots as native path strings on the wire and validates them on the
// server, so a path from another platform is rejected here.
func isAbsoluteRuntimeWorkspaceRoot(value string) bool {
	return filepath.IsAbs(strings.TrimSpace(value))
}

func asciiLetter(value byte) bool {
	return (value >= 'A' && value <= 'Z') || (value >= 'a' && value <= 'z')
}

type TurnSteerParams struct {
	ThreadID            string          `json:"threadId"`
	ExpectedTurnID      string          `json:"expectedTurnId"`
	Input               []TurnUserInput `json:"input,omitempty"`
	Prompt              string          `json:"prompt,omitempty"`
	ApprovalsReviewer   *string         `json:"approvalsReviewer,omitempty"`
	ClientUserMessageID string          `json:"clientUserMessageId,omitempty"`
	// AdmittedUserItemUUID is assigned by TurnService when a nonempty
	// TurnInput::UserInput is admitted (Rust #70194). Hosts never set it.
	AdmittedUserItemUUID string `json:"-"`
	admittedTurnID       string
	admittedUUID         string
	// UsedDictation records the steer's per-input provenance after the metadata
	// key is removed before sampling (Rust #61215 codex_app_used_dictation).
	UsedDictation *bool `json:"-"`
	// UserInputExtensionData is host-only data delivered with this steer's
	// user-message completion (Rust #59455). It is never model-visible or
	// persisted.
	UserInputExtensionData map[string]any `json:"-"`
	// RealtimeHandoffProvenance is the host-only realtime provenance of the input
	// this steer accepts (Rust #62251 CodexHarnessMetadata::realtime_handoff). It
	// is persisted beside the model user message, never on the wire.
	RealtimeHandoffProvenance map[string]any    `json:"-"`
	ResponsesAPIMetadata      map[string]string `json:"responsesapiClientMetadata,omitempty"`
	// ResponsesAPIMetadataPatch adds or overwrites individual client
	// metadata entries without replacing the map. It is applied after
	// ResponsesAPIMetadata when both are supplied (Rust #54053).
	ResponsesAPIMetadataPatch map[string]string                 `json:"responsesapiClientMetadataPatch,omitempty"`
	AdditionalContext         map[string]AdditionalContextEntry `json:"additionalContext,omitempty"`
}

func (p *TurnSteerParams) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ThreadID            string          `json:"threadId"`
		ClientUserMessageID string          `json:"clientUserMessageId,omitempty"`
		Input               []TurnUserInput `json:"input"`
		ExpectedTurnID      string          `json:"expectedTurnId"`
		ApprovalsReviewer   *string         `json:"approvalsReviewer,omitempty"`
		// Rust #62602 keeps Option semantics on the wire: null keeps the current
		// context set, an empty map clears it.
		AdditionalContext map[string]AdditionalContextEntry `json:"additionalContext"`
	}{
		ThreadID:            p.ThreadID,
		ClientUserMessageID: p.ClientUserMessageID,
		Input:               userInputsForJSONWithPrompt(p.Input, p.Prompt),
		ExpectedTurnID:      p.ExpectedTurnID,
		ApprovalsReviewer:   p.ApprovalsReviewer,
		AdditionalContext:   p.AdditionalContext,
	})
}

func (p *TurnSteerParams) Validate() error {
	if p == nil || strings.TrimSpace(p.ThreadID) == "" {
		return fmt.Errorf("%w: threadId is required", ErrInvalidTurnRequest)
	}
	if strings.TrimSpace(p.ExpectedTurnID) == "" {
		return fmt.Errorf("%w: expectedTurnId must not be empty", ErrInvalidTurnRequest)
	}
	if err := validateUserInputTextLimit(p.Prompt, p.Input); err != nil {
		return err
	}
	if err := rejectConfigurationUpdateInput(p.Input); err != nil {
		return err
	}
	// Rust validates context names after the app-server's input-length checks.
	if err := ValidateAdditionalContext(p.AdditionalContext); err != nil {
		return err
	}
	return nil
}

func rejectConfigurationUpdateInput(inputs []TurnUserInput) error {
	for _, input := range inputs {
		if strings.EqualFold(strings.TrimSpace(input.Type), "configuration_update") {
			return fmt.Errorf("%w: configuration_update cannot be supplied as turn input", ErrInvalidTurnRequest)
		}
	}
	return nil
}

type TurnInterruptParams struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
}

func (p *TurnInterruptParams) Validate() error {
	if p == nil || strings.TrimSpace(p.ThreadID) == "" || strings.TrimSpace(p.TurnID) == "" {
		return fmt.Errorf("%w: threadId and turnId are required", ErrInvalidTurnRequest)
	}
	return nil
}

type TurnCompleteParams struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	Status   string `json:"status,omitempty"`
}

func (p *TurnCompleteParams) Validate() error {
	if p == nil || strings.TrimSpace(p.ThreadID) == "" || strings.TrimSpace(p.TurnID) == "" {
		return fmt.Errorf("%w: threadId and turnId are required", ErrInvalidTurnRequest)
	}
	return nil
}

type TurnStartResponse struct {
	Turn TurnRecord `json:"turn"`
	// UserItemUUID is the core-assigned admission id for the submitted user
	// input (Rust #70194 TurnInputSubmission::Started::user_item_uuid). It is
	// published to in-process callers, not on the app-server wire.
	UserItemUUID string `json:"-"`
}

type TurnSteerResponse struct {
	TurnID string `json:"turnId"`
	// UserItemUUID is the core-assigned admission id for this steer input
	// (Rust #70194 SteerSubmission::Steered::user_item_uuid). Hosts never
	// provide this value; it is returned for in-process correlation.
	UserItemUUID string `json:"-"`
}

// TurnSettingsUpdateParams mirrors the Rust turn/settings/update request
// (#42121). It applies model, effort, summary, service tier, approvals reviewer,
// and environment selections to one live turn without changing future turns.
type TurnSettingsUpdateParams struct {
	ThreadID          string  `json:"threadId"`
	TurnID            string  `json:"turnId"`
	ApprovalsReviewer *string `json:"approvalsReviewer,omitempty"`
	Model             *string `json:"model,omitempty"`
	Effort            *string `json:"effort,omitempty"`
	Summary           *string `json:"summary,omitempty"`
	ServiceTier       *string `json:"serviceTier,omitempty"`
	// ServiceTierSet distinguishes an omitted field from an explicit null:
	// null clears the requested tier, omission leaves it unchanged.
	ServiceTierSet bool `json:"-"`
	// Environments replaces the environment selection used by subsequent steps
	// of the active turn without changing the thread's saved default selection.
	// A non-nil empty slice explicitly selects no environments.
	Environments []map[string]any `json:"environments,omitempty"`
	// RequestCountry replaces the trusted host country for subsequent steps of
	// this turn without changing the thread default ("XX" means unknown).
	RequestCountry *string `json:"requestCountry,omitempty"`
}

func (p *TurnSettingsUpdateParams) MarshalJSON() ([]byte, error) {
	if p == nil {
		return []byte("null"), nil
	}
	type alias TurnSettingsUpdateParams
	data, err := json.Marshal((*alias)(p))
	if err != nil {
		return nil, err
	}
	var value map[string]any
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, err
	}
	if p.Environments != nil {
		value["environments"] = p.Environments
	}
	if p.ServiceTierSet {
		if p.ServiceTier == nil {
			value["serviceTier"] = nil
		} else {
			value["serviceTier"] = *p.ServiceTier
		}
	}
	return json.Marshal(value)
}

func (p *TurnSettingsUpdateParams) UnmarshalJSON(data []byte) error {
	type alias TurnSettingsUpdateParams
	var decoded alias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if serviceTierRaw, ok := raw["serviceTier"]; ok {
		decoded.ServiceTierSet = true
		if strings.TrimSpace(string(serviceTierRaw)) == "null" {
			decoded.ServiceTier = nil
		} else {
			var serviceTier string
			if err := json.Unmarshal(serviceTierRaw, &serviceTier); err != nil {
				return err
			}
			decoded.ServiceTier = &serviceTier
		}
	}
	*p = TurnSettingsUpdateParams(decoded)
	return nil
}

func (p *TurnSettingsUpdateParams) Validate() error {
	if p == nil || strings.TrimSpace(p.ThreadID) == "" {
		return fmt.Errorf("%w: threadId is required", ErrInvalidTurnRequest)
	}
	if strings.TrimSpace(p.TurnID) == "" {
		return fmt.Errorf("%w: turnId is required", ErrInvalidTurnRequest)
	}
	if p.ApprovalsReviewer == nil && p.Model == nil && p.Effort == nil && p.Summary == nil && !p.ServiceTierSet && p.ServiceTier == nil && p.Environments == nil && p.RequestCountry == nil {
		return fmt.Errorf("%w: at least one turn setting update is required", ErrInvalidTurnRequest)
	}
	if p.RequestCountry != nil {
		if _, err := protocol.ParseRequestCountry(*p.RequestCountry); err != nil {
			return err
		}
	}
	if err := validateTurnEnvironmentCWDs(p.Environments); err != nil {
		return err
	}
	return nil
}

// TurnSettingsUpdateStatus reports whether the target live turn accepted the
// update.
type TurnSettingsUpdateStatus string

const (
	// TurnSettingsUpdateStatusApplied means the settings were published for
	// subsequent captures.
	TurnSettingsUpdateStatusApplied TurnSettingsUpdateStatus = "applied"
	// TurnSettingsUpdateStatusTargetUnavailable means no matching live turn
	// remained available.
	TurnSettingsUpdateStatusTargetUnavailable TurnSettingsUpdateStatus = "targetUnavailable"
)

// TurnSettingsUpdateResponse mirrors Rust's TurnSettingsUpdateResponse.
type TurnSettingsUpdateResponse struct {
	Status TurnSettingsUpdateStatus `json:"status"`
}

type TurnInterruptResponse struct{}

type TurnRecord struct {
	ID       string `json:"id"`
	ThreadID string `json:"threadId"`
	Status   string `json:"status"`
	// ClientTurnID is the caller-supplied opaque turn id recorded on the turn.
	// Empty means absent and serializes as null.
	ClientTurnID string `json:"clientTurnId,omitempty"`
	// RootTurnID is the first turn in the chain of work that led to this turn
	// (Rust #51415). Empty means unknown (older history), serialized as null.
	RootTurnID  string          `json:"rootTurnId,omitempty"`
	Prompt      string          `json:"prompt,omitempty"`
	StartedAt   int64           `json:"startedAt"`
	CompletedAt *int64          `json:"completedAt"`
	Inputs      []TurnUserInput `json:"input,omitempty"`
}

func (r *TurnRecord) MarshalJSON() ([]byte, error) {
	status := normalizeTurnStatus(r.Status)
	return json.Marshal(struct {
		ID           string           `json:"id"`
		ClientTurnID *string          `json:"clientTurnId"`
		RootTurnID   *string          `json:"rootTurnId"`
		Items        []map[string]any `json:"items"`
		ItemsView    string           `json:"itemsView"`
		Status       string           `json:"status"`
		Error        any              `json:"error"`
		StartedAt    *int64           `json:"startedAt"`
		CompletedAt  *int64           `json:"completedAt"`
		DurationMS   *int64           `json:"durationMs"`
	}{
		ID:           r.ID,
		ClientTurnID: stringPtrIfNotEmpty(strings.TrimSpace(r.ClientTurnID)),
		RootTurnID:   stringPtrIfNotEmpty(r.RootTurnID),
		Items:        []map[string]any{},
		ItemsView:    "notLoaded",
		Status:       status,
		Error:        nil,
		StartedAt:    nil,
		CompletedAt:  r.CompletedAt,
	})
}

const (
	TurnStatusInProgress  = "inProgress"
	TurnStatusCompleted   = "completed"
	TurnStatusInterrupted = "interrupted"
	TurnStatusFailed      = "failed"
)

type AdditionalContextKind string

const (
	AdditionalContextUntrusted   AdditionalContextKind = "untrusted"
	AdditionalContextApplication AdditionalContextKind = "application"
)

// HookEncryptedContext is ciphertext a synchronous MCP SessionStart hook
// returned as an encrypted tool output (Rust #63474). It is host-only: it never
// crosses the app-server wire and is never rendered as text.
type HookEncryptedContext struct {
	// Name is the MCP tool that produced the ciphertext.
	Name string
	// Namespace is the tool's callable namespace, when known.
	Namespace string
	// Content is the opaque encrypted payload.
	Content string
}

type AdditionalContextEntry struct {
	Value string                `json:"value"`
	Kind  AdditionalContextKind `json:"kind"`
	// Name optionally labels untrusted context when it is rendered as an
	// agent-namespaced tool output (Rust #57279).
	Name *string `json:"name,omitempty"`
}

// maxAdditionalContextNameBytes mirrors the 64-byte bound Rust applies to an
// optional untrusted-context name.
const maxAdditionalContextNameBytes = 64

// AdditionalContextValidationError reports an invalid optional untrusted-context
// name (Rust AdditionalContextEntry::validate, #57181). Message is the exact
// text the app-server returns as a JSON-RPC invalid-request error.
type AdditionalContextValidationError struct {
	Message string
}

func (e *AdditionalContextValidationError) Error() string {
	if e == nil {
		return ErrInvalidTurnRequest.Error()
	}
	return fmt.Sprintf("%s: %s", ErrInvalidTurnRequest, e.Message)
}

func (e *AdditionalContextValidationError) Unwrap() error {
	return ErrInvalidTurnRequest
}

// Validate mirrors Rust AdditionalContextEntry::validate: a name is optional,
// only valid on untrusted context, and must match [a-z][a-z0-9_]{0,63}.
func (e AdditionalContextEntry) Validate() error {
	if e.Name == nil {
		return nil
	}
	if e.Kind == AdditionalContextApplication {
		return &AdditionalContextValidationError{Message: "additional context name is only supported for untrusted context"}
	}
	if !validAdditionalContextName(*e.Name) {
		return &AdditionalContextValidationError{Message: "additional context name must match [a-z][a-z0-9_]{0,63}"}
	}
	return nil
}

// validAdditionalContextName bounds the name by bytes, matching Rust's
// `name.len() > 64` check rather than a rune count.
func validAdditionalContextName(name string) bool {
	if len(name) == 0 || len(name) > maxAdditionalContextNameBytes {
		return false
	}
	for index := 0; index < len(name); index++ {
		char := name[index]
		if char >= 'a' && char <= 'z' {
			continue
		}
		if index > 0 && ((char >= '0' && char <= '9') || char == '_') {
			continue
		}
		return false
	}
	return true
}

// ValidateAdditionalContext reports the first invalid entry, visiting keys in
// the same order as Rust's BTreeMap so callers observe the same error.
func ValidateAdditionalContext(values map[string]AdditionalContextEntry) error {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := values[key].Validate(); err != nil {
			return err
		}
	}
	return nil
}

type TurnService struct {
	mu       sync.Mutex
	nextID   int
	reserved map[string]struct{}
	active   map[string]TurnRecord
	now      func() time.Time
}

func NewTurnService() *TurnService {
	return &TurnService{reserved: map[string]struct{}{}, active: map[string]TurnRecord{}, now: time.Now}
}

// AdmittedUserItemUUID returns the admission identity assigned to the live turn
// whose inputs live in params. The service stores the admission id in private
// per-params fields, so hosts can never inject or rewrite an admitted message id.
func (s *TurnService) AdmittedUserItemUUID(params *TurnStartParams) string {
	if s == nil || params == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	threadID := strings.TrimSpace(params.ThreadID)
	active, ok := s.active[threadID]
	if !ok || params.admittedTurnID == "" || strings.TrimSpace(params.admittedTurnID) != active.ID {
		return ""
	}
	return strings.TrimSpace(params.admittedUUID)
}

// AdmittedToolOutputResponseItemID returns the `fco_<uuidv7>` identity assigned
// to the live turn whose standalone toolOutput lives in params. The service
// verifies the private admission marker, so hosts cannot inject or rewrite it.
func (s *TurnService) AdmittedToolOutputResponseItemID(params *TurnStartParams) string {
	if s == nil || params == nil || params.ToolOutput == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	threadID := strings.TrimSpace(params.ThreadID)
	active, ok := s.active[threadID]
	if !ok || params.admittedTurnID == "" || strings.TrimSpace(params.admittedTurnID) != active.ID {
		return ""
	}
	return strings.TrimSpace(params.ToolOutputResponseItemID)
}

// ReserveExistingTurnIDs records turn IDs already persisted on a thread so a
// recovered process does not allocate one of them again. Sequential legacy IDs
// advance the generator past the highest reserved number.
func (s *TurnService) ReserveExistingTurnIDs(turnIDs []string) {
	if s == nil || len(turnIDs) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reserved == nil {
		s.reserved = map[string]struct{}{}
	}
	for _, raw := range turnIDs {
		turnID := strings.TrimSpace(raw)
		if turnID == "" {
			continue
		}
		s.reserved[turnID] = struct{}{}
		if n, ok := sequentialTurnNumber(turnID); ok && n > s.nextID {
			s.nextID = n
		}
	}
}

func sequentialTurnNumber(turnID string) (int, bool) {
	const prefix = "turn-"
	if !strings.HasPrefix(turnID, prefix) {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(turnID, prefix))
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func (s *TurnService) SetClock(clock func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if clock == nil {
		s.now = time.Now
		return
	}
	s.now = clock
}

func (s *TurnService) Start(params *TurnStartParams) (*TurnStartResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	// The core assigns identity on admission (Rust #70194). A caller cannot
	// inject a pre-admitted ID, and an empty submission cannot inherit one.
	params.AdmittedUserItemUUID = ""
	params.admittedTurnID = ""
	params.admittedUUID = ""
	params.ToolOutputResponseItemID = ""
	s.mu.Lock()
	defer s.mu.Unlock()
	var turnID string
	for {
		candidate, err := uuid.NewV7()
		if err != nil {
			return nil, fmt.Errorf("generate turn id: %w", err)
		}
		turnID = candidate.String()
		if _, reserved := s.reserved[turnID]; !reserved {
			break
		}
	}
	turn := TurnRecord{
		ID:           turnID,
		ThreadID:     params.ThreadID,
		Status:       TurnStatusInProgress,
		ClientTurnID: strings.TrimSpace(params.ClientTurnID),
		RootTurnID:   firstNonEmpty(strings.TrimSpace(params.RootTurnID), turnID),
		Prompt:       firstNonEmpty(params.Prompt, textFromInputs(params.Input)),
		StartedAt:    s.now().UTC().Unix(),
		Inputs:       append([]TurnUserInput(nil), params.Input...),
	}
	s.active[params.ThreadID] = turn
	admittedUUID := admittedUserItemUUID(params.Prompt, params.Input, params.ToolOutput != nil, params.RealtimeHandoffProvenance)
	params.AdmittedUserItemUUID = admittedUUID
	params.admittedTurnID = turnID
	params.admittedUUID = admittedUUID
	if params.ToolOutput != nil {
		params.ToolOutputResponseItemID = newToolOutputResponseItemID()
	}
	return &TurnStartResponse{Turn: turn, UserItemUUID: admittedUUID}, nil
}

func (s *TurnService) Steer(params *TurnSteerParams) (*TurnSteerResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	params.AdmittedUserItemUUID = ""
	params.admittedTurnID = ""
	params.admittedUUID = ""
	s.mu.Lock()
	defer s.mu.Unlock()
	turn, ok := s.active[params.ThreadID]
	if !ok {
		return nil, ErrNoActiveTurnToSteer
	}
	if turn.ID != params.ExpectedTurnID {
		return nil, fmt.Errorf("%w: expected active turn id `%s` but found `%s`", ErrExpectedTurnMismatch, params.ExpectedTurnID, turn.ID)
	}
	admittedUUID := admittedUserItemUUID(params.Prompt, params.Input, false, params.RealtimeHandoffProvenance)
	params.AdmittedUserItemUUID = admittedUUID
	params.admittedTurnID = turn.ID
	params.admittedUUID = admittedUUID
	return &TurnSteerResponse{TurnID: turn.ID, UserItemUUID: admittedUUID}, nil
}

// newToolOutputResponseItemID mirrors Rust's assign_missing_item_id for a
// standalone FunctionCallOutput: id_prefix is `fco`, suffixed with UUIDv7.
func newToolOutputResponseItemID() string {
	if generated, err := uuid.NewV7(); err == nil {
		return "fco_" + generated.String()
	}
	return "fco_" + uuid.NewString()
}

// admittedUserItemUUID implements the core admission identity from Rust #70194:
// only a nonempty TurnInput::UserInput receives an id, and realtime handoffs
// reuse their already-advertised event UUID. Empty inputs and raw Responses
// items (including standalone toolOutput) receive none. Every other submission
// gets a fresh UUIDv7 so identical text and client ids remain distinct.
func admittedUserItemUUID(prompt string, inputs []TurnUserInput, standaloneToolOutput bool, realtimeProvenance map[string]any) string {
	if standaloneToolOutput || (strings.TrimSpace(prompt) == "" && len(inputs) == 0) {
		return ""
	}
	if realtimeProvenance != nil {
		if raw, ok := realtimeProvenance["event_id"].(string); ok {
			if parsed, err := uuid.Parse(strings.TrimSpace(raw)); err == nil {
				return parsed.String()
			}
		}
	}
	if generated, err := uuid.NewV7(); err == nil {
		return generated.String()
	}
	return uuid.NewString()
}

// turnUserInputsHaveUserContent mirrors Rust TurnInput::UserInput's nonempty
// input-vector check (#70194). Admission looks at whether the submitted input
// vector is empty; later model-content projection may skip control entries such
// as skill and mention, but the admitted user message still receives an id.
func turnUserInputsHaveUserContent(inputs []TurnUserInput) bool {
	return len(inputs) > 0
}

func (s *TurnService) Interrupt(params *TurnInterruptParams) (*TurnInterruptResponse, error) {
	if err := params.Validate(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	turn, ok := s.active[params.ThreadID]
	if !ok {
		return nil, ErrNoActiveTurnToInterrupt
	}
	if turn.ID != params.TurnID {
		return nil, fmt.Errorf("%w: expected active turn id %s but found %s", ErrInterruptTurnMismatch, params.TurnID, turn.ID)
	}
	delete(s.active, params.ThreadID)
	return &TurnInterruptResponse{}, nil
}

func (s *TurnService) Complete(params *TurnCompleteParams) error {
	if err := params.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	turn, ok := s.active[params.ThreadID]
	if !ok {
		return nil
	}
	if turn.ID != params.TurnID {
		return fmt.Errorf("active turn mismatch: expected %s, got %s", params.TurnID, turn.ID)
	}
	delete(s.active, params.ThreadID)
	return nil
}

func normalizeTurnStatus(status string) string {
	switch strings.TrimSpace(status) {
	case "", "running":
		return TurnStatusInProgress
	case TurnStatusInProgress, TurnStatusCompleted, TurnStatusInterrupted, TurnStatusFailed:
		return status
	default:
		return status
	}
}

func userInputsForJSON(values []TurnUserInput) []TurnUserInput {
	out := append([]TurnUserInput(nil), values...)
	if out == nil {
		return []TurnUserInput{}
	}
	return out
}

func userInputsForJSONWithPrompt(values []TurnUserInput, prompt string) []TurnUserInput {
	out := userInputsForJSON(values)
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return out
	}
	input := TurnUserInput{Type: "text", Text: prompt}
	return append([]TurnUserInput{input}, out...)
}

func validateUserInputTextLimit(prompt string, inputs []TurnUserInput) error {
	actualChars := userInputTextChars(prompt, inputs)
	if actualChars > MaxUserInputTextChars {
		return &InputTooLargeError{
			MaxChars:    MaxUserInputTextChars,
			ActualChars: actualChars,
		}
	}
	return nil
}

func userInputTextChars(prompt string, inputs []TurnUserInput) int {
	total := utf8.RuneCountInString(strings.TrimSpace(prompt))
	for _, input := range inputs {
		if !turnUserInputCountsAsText(input) {
			continue
		}
		total += utf8.RuneCountInString(input.Text)
	}
	return total
}

func turnUserInputCountsAsText(input TurnUserInput) bool {
	inputType := strings.TrimSpace(input.Type)
	return inputType == "" || inputType == "text"
}

func cloneStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func textFromInputs(inputs []TurnUserInput) string {
	parts := []string{}
	for _, input := range inputs {
		if strings.TrimSpace(input.Text) != "" {
			parts = append(parts, strings.TrimSpace(input.Text))
		}
	}
	return strings.Join(parts, "\n")
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
