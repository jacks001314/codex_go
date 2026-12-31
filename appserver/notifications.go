package appserver

import (
	"encoding/json"

	"codex_go/auth"
	"codex_go/model"
	"codex_go/protocol"
	"codex_go/realtime"
)

type ThreadItemPayload map[string]any

const (
	NotificationItemStarted                         NotificationMethod = "item/started"
	NotificationItemCompleted                       NotificationMethod = "item/completed"
	NotificationAgentMessageDelta                   NotificationMethod = "item/agentMessage/delta"
	NotificationReasoningTextDelta                  NotificationMethod = "item/reasoning/textDelta"
	NotificationReasoningSummaryPartAdded           NotificationMethod = "item/reasoning/summaryPartAdded"
	NotificationReasoningSummaryTextDelta           NotificationMethod = "item/reasoning/summaryTextDelta"
	NotificationPlanDelta                           NotificationMethod = "item/plan/delta"
	NotificationFileChangeOutputDelta               NotificationMethod = "item/fileChange/outputDelta"
	NotificationFileChangePatchUpdated              NotificationMethod = "item/fileChange/patchUpdated"
	NotificationItemGuardianApprovalReviewStarted   NotificationMethod = "item/autoApprovalReview/started"
	NotificationItemGuardianApprovalReviewCompleted NotificationMethod = "item/autoApprovalReview/completed"
	NotificationStrictReviewRequired                NotificationMethod = "autoApprovalReview/strictReviewRequired"
	NotificationRawResponseItemCompleted            NotificationMethod = "rawResponseItem/completed"
	NotificationRawResponseCompleted                NotificationMethod = "rawResponse/completed"
	NotificationHookStarted                         NotificationMethod = "hook/started"
	NotificationHookCompleted                       NotificationMethod = "hook/completed"
	NotificationExternalAgentConfigImportProgress   NotificationMethod = "externalAgentConfig/import/progress"
	NotificationExternalAgentConfigImportCompleted  NotificationMethod = "externalAgentConfig/import/completed"
	NotificationTurnDiffUpdated                     NotificationMethod = "turn/diff/updated"
	NotificationTurnPlanUpdated                     NotificationMethod = "turn/plan/updated"
	NotificationTurnModerationMetadata              NotificationMethod = "turn/moderationMetadata"
	NotificationContextCompacted                    NotificationMethod = "thread/compacted"
	NotificationMCPServerStatusUpdated              NotificationMethod = "mcpServer/startupStatus/updated"
	NotificationMCPToolCallProgress                 NotificationMethod = "item/mcpToolCall/progress"
	NotificationMCPServerOauthLoginCompleted        NotificationMethod = "mcpServer/oauthLogin/completed"
	NotificationMCPServerEventStream                NotificationMethod = "mcpServer/event/stream/notification"
	NotificationWindowsSandboxSetupCompleted        NotificationMethod = "windowsSandbox/setupCompleted"
	NotificationWindowsWorldWritableWarning         NotificationMethod = "windows/worldWritableWarning"
	NotificationFSChanged                           NotificationMethod = "fs/changed"
	NotificationCommandExecOutputDelta              NotificationMethod = "command/exec/outputDelta"
	NotificationCommandExecutionOutputDelta         NotificationMethod = "item/commandExecution/outputDelta"
	NotificationTerminalInteraction                 NotificationMethod = "item/commandExecution/terminalInteraction"
	NotificationServerRequestResolved               NotificationMethod = "serverRequest/resolved"
	NotificationProcessOutputDelta                  NotificationMethod = "process/outputDelta"
	NotificationProcessExited                       NotificationMethod = "process/exited"
	NotificationGuardianWarning                     NotificationMethod = "guardianWarning"
	NotificationModelSafetyBufferingUpdated         NotificationMethod = "model/safetyBuffering/updated"
	NotificationMcpServerStatusUpdated              NotificationMethod = NotificationMCPServerStatusUpdated
	NotificationMcpToolCallProgress                 NotificationMethod = NotificationMCPToolCallProgress
	NotificationMcpServerOauthLoginCompleted        NotificationMethod = NotificationMCPServerOauthLoginCompleted
	NotificationMcpServerEventStream                NotificationMethod = NotificationMCPServerEventStream
	NotificationFsChanged                           NotificationMethod = NotificationFSChanged
	NotificationThreadRealtimeSdp                   NotificationMethod = NotificationThreadRealtimeSDP
	NotificationThreadQueueChanged                  NotificationMethod = "thread/queue/changed"
	NotificationThreadReverted                      NotificationMethod = "thread/reverted"
	NotificationThreadSectionChanged                NotificationMethod = "thread/section/changed"
)

// NotificationThreadSearchPartial streams best-effort provisional matches for
// `thread/search/stream` on the requesting connection (Rust #62132). Splitting
// it out of the block above keeps that table's alignment stable.
const NotificationThreadSearchPartial NotificationMethod = "thread/search/partial"

type ErrorNotification struct {
	Error     TurnError `json:"error"`
	WillRetry bool      `json:"willRetry"`
	ThreadID  string    `json:"threadId"`
	TurnID    string    `json:"turnId"`
}

type ItemStartedNotification struct {
	Item        ThreadItemPayload `json:"item"`
	ThreadID    string            `json:"threadId"`
	TurnID      string            `json:"turnId"`
	StartedAtMS int64             `json:"startedAtMs"`

	// inProcessItem preserves the structured ThreadItem (including json:"-"
	// fields such as intelligentUI) for the live projection before the wire
	// payload map is produced. Rust stores the structured item directly on the
	// notification.
	inProcessItem *ThreadItem
}

type ItemCompletedNotification struct {
	Item     ThreadItemPayload `json:"item"`
	ThreadID string            `json:"threadId"`
	TurnID   string            `json:"turnId"`
	// ContentTokenCount is the producer-supplied native content-token count for
	// a completed assistant message, including any sampled footer (Rust
	// #59041). Null when unavailable; never part of the stored thread item.
	ContentTokenCount *uint64 `json:"contentTokenCount"`
	CompletedAtMS     int64   `json:"completedAtMs"`

	// inProcessItem preserves the structured ThreadItem for the live projection.
	inProcessItem *ThreadItem
}

type TurnStartedNotification struct {
	ThreadID string `json:"threadId"`
	Turn     Turn   `json:"turn"`
}

type TurnCompletedNotification struct {
	ThreadID string `json:"threadId"`
	Turn     Turn   `json:"turn"`
}

type AccountRateLimitsUpdatedNotification struct {
	RateLimits auth.RateLimitSnapshot `json:"rateLimits"`
}

type ThreadTokenUsageUpdatedNotification struct {
	ThreadID   string     `json:"threadId"`
	TurnID     string     `json:"turnId"`
	TokenUsage TokenUsage `json:"tokenUsage"`
}

type TokenUsage struct {
	InputTokens           int64 `json:"inputTokens"`
	CachedInputTokens     int64 `json:"cachedInputTokens,omitempty"`
	CacheWriteInputTokens int64 `json:"cacheWriteInputTokens,omitempty"`
	OutputTokens          int64 `json:"outputTokens"`
	ReasoningOutputTokens int64 `json:"reasoningOutputTokens,omitempty"`
	TotalTokens           int64 `json:"totalTokens"`
	Total                 *TokenUsageBreakdown
	Last                  *TokenUsageBreakdown
	ModelContextWindow    *int64
}

type TokenUsageBreakdown struct {
	TotalTokens           int64 `json:"totalTokens"`
	InputTokens           int64 `json:"inputTokens"`
	CachedInputTokens     int64 `json:"cachedInputTokens"`
	CacheWriteInputTokens int64 `json:"cacheWriteInputTokens"`
	OutputTokens          int64 `json:"outputTokens"`
	ReasoningOutputTokens int64 `json:"reasoningOutputTokens"`
}

func (u *TokenUsage) MarshalJSON() ([]byte, error) {
	last := tokenUsageBreakdownFromUsage(u)
	if u != nil && u.Last != nil {
		last = cloneTokenUsageBreakdownPtr(u.Last)
	}
	total := cloneTokenUsageBreakdownPtr(last)
	if u != nil && u.Total != nil {
		total = cloneTokenUsageBreakdownPtr(u.Total)
	}
	var modelContextWindow *int64
	if u != nil {
		modelContextWindow = cloneInt64PtrAppserver(u.ModelContextWindow)
	}
	return json.Marshal(struct {
		Total              *TokenUsageBreakdown `json:"total"`
		Last               *TokenUsageBreakdown `json:"last"`
		ModelContextWindow *int64               `json:"modelContextWindow"`
	}{
		Total:              total,
		Last:               last,
		ModelContextWindow: modelContextWindow,
	})
}

// UnmarshalJSON accepts the app-server's `{total,last,modelContextWindow}`
// shape as well as the flat counters older records used. Total is synthesized
// from the flat counters when the breakdown is absent so remote clients see the
// same totals Rust reports (TurnTokenUsage::total).
func (u *TokenUsage) UnmarshalJSON(data []byte) error {
	var wire struct {
		Total                 *TokenUsageBreakdown `json:"total"`
		Last                  *TokenUsageBreakdown `json:"last"`
		ModelContextWindow    *int64               `json:"modelContextWindow"`
		InputTokens           *int64               `json:"inputTokens"`
		CachedInputTokens     *int64               `json:"cachedInputTokens"`
		CacheWriteInputTokens *int64               `json:"cacheWriteInputTokens"`
		OutputTokens          *int64               `json:"outputTokens"`
		ReasoningOutputTokens *int64               `json:"reasoningOutputTokens"`
		TotalTokens           *int64               `json:"totalTokens"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	u.Total = wire.Total
	u.Last = wire.Last
	u.ModelContextWindow = wire.ModelContextWindow
	flat := wire.InputTokens != nil || wire.CachedInputTokens != nil || wire.CacheWriteInputTokens != nil ||
		wire.OutputTokens != nil || wire.ReasoningOutputTokens != nil || wire.TotalTokens != nil
	if !flat {
		return nil
	}
	if wire.InputTokens != nil {
		u.InputTokens = *wire.InputTokens
	}
	if wire.CachedInputTokens != nil {
		u.CachedInputTokens = *wire.CachedInputTokens
	}
	if wire.CacheWriteInputTokens != nil {
		u.CacheWriteInputTokens = *wire.CacheWriteInputTokens
	}
	if wire.OutputTokens != nil {
		u.OutputTokens = *wire.OutputTokens
	}
	if wire.ReasoningOutputTokens != nil {
		u.ReasoningOutputTokens = *wire.ReasoningOutputTokens
	}
	if wire.TotalTokens != nil {
		u.TotalTokens = *wire.TotalTokens
	}
	if u.Total == nil {
		u.Total = tokenUsageBreakdownFromUsage(u)
	}
	return nil
}

func tokenUsageBreakdownFromUsage(u *TokenUsage) *TokenUsageBreakdown {
	if u == nil {
		return &TokenUsageBreakdown{}
	}
	total := u.TotalTokens
	if total == 0 {
		total = u.InputTokens + u.OutputTokens
	}
	return &TokenUsageBreakdown{
		TotalTokens:           total,
		InputTokens:           u.InputTokens,
		CachedInputTokens:     u.CachedInputTokens,
		CacheWriteInputTokens: u.CacheWriteInputTokens,
		OutputTokens:          u.OutputTokens,
		ReasoningOutputTokens: u.ReasoningOutputTokens,
	}
}

func cloneTokenUsageBreakdownPtr(value *TokenUsageBreakdown) *TokenUsageBreakdown {
	if value == nil {
		return &TokenUsageBreakdown{}
	}
	clone := *value
	if clone.TotalTokens == 0 {
		clone.TotalTokens = clone.InputTokens + clone.OutputTokens
	}
	return &clone
}

type SkillsChangedNotification struct{}

type WarningNotification struct {
	Message  string  `json:"message"`
	ThreadID *string `json:"threadId,omitempty"`
}

func (n *WarningNotification) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ThreadID *string `json:"threadId"`
		Message  string  `json:"message"`
	}{
		ThreadID: cloneStringPtrAppserver(n.ThreadID),
		Message:  n.Message,
	})
}

type GuardianWarningNotification struct {
	ThreadID string `json:"threadId"`
	Message  string `json:"message"`
}

type DeprecationNoticeNotification struct {
	Summary string  `json:"summary"`
	Details *string `json:"details"`
	Message string  `json:"message,omitempty"`
}

func (n *DeprecationNoticeNotification) MarshalJSON() ([]byte, error) {
	summary := n.Summary
	if summary == "" {
		summary = n.Message
	}
	return json.Marshal(struct {
		Summary string  `json:"summary"`
		Details *string `json:"details"`
	}{
		Summary: summary,
		Details: cloneStringPtrAppserver(n.Details),
	})
}

// ModelListChangedNotification mirrors Rust v2::ModelListChangedNotification (#70606):
// the default provider or its model list changed. Repeat model/list with the
// same filters and no cursor to start from the first page.
type ModelListChangedNotification struct {
	ModelProvider string `json:"modelProvider"`
}

type ModelReroutedNotification struct {
	ThreadID  string `json:"threadId"`
	TurnID    string `json:"turnId"`
	FromModel string `json:"fromModel"`
	ToModel   string `json:"toModel"`
	Reason    string `json:"reason"`
}

type ModelRerouteReason string

const ModelRerouteReasonHighRiskCyberActivity ModelRerouteReason = "highRiskCyberActivity"

// AuthRecoveryNotification mirrors Rust v2::AuthRecoveryNotification (#41239):
// surfaced when a model provider needs the user to re-authenticate and when
// recovery completes.
type AuthRecoveryNotification struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	Provider string `json:"provider"`
	Message  string `json:"message"`
}

type ModelVerification string

const ModelVerificationTrustedAccessForCyber ModelVerification = "trustedAccessForCyber"

type ModelVerificationNotification struct {
	ThreadID      string              `json:"threadId"`
	TurnID        string              `json:"turnId"`
	Verifications []ModelVerification `json:"verifications"`
}

func (n *ModelVerificationNotification) MarshalJSON() ([]byte, error) {
	verifications := append([]ModelVerification(nil), n.Verifications...)
	if verifications == nil {
		verifications = []ModelVerification{}
	}
	return json.Marshal(struct {
		ThreadID      string              `json:"threadId"`
		TurnID        string              `json:"turnId"`
		Verifications []ModelVerification `json:"verifications"`
	}{
		ThreadID:      n.ThreadID,
		TurnID:        n.TurnID,
		Verifications: verifications,
	})
}

type ModelSafetyBufferingUpdatedNotification struct {
	ThreadID        string   `json:"threadId"`
	TurnID          string   `json:"turnId"`
	Model           string   `json:"model"`
	UseCases        []string `json:"useCases"`
	Reasons         []string `json:"reasons"`
	ShowBufferingUI bool     `json:"showBufferingUi"`
	FasterModel     *string  `json:"fasterModel"`
}

func (n *ModelSafetyBufferingUpdatedNotification) MarshalJSON() ([]byte, error) {
	useCases := append([]string(nil), n.UseCases...)
	if useCases == nil {
		useCases = []string{}
	}
	reasons := append([]string(nil), n.Reasons...)
	if reasons == nil {
		reasons = []string{}
	}
	return json.Marshal(struct {
		ThreadID        string   `json:"threadId"`
		TurnID          string   `json:"turnId"`
		Model           string   `json:"model"`
		UseCases        []string `json:"useCases"`
		Reasons         []string `json:"reasons"`
		ShowBufferingUI bool     `json:"showBufferingUi"`
		FasterModel     *string  `json:"fasterModel"`
	}{
		ThreadID:        n.ThreadID,
		TurnID:          n.TurnID,
		Model:           n.Model,
		UseCases:        useCases,
		Reasons:         reasons,
		ShowBufferingUI: n.ShowBufferingUI,
		FasterModel:     cloneStringPtrAppserver(n.FasterModel),
	})
}

type FuzzyFileSearchSessionUpdatedNotification struct {
	SessionID string `json:"sessionId"`
	Query     string `json:"query"`
	Files     []any  `json:"files"`
}

func (n *FuzzyFileSearchSessionUpdatedNotification) MarshalJSON() ([]byte, error) {
	files := append([]any(nil), n.Files...)
	if files == nil {
		files = []any{}
	}
	return json.Marshal(struct {
		SessionID string `json:"sessionId"`
		Query     string `json:"query"`
		Files     []any  `json:"files"`
	}{
		SessionID: n.SessionID,
		Query:     n.Query,
		Files:     files,
	})
}

type FuzzyFileSearchSessionCompletedNotification struct {
	SessionID string `json:"sessionId"`
}

type ThreadRealtimeStartedNotification struct {
	ThreadID          string  `json:"threadId"`
	Version           string  `json:"version"`
	RealtimeSessionID *string `json:"realtimeSessionId"`
}

type ThreadRealtimeItemAddedNotification struct {
	ThreadID string `json:"threadId"`
	Item     any    `json:"item"`
}

// ThreadRealtimeItem is a thread-scoped realtime item in the canonical
// timeline. The realtime reducer owns the wire shape, so the app-server carries
// it verbatim.
type ThreadRealtimeItem = realtime.RealtimeItem

// ThreadRealtimeItemStartedNotification reports a canonical timeline item that
// started streaming.
type ThreadRealtimeItemStartedNotification struct {
	ThreadID string             `json:"threadId"`
	Item     ThreadRealtimeItem `json:"item"`
}

// ThreadRealtimeItemCompletedNotification reports a canonical timeline item
// published after its content completed.
type ThreadRealtimeItemCompletedNotification struct {
	ThreadID string             `json:"threadId"`
	Item     ThreadRealtimeItem `json:"item"`
}

// ThreadRealtimeItemTranscriptDeltaNotification reports text appended to an
// active realtime transcript item.
type ThreadRealtimeItemTranscriptDeltaNotification struct {
	ThreadID string `json:"threadId"`
	ItemID   string `json:"itemId"`
	Delta    string `json:"delta"`
}

type ThreadRealtimeTranscriptDeltaNotification struct {
	ThreadID string `json:"threadId"`
	Role     string `json:"role"`
	Delta    string `json:"delta"`
}

type ThreadRealtimeTranscriptDoneNotification struct {
	ThreadID string `json:"threadId"`
	Role     string `json:"role"`
	Text     string `json:"text"`
}

type ThreadRealtimeAudioChunk struct {
	Data              string  `json:"data"`
	ItemID            *string `json:"itemId"`
	NumChannels       uint16  `json:"numChannels"`
	SampleRate        uint32  `json:"sampleRate"`
	SamplesPerChannel *uint32 `json:"samplesPerChannel"`
}

type ThreadRealtimeOutputAudioDeltaNotification struct {
	ThreadID string                   `json:"threadId"`
	Audio    ThreadRealtimeAudioChunk `json:"audio"`
}

type ThreadRealtimeSDPNotification struct {
	ThreadID string `json:"threadId"`
	SDP      string `json:"sdp"`
}

type ThreadRealtimeErrorNotification struct {
	ThreadID string `json:"threadId"`
	Message  string `json:"message"`
}

type ThreadRealtimeClosedNotification struct {
	ThreadID string  `json:"threadId"`
	Reason   *string `json:"reason"`
}

type DeltaNotification struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	ItemID   string `json:"itemId"`
	Delta    string `json:"delta"`
}

// AgentMessageDeltaNotification carries a plain text delta plus, in process
// only, the encoded extension changes a renderer produced for the same
// message (Rust #69534 delta_encoded). The encoded value is skipped on the
// wire, so the notification shape matches the plain delta notification.
type AgentMessageDeltaNotification struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	ItemID   string `json:"itemId"`
	Delta    string `json:"delta"`
	// deltaEncoded is the renderer's encoded delta payload. It is in-process
	// only and never serialized.
	deltaEncoded *protocol.AgentMessageDeltaExtension
}

// DropEncodedDelta discards the in-process encoded patch and reports whether
// the notification still carries text to forward (Rust #69562: the TUI replay
// buffer counts only text bytes, so encoded UI patches are dropped before
// buffering and empty text deltas never reach the TUI).
func (n *AgentMessageDeltaNotification) DropEncodedDelta() bool {
	if n == nil {
		return false
	}
	n.deltaEncoded = nil
	return n.Delta != ""
}

type PlanDeltaNotification = DeltaNotification
type FileChangeOutputDeltaNotification = DeltaNotification
type CommandExecutionOutputDeltaNotification = DeltaNotification

type ReasoningTextDeltaNotification struct {
	ThreadID     string `json:"threadId"`
	TurnID       string `json:"turnId"`
	ItemID       string `json:"itemId"`
	Delta        string `json:"delta"`
	ContentIndex int    `json:"contentIndex"`
}

type ReasoningSummaryPartAddedNotification struct {
	ThreadID     string `json:"threadId"`
	TurnID       string `json:"turnId"`
	ItemID       string `json:"itemId"`
	SummaryIndex int    `json:"summaryIndex"`
}

type ReasoningSummaryTextDeltaNotification struct {
	ThreadID     string `json:"threadId"`
	TurnID       string `json:"turnId"`
	ItemID       string `json:"itemId"`
	Delta        string `json:"delta"`
	SummaryIndex int    `json:"summaryIndex"`
}

type ContextCompactedNotification struct {
	ThreadID     string `json:"threadId"`
	TurnID       string `json:"turnId"`
	Summary      string `json:"summary,omitempty"`
	ItemCount    int    `json:"itemCount,omitempty"`
	WindowNumber uint64 `json:"windowNumber,omitempty"`
	Trigger      string `json:"trigger,omitempty"`
	Reason       string `json:"reason,omitempty"`
	Phase        string `json:"phase,omitempty"`
	Status       string `json:"status,omitempty"`
	Source       string `json:"source,omitempty"`
	ResponseID   string `json:"responseId,omitempty"`
	Model        string `json:"model,omitempty"`
	ProviderID   string `json:"providerId,omitempty"`
	CompletedAt  string `json:"completedAt,omitempty"`
	TokenUsage   any    `json:"tokenUsage,omitempty"`
}

func (n *ContextCompactedNotification) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
	}{
		ThreadID: n.ThreadID,
		TurnID:   n.TurnID,
	})
}

type TurnDiffUpdatedNotification struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	Diff     string `json:"diff"`
}

type TurnPlanUpdatedNotification struct {
	ThreadID    string         `json:"threadId"`
	TurnID      string         `json:"turnId"`
	Explanation *string        `json:"explanation"`
	Plan        []TurnPlanStep `json:"plan"`
}

func (n *TurnPlanUpdatedNotification) MarshalJSON() ([]byte, error) {
	plan := append([]TurnPlanStep(nil), n.Plan...)
	if plan == nil {
		plan = []TurnPlanStep{}
	}
	return json.Marshal(struct {
		ThreadID    string         `json:"threadId"`
		TurnID      string         `json:"turnId"`
		Explanation *string        `json:"explanation"`
		Plan        []TurnPlanStep `json:"plan"`
	}{
		ThreadID:    n.ThreadID,
		TurnID:      n.TurnID,
		Explanation: n.Explanation,
		Plan:        plan,
	})
}

type TurnPlanStep struct {
	Step   string             `json:"step"`
	Status TurnPlanStepStatus `json:"status"`
}

type TurnPlanStepStatus string

const (
	TurnPlanStepPending    TurnPlanStepStatus = "pending"
	TurnPlanStepInProgress TurnPlanStepStatus = "inProgress"
	TurnPlanStepCompleted  TurnPlanStepStatus = "completed"
)

type TurnModerationMetadataNotification struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	Metadata any    `json:"metadata"`
}

type FileChangePatchUpdatedNotification struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	ItemID   string `json:"itemId"`
	Changes  []any  `json:"changes"`
}

func (n *FileChangePatchUpdatedNotification) MarshalJSON() ([]byte, error) {
	changes := threadItemFileChangesFromAny(n.Changes)
	return json.Marshal(struct {
		ThreadID string             `json:"threadId"`
		TurnID   string             `json:"turnId"`
		ItemID   string             `json:"itemId"`
		Changes  []fileChangeUpdate `json:"changes"`
	}{
		ThreadID: n.ThreadID,
		TurnID:   n.TurnID,
		ItemID:   n.ItemID,
		Changes:  changes,
	})
}

type RawResponseItemCompletedNotification struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	Item     any    `json:"item"`
}

type RawResponseCompletedNotification struct {
	ThreadID      string                       `json:"threadId"`
	TurnID        string                       `json:"turnId"`
	ResponseID    string                       `json:"responseId"`
	Usage         *TokenUsageBreakdown         `json:"usage"`
	UsageMetadata *model.ResponseUsageMetadata `json:"usageMetadata"`
}

type HookStartedNotification struct {
	ThreadID string  `json:"threadId"`
	TurnID   *string `json:"turnId"`
	Run      any     `json:"run"`
}

type HookCompletedNotification struct {
	ThreadID string  `json:"threadId"`
	TurnID   *string `json:"turnId"`
	Run      any     `json:"run"`
}

type GuardianApprovalReviewStatus string

const (
	GuardianApprovalReviewInProgress GuardianApprovalReviewStatus = "inProgress"
	GuardianApprovalReviewApproved   GuardianApprovalReviewStatus = "approved"
	GuardianApprovalReviewDenied     GuardianApprovalReviewStatus = "denied"
	GuardianApprovalReviewTimedOut   GuardianApprovalReviewStatus = "timedOut"
	GuardianApprovalReviewAborted    GuardianApprovalReviewStatus = "aborted"
)

type GuardianRiskLevel string

const (
	GuardianRiskLow      GuardianRiskLevel = "low"
	GuardianRiskMedium   GuardianRiskLevel = "medium"
	GuardianRiskHigh     GuardianRiskLevel = "high"
	GuardianRiskCritical GuardianRiskLevel = "critical"
)

type GuardianUserAuthorization string

const (
	GuardianAuthorizationUnknown GuardianUserAuthorization = "unknown"
	GuardianAuthorizationLow     GuardianUserAuthorization = "low"
	GuardianAuthorizationMedium  GuardianUserAuthorization = "medium"
	GuardianAuthorizationHigh    GuardianUserAuthorization = "high"
)

type GuardianApprovalReview struct {
	Status            GuardianApprovalReviewStatus `json:"status"`
	RiskLevel         *GuardianRiskLevel           `json:"riskLevel"`
	UserAuthorization *GuardianUserAuthorization   `json:"userAuthorization"`
	Rationale         *string                      `json:"rationale"`
}

type GuardianCommandSource string

const (
	GuardianCommandSourceShell       GuardianCommandSource = "shell"
	GuardianCommandSourceUnifiedExec GuardianCommandSource = "unifiedExec"
)

type GuardianApprovalReviewAction struct {
	Type          string                    `json:"type"`
	Source        GuardianCommandSource     `json:"source,omitempty"`
	Command       string                    `json:"command,omitempty"`
	Program       string                    `json:"program,omitempty"`
	Argv          []string                  `json:"argv,omitempty"`
	CWD           string                    `json:"cwd,omitempty"`
	Files         []string                  `json:"files,omitempty"`
	Target        string                    `json:"target,omitempty"`
	Host          string                    `json:"host,omitempty"`
	Protocol      NetworkApprovalProtocol   `json:"protocol,omitempty"`
	Port          uint16                    `json:"port,omitempty"`
	Server        string                    `json:"server,omitempty"`
	ToolName      string                    `json:"toolName,omitempty"`
	ConnectorID   *string                   `json:"connectorId,omitempty"`
	ConnectorName *string                   `json:"connectorName,omitempty"`
	ToolTitle     *string                   `json:"toolTitle,omitempty"`
	Reason        *string                   `json:"reason,omitempty"`
	Permissions   *RequestPermissionProfile `json:"permissions,omitempty"`
	// WriteStdin carries the child approval id, process id, and exact input.
	ApprovalID string `json:"-"`
	ProcessID  string `json:"-"`
	Stdin      string `json:"-"`
}

func (a *GuardianApprovalReviewAction) MarshalJSON() ([]byte, error) {
	actionType := a.Type
	switch actionType {
	case "apply_patch":
		actionType = "applyPatch"
	case "network_access":
		actionType = "networkAccess"
	case "mcp_tool_call":
		actionType = "mcpToolCall"
	case "request_permissions":
		actionType = "requestPermissions"
	case "write_stdin":
		actionType = "writeStdin"
	}
	switch actionType {
	case "command":
		return json.Marshal(struct {
			Type    string                `json:"type"`
			Source  GuardianCommandSource `json:"source"`
			Command string                `json:"command"`
			CWD     string                `json:"cwd"`
		}{
			Type:    actionType,
			Source:  a.Source,
			Command: a.Command,
			CWD:     a.CWD,
		})
	case "execve":
		argv := append([]string(nil), a.Argv...)
		if argv == nil {
			argv = []string{}
		}
		return json.Marshal(struct {
			Type    string                `json:"type"`
			Source  GuardianCommandSource `json:"source"`
			Program string                `json:"program"`
			Argv    []string              `json:"argv"`
			CWD     string                `json:"cwd"`
		}{
			Type:    actionType,
			Source:  a.Source,
			Program: a.Program,
			Argv:    argv,
			CWD:     a.CWD,
		})
	case "applyPatch":
		files := append([]string(nil), a.Files...)
		if files == nil {
			files = []string{}
		}
		return json.Marshal(struct {
			Type  string   `json:"type"`
			CWD   string   `json:"cwd"`
			Files []string `json:"files"`
		}{
			Type:  actionType,
			CWD:   a.CWD,
			Files: files,
		})
	case "networkAccess":
		return json.Marshal(struct {
			Type     string                  `json:"type"`
			Target   string                  `json:"target"`
			Host     string                  `json:"host"`
			Protocol NetworkApprovalProtocol `json:"protocol"`
			Port     uint16                  `json:"port"`
		}{
			Type:     actionType,
			Target:   a.Target,
			Host:     a.Host,
			Protocol: a.Protocol,
			Port:     a.Port,
		})
	case "mcpToolCall":
		return json.Marshal(struct {
			Type          string  `json:"type"`
			Server        string  `json:"server"`
			ToolName      string  `json:"toolName"`
			ConnectorID   *string `json:"connectorId"`
			ConnectorName *string `json:"connectorName"`
			ToolTitle     *string `json:"toolTitle"`
		}{
			Type:          actionType,
			Server:        a.Server,
			ToolName:      a.ToolName,
			ConnectorID:   cloneString(a.ConnectorID),
			ConnectorName: cloneString(a.ConnectorName),
			ToolTitle:     cloneString(a.ToolTitle),
		})
	case "requestPermissions":
		permissions := a.Permissions
		if permissions == nil {
			permissions = &RequestPermissionProfile{}
		}
		return json.Marshal(struct {
			Type        string                    `json:"type"`
			Reason      *string                   `json:"reason"`
			Permissions *RequestPermissionProfile `json:"permissions"`
		}{
			Type:        actionType,
			Reason:      cloneString(a.Reason),
			Permissions: permissions,
		})
	case "writeStdin":
		return json.Marshal(struct {
			Type       string `json:"type"`
			ApprovalID string `json:"approvalId"`
			ProcessID  string `json:"processId"`
			Stdin      string `json:"stdin"`
			CWD        string `json:"cwd"`
		}{
			Type:       actionType,
			ApprovalID: a.ApprovalID,
			ProcessID:  a.ProcessID,
			Stdin:      a.Stdin,
			CWD:        a.CWD,
		})
	default:
		type actionAlias GuardianApprovalReviewAction
		return json.Marshal(actionAlias(*a))
	}
}

type ItemGuardianApprovalReviewStartedNotification struct {
	ThreadID     string                       `json:"threadId"`
	TurnID       string                       `json:"turnId"`
	StartedAtMS  uint64                       `json:"startedAtMs"`
	ReviewID     string                       `json:"reviewId"`
	TargetItemID *string                      `json:"targetItemId"`
	Review       GuardianApprovalReview       `json:"review"`
	Action       GuardianApprovalReviewAction `json:"action"`
}

type ItemGuardianApprovalReviewCompletedNotification struct {
	ThreadID            string                       `json:"threadId"`
	TurnID              string                       `json:"turnId"`
	StartedAtMS         uint64                       `json:"startedAtMs"`
	CompletedAtMS       uint64                       `json:"completedAtMs"`
	ReviewID            string                       `json:"reviewId"`
	TargetItemID        *string                      `json:"targetItemId"`
	DecisionSource      AutoReviewDecisionSource     `json:"decisionSource"`
	Review              GuardianApprovalReview       `json:"review"`
	Action              GuardianApprovalReviewAction `json:"action"`
	guardianContextMode string
	// guardianClassifierTurnID is host telemetry attribution for the
	// classification request that produced this review (Rust #62125).
	guardianClassifierTurnID string
	// guardianReviewedActionRootTurnID is the trusted causal root of the
	// reviewed action (Rust #63837).
	guardianReviewedActionRootTurnID *string
	// guardianReviewedActionTruncated records that the planned-action entry cap
	// replaced the reviewed MCP arguments with a preview (Rust #65577).
	guardianReviewedActionTruncated bool
	// guardianResponseID is the Responses id of the response selected as the
	// review verdict (Rust #69199); host telemetry attribution only.
	guardianResponseID string
}

// StrictReviewRequiredNotification mirrors Rust
// StrictReviewRequiredNotification (#39157): Guardian requires a strict review
// for the item in this turn.
type StrictReviewRequiredNotification struct {
	ThreadID    string `json:"threadId"`
	TurnID      string `json:"turnId"`
	StartedAtMS uint64 `json:"startedAtMs"`
}

type TerminalInteractionNotification struct {
	ThreadID  string `json:"threadId"`
	TurnID    string `json:"turnId"`
	ItemID    string `json:"itemId"`
	ProcessID string `json:"processId"`
	Stdin     string `json:"stdin"`
	Data      any    `json:"data,omitempty"`
}

func (n *TerminalInteractionNotification) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ThreadID  string `json:"threadId"`
		TurnID    string `json:"turnId"`
		ItemID    string `json:"itemId"`
		ProcessID string `json:"processId"`
		Stdin     string `json:"stdin"`
	}{
		ThreadID:  n.ThreadID,
		TurnID:    n.TurnID,
		ItemID:    n.ItemID,
		ProcessID: n.ProcessID,
		Stdin:     n.Stdin,
	})
}

type ServerRequestResolvedNotification struct {
	ThreadID  string    `json:"threadId"`
	RequestID RequestID `json:"requestId"`
	Outcome   any       `json:"outcome,omitempty"`
}

func (n *ServerRequestResolvedNotification) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ThreadID  string    `json:"threadId"`
		RequestID RequestID `json:"requestId"`
	}{
		ThreadID:  n.ThreadID,
		RequestID: n.RequestID,
	})
}

type MCPServerStartupFailureReason string

const MCPServerStartupFailureReauthenticationRequired MCPServerStartupFailureReason = "reauthenticationRequired"

type MCPServerStatusUpdatedNotification struct {
	ThreadID *string `json:"threadId"`
	Name     string  `json:"name"`
	// EnvironmentID is the registration scope, not necessarily the server's
	// execution environment (Rust #61257).
	EnvironmentID *string `json:"environmentId,omitempty"`
	Status        string  `json:"status"`
	// DurationMs is the measured startup time for a ready or failed attempt;
	// nil for starting, cancelled, and reused connections (Rust #63613).
	DurationMs    *uint64                        `json:"durationMs"`
	Error         *string                        `json:"error"`
	FailureReason *MCPServerStartupFailureReason `json:"failureReason"`
}

func (n *MCPServerStatusUpdatedNotification) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ThreadID      *string                        `json:"threadId"`
		Name          string                         `json:"name"`
		EnvironmentID *string                        `json:"environmentId,omitempty"`
		Status        string                         `json:"status"`
		DurationMs    *uint64                        `json:"durationMs"`
		Error         *string                        `json:"error"`
		FailureReason *MCPServerStartupFailureReason `json:"failureReason"`
	}{
		ThreadID:      cloneStringPtrAppserver(n.ThreadID),
		Name:          n.Name,
		EnvironmentID: cloneStringPtrAppserver(n.EnvironmentID),
		Status:        normalizeMCPServerStartupStatus(n.Status),
		DurationMs:    cloneUint64PtrAppserver(n.DurationMs),
		Error:         cloneStringPtrAppserver(n.Error),
		FailureReason: cloneMCPServerStartupFailureReasonPtr(n.FailureReason),
	})
}

func normalizeMCPServerStartupStatus(status string) string {
	switch status {
	case "starting", "ready", "failed", "cancelled":
		return status
	case "stopped":
		return "cancelled"
	default:
		return "failed"
	}
}

func cloneMCPServerStartupFailureReasonPtr(value *MCPServerStartupFailureReason) *MCPServerStartupFailureReason {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

type MCPToolCallProgressNotification struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	ItemID   string `json:"itemId"`
	Message  string `json:"message"`
}

type MCPServerOauthLoginCompletedNotification struct {
	Name     string  `json:"name"`
	ThreadID *string `json:"threadId"`
	// LoginID identifies the explicit login attempt this completion belongs to.
	//
	// Rust models the field as `login_id: Option<String>` carrying
	// `#[ts(optional, as = "Option<Option<String>>")]`
	// (codex-rs/app-server-protocol/src/protocol/v2/mcp.rs:341-348), so the
	// wire form is tri-state — the generated TypeScript is
	// `loginId?: string | null`: an older server omits the key, a current
	// server writes an explicit `null` (no id known) or the id. Unlike `error`,
	// the Rust field has no `skip_serializing_if`, so Rust always writes the
	// key and `None` becomes `"loginId": null`; the sibling account completion
	// pins that shape on the wire
	// (codex-rs/app-server/tests/suite/v2/workspace_routing.rs:482 asserts
	// `json!({ "loginId": null, ... })`). Go keeps the same emitted shape —
	// `null` when the attempt has no id — while `OptionalString` keeps the
	// omitted-vs-explicit-null distinction when decoding (Rust #49276).
	LoginID OptionalString `json:"loginId"`
	Success bool           `json:"success"`
	Error   *string        `json:"error,omitempty"`
}

// MarshalJSON pins the v2 wire shape of the completion notification.
//
// Invariant (mirrors Rust): the `loginId` key is ALWAYS written — the value is
// the login attempt id, or `null` when the MCP layer recorded none. The Rust
// field has no `skip_serializing_if` (contrast `error` in the same struct,
// which does omit when `None`), so `None` serializes as `"loginId": null`
// (Rust #49276; the generation points in
// codex-rs/app-server/src/request_processors/mcp_processor.rs:254/356/366 all
// set `login_id: Some(...)`, and the sibling
// `account/login/completed` notification pins the no-id shape with
// `json!({ "loginId": null, ... })` in
// codex-rs/app-server/tests/suite/v2/workspace_routing.rs:482). `error` keeps
// its `omitempty`, matching Rust's `skip_serializing_if`.
//
// A value receiver keeps value and pointer marshaling in agreement; without it
// the `OptionalString` pointer-receiver marshaler would only apply to
// addressable fields.
func (n MCPServerOauthLoginCompletedNotification) MarshalJSON() ([]byte, error) {
	var loginID *string
	if n.LoginID.Value != nil {
		value := *n.LoginID.Value
		loginID = &value
	}
	return json.Marshal(struct {
		Name     string  `json:"name"`
		ThreadID *string `json:"threadId"`
		LoginID  *string `json:"loginId"`
		Success  bool    `json:"success"`
		Error    *string `json:"error,omitempty"`
	}{
		Name:     n.Name,
		ThreadID: n.ThreadID,
		LoginID:  loginID,
		Success:  n.Success,
		Error:    n.Error,
	})
}

// MarshalJSON keeps the v2 wire shape while preventing the in-process
// structured sidecar from leaking onto the wire.
func (n ItemStartedNotification) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Item        ThreadItemPayload `json:"item"`
		ThreadID    string            `json:"threadId"`
		TurnID      string            `json:"turnId"`
		StartedAtMS int64             `json:"startedAtMs"`
	}{
		Item:        n.Item,
		ThreadID:    n.ThreadID,
		TurnID:      n.TurnID,
		StartedAtMS: n.StartedAtMS,
	})
}

func (n ItemCompletedNotification) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Item              ThreadItemPayload `json:"item"`
		ThreadID          string            `json:"threadId"`
		TurnID            string            `json:"turnId"`
		ContentTokenCount *uint64           `json:"contentTokenCount"`
		CompletedAtMS     int64             `json:"completedAtMs"`
	}{
		Item:              n.Item,
		ThreadID:          n.ThreadID,
		TurnID:            n.TurnID,
		ContentTokenCount: n.ContentTokenCount,
		CompletedAtMS:     n.CompletedAtMS,
	})
}
