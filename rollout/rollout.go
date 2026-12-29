package rollout

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"codex_go/retainedctx"
	"codex_go/session"
	"codex_go/utils"

	"github.com/klauspost/compress/zstd"
)

const (
	SessionsSubdir         = "sessions"
	ArchivedSessionsSubdir = "archived_sessions"
)

var materializeReferenceMu sync.Mutex

type SortKey string

const (
	SortCreatedAt SortKey = "created_at"
	SortUpdatedAt SortKey = "updated_at"
	SortRecencyAt SortKey = "recency_at"
)

type SortDirection string

const (
	SortAsc  SortDirection = "asc"
	SortDesc SortDirection = "desc"
)

type Config struct {
	CodexHome        string
	SQLiteHome       string
	CWD              string
	Model            string
	ModelProviderID  string
	GenerateMemories bool
}

// ForkedFromOrdinal resolves the fork cutoff ordinal for a session meta,
// preferring the persisted forked_from_ordinal_exclusive and falling back to the
// history base when it belongs to the parent thread or this is the thread's
// original rollout (Rust rollout::forked_from_ordinal_exclusive, #40987).
func ForkedFromOrdinal(meta *SessionMeta) *uint64 {
	return ForkedFromOrdinalAtPath(meta, "")
}

// ForkedFromOrdinalAtPath also accepts the rollout path so a thread's original
// rollout can fall back to its own history base even when the base names an
// earlier rollout of that same thread (Rust #40987).
func ForkedFromOrdinalAtPath(meta *SessionMeta, path string) *uint64 {
	if meta == nil || strings.TrimSpace(meta.ForkedFromID) == "" {
		return nil
	}
	if meta.ForkedFromOrdinalExclusive != nil {
		return meta.ForkedFromOrdinalExclusive
	}
	if base := meta.HistoryBase; base != nil {
		ownRollout := false
		if strings.TrimSpace(path) != "" {
			if id, err := ThreadIDFromPath(path); err == nil && id == meta.ID {
				ownRollout = true
			}
		}
		if base.ThreadID == meta.ForkedFromID || ownRollout {
			out := base.EndOrdinalExclusive
			return &out
		}
	}
	return nil
}

type Item struct {
	ID         string          `json:"id,omitempty"`
	Type       string          `json:"type"`
	Role       string          `json:"role,omitempty"`
	Text       string          `json:"text,omitempty"`
	Name       string          `json:"name,omitempty"`
	CallID     string          `json:"call_id,omitempty"`
	Content    []ContentPart   `json:"content,omitempty"`
	Data       map[string]any  `json:"data,omitempty"`
	Raw        json.RawMessage `json:"raw,omitempty"`
	ResponseID string          `json:"response_id,omitempty"`
	// ResponseItemID is the Responses item identity when it differs from ID
	// (Rust #57538).
	ResponseItemID string         `json:"response_item_id,omitempty"`
	Metadata       map[string]any `json:"metadata,omitempty"`
}

type ContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	// FileID is the durable uploaded-file reference that replaces an inline
	// image or audio payload (Rust #45794/#45543, AudioReference::File).
	FileID   string  `json:"file_id,omitempty"`
	AudioURL string  `json:"audio_url,omitempty"`
	Detail   *string `json:"detail,omitempty"`
}

type SessionMeta struct {
	// AccountScoped marks rollouts whose creator identity must match the active
	// local account. Older unscoped rollouts remain visible to every account.
	AccountScoped bool   `json:"account_scoped,omitempty"`
	ID            string `json:"id"`
	SessionID     string `json:"session_id"`
	SessionPrefix string `json:"session_prefix,omitempty"`
	ForkedFromID  string `json:"forked_from_id,omitempty"`
	// AttachedThread marks a persisted fork attached to ForkedFromID (Rust
	// #56351). Attached threads are hidden from ordinary listings and cannot
	// outlive their source thread.
	AttachedThread bool `json:"attached_thread,omitempty"`
	// ForkedFromOrdinalExclusive persists the fork cutoff ordinal separately
	// from the physical history base so fork lineage stays accurate after
	// reverts and cold resumes (Rust #40987).
	ForkedFromOrdinalExclusive  *uint64                             `json:"forked_from_ordinal_exclusive,omitempty"`
	Timestamp                   string                              `json:"timestamp"`
	CWD                         string                              `json:"cwd"`
	Source                      string                              `json:"source,omitempty"`
	ThreadSource                string                              `json:"thread_source,omitempty"`
	Originator                  string                              `json:"originator"`
	CreatorUserID               string                              `json:"creator_user_id,omitempty"`
	CreatorAccountID            string                              `json:"creator_account_id,omitempty"`
	Model                       string                              `json:"model,omitempty"`
	ModelProvider               string                              `json:"model_provider,omitempty"`
	HistoryMode                 string                              `json:"history_mode,omitempty"`
	HistoryBase                 *HistoryPosition                    `json:"history_base,omitempty"`
	SubagentHistoryStartOrdinal *uint64                             `json:"subagent_history_start_ordinal,omitempty"`
	MemoryMode                  string                              `json:"memory_mode,omitempty"`
	ParentThreadID              string                              `json:"parent_thread_id,omitempty"`
	BaseInstructions            string                              `json:"base_instructions,omitempty"`
	BaseInstructionsProvenance  *session.BaseInstructionsProvenance `json:"-"`
	AgentNickname               string                              `json:"agent_nickname,omitempty"`
	AgentRole                   string                              `json:"agent_role,omitempty"`
	AgentPath                   string                              `json:"agent_path,omitempty"`
	DynamicTools                []json.RawMessage                   `json:"dynamic_tools,omitempty"`
	SelectedCapabilityRoots     []json.RawMessage                   `json:"selected_capability_roots,omitempty"`
	MultiAgentVersion           string                              `json:"multi_agent_version,omitempty"`
	ContextWindow               json.RawMessage                     `json:"context_window,omitempty"`
	CLIVersion                  string                              `json:"cli_version"`
	Git                         map[string]string                   `json:"git,omitempty"`
	// RuntimeWorkspaceRoots mirrors Rust's SessionMeta field (#43848). A nil
	// value means unknown; an empty list is an explicit empty selection.
	RuntimeWorkspaceRoots *[]string `json:"runtime_workspace_roots,omitempty"`
	// ShortEnvironmentIDs mirrors Rust SessionMeta.short_environment_ids. It is
	// preserved when a revert replaces an existing paginated rollout.
	ShortEnvironmentIDs bool           `json:"short_environment_ids,omitempty"`
	Extra               map[string]any `json:"extra,omitempty"`
}

// UnmarshalJSON accepts both the legacy Go string representation and the
// object representation emitted by current Rust rollouts:
// {"base_instructions":"..."} and {"base_instructions":{"text":"..."}}.
func (m *SessionMeta) UnmarshalJSON(data []byte) error {
	type sessionMetaAlias SessionMeta
	var wire struct {
		*sessionMetaAlias
		BaseInstructions json.RawMessage `json:"base_instructions"`
		Source           json.RawMessage `json:"source"`
	}
	wire.sessionMetaAlias = (*sessionMetaAlias)(m)
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	// Rust serializes SessionSource externally tagged, so subagent rollouts
	// carry an object ({"subagent":{"other":"guardian"}}) instead of a string.
	// Normalize either form to the display string the rest of the store uses.
	m.Source = ""
	if len(wire.Source) > 0 && string(wire.Source) != "null" {
		source, err := session.ParseSessionSourceJSON(wire.Source)
		if err != nil {
			return fmt.Errorf("source: %w", err)
		}
		m.Source = source
	}
	if len(wire.BaseInstructions) == 0 || string(wire.BaseInstructions) == "null" {
		m.BaseInstructions = ""
		m.BaseInstructionsProvenance = nil
		return nil
	}
	var legacy string
	if err := json.Unmarshal(wire.BaseInstructions, &legacy); err == nil {
		m.BaseInstructions = legacy
		m.BaseInstructionsProvenance = nil
		return nil
	}
	var object struct {
		Text       string                              `json:"text"`
		Provenance *session.BaseInstructionsProvenance `json:"provenance,omitempty"`
	}
	if err := json.Unmarshal(wire.BaseInstructions, &object); err != nil {
		return fmt.Errorf("base_instructions: expected string or object: %w", err)
	}
	m.BaseInstructions = object.Text
	m.BaseInstructionsProvenance = object.Provenance
	return nil
}

// MarshalJSON emits the Rust-compatible object representation while retaining
// the Go string field internally for callers and legacy metadata.
func (m SessionMeta) MarshalJSON() ([]byte, error) {
	// Emit the Rust SessionMeta field set explicitly. Legacy Go-only fields
	// (session_prefix, model) stay readable on input but are not serialized,
	// and an outer shadowing struct must not erase their real values.
	var baseInstructions any
	if m.BaseInstructions != "" {
		baseInstructions = struct {
			Text       string                              `json:"text"`
			Provenance *session.BaseInstructionsProvenance `json:"provenance,omitempty"`
		}{Text: m.BaseInstructions, Provenance: cloneBaseInstructionsProvenance(m.BaseInstructionsProvenance)}
	}
	var source any
	if subAgent, ok := session.SubAgentSourceWire(m.Source); ok {
		source = map[string]any{"subagent": subAgent}
	} else if m.Source != "" {
		source = m.Source
	}
	return json.Marshal(struct {
		AccountScoped               bool              `json:"account_scoped,omitempty"`
		CreatorUserID               string            `json:"creator_user_id,omitempty"`
		CreatorAccountID            string            `json:"creator_account_id,omitempty"`
		SessionID                   string            `json:"session_id"`
		ID                          string            `json:"id"`
		ForkedFromID                string            `json:"forked_from_id,omitempty"`
		AttachedThread              bool              `json:"attached_thread,omitempty"`
		ForkedFromOrdinalExclusive  *uint64           `json:"forked_from_ordinal_exclusive,omitempty"`
		ParentThreadID              string            `json:"parent_thread_id,omitempty"`
		Timestamp                   string            `json:"timestamp"`
		CWD                         string            `json:"cwd"`
		RuntimeWorkspaceRoots       *[]string         `json:"runtime_workspace_roots,omitempty"`
		Originator                  string            `json:"originator"`
		CLIVersion                  string            `json:"cli_version"`
		Source                      any               `json:"source,omitempty"`
		ThreadSource                string            `json:"thread_source,omitempty"`
		AgentNickname               string            `json:"agent_nickname,omitempty"`
		AgentRole                   string            `json:"agent_role,omitempty"`
		AgentPath                   string            `json:"agent_path,omitempty"`
		ModelProvider               string            `json:"model_provider,omitempty"`
		BaseInstructions            any               `json:"base_instructions,omitempty"`
		DynamicTools                []json.RawMessage `json:"dynamic_tools,omitempty"`
		SelectedCapabilityRoots     []json.RawMessage `json:"selected_capability_roots,omitempty"`
		MemoryMode                  string            `json:"memory_mode,omitempty"`
		HistoryMode                 string            `json:"history_mode,omitempty"`
		HistoryBase                 *HistoryPosition  `json:"history_base,omitempty"`
		SubagentHistoryStartOrdinal *uint64           `json:"subagent_history_start_ordinal,omitempty"`
		MultiAgentVersion           string            `json:"multi_agent_version,omitempty"`
		ShortEnvironmentIDs         bool              `json:"short_environment_ids,omitempty"`
		ContextWindow               json.RawMessage   `json:"context_window,omitempty"`
		Git                         map[string]string `json:"git,omitempty"`
		Extra                       map[string]any    `json:"extra,omitempty"`
	}{
		AccountScoped:               m.AccountScoped,
		CreatorUserID:               m.CreatorUserID,
		CreatorAccountID:            m.CreatorAccountID,
		SessionID:                   m.SessionID,
		ID:                          m.ID,
		ForkedFromID:                m.ForkedFromID,
		AttachedThread:              m.AttachedThread,
		ForkedFromOrdinalExclusive:  m.ForkedFromOrdinalExclusive,
		ParentThreadID:              m.ParentThreadID,
		Timestamp:                   m.Timestamp,
		CWD:                         m.CWD,
		RuntimeWorkspaceRoots:       m.RuntimeWorkspaceRoots,
		Originator:                  m.Originator,
		CLIVersion:                  m.CLIVersion,
		Source:                      source,
		ThreadSource:                m.ThreadSource,
		AgentNickname:               m.AgentNickname,
		AgentRole:                   m.AgentRole,
		AgentPath:                   m.AgentPath,
		ModelProvider:               m.ModelProvider,
		BaseInstructions:            baseInstructions,
		DynamicTools:                m.DynamicTools,
		SelectedCapabilityRoots:     m.SelectedCapabilityRoots,
		MemoryMode:                  m.MemoryMode,
		HistoryMode:                 m.HistoryMode,
		HistoryBase:                 m.HistoryBase,
		SubagentHistoryStartOrdinal: m.SubagentHistoryStartOrdinal,
		MultiAgentVersion:           m.MultiAgentVersion,
		ShortEnvironmentIDs:         m.ShortEnvironmentIDs,
		ContextWindow:               m.ContextWindow,
		Git:                         m.Git,
		Extra:                       m.Extra,
	})
}

func cloneBaseInstructionsProvenance(value *session.BaseInstructionsProvenance) *session.BaseInstructionsProvenance {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

type HistoryPosition struct {
	ThreadID            string `json:"thread_id"`
	EndOrdinalExclusive uint64 `json:"end_ordinal_exclusive"`
	EndByteOffset       uint64 `json:"end_byte_offset"`
}

// MarshalJSON emits the canonical Rust HistoryPosition field set. The Go
// struct historically also had item/turn indexes for legacy materialized
// references; those indexes are omitted on the physical rollout wire.
func (p HistoryPosition) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ThreadID            string `json:"thread_id"`
		EndOrdinalExclusive uint64 `json:"end_ordinal_exclusive"`
		EndByteOffset       uint64 `json:"end_byte_offset"`
	}{
		ThreadID:            p.ThreadID,
		EndOrdinalExclusive: p.EndOrdinalExclusive,
		EndByteOffset:       p.EndByteOffset,
	})
}

type Line struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp,omitempty"`
	Ordinal   *uint64         `json:"ordinal,omitempty"`
	Meta      *SessionMeta    `json:"meta,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	Item      json.RawMessage `json:"item,omitempty"`
	// ItemMetadata is the optional harness-owned metadata sibling stored
	// beside a response-item payload (Rust RolloutItemWire::ResponseItem
	// metadata field, #38058). Absent for legacy lines.
	ItemMetadata      json.RawMessage `json:"metadata,omitempty"`
	ItemID            string          `json:"item_id,omitempty"`
	TurnID            string          `json:"turn_id,omitempty"`
	Role              string          `json:"role,omitempty"`
	ResponseID        string          `json:"response_id,omitempty"`
	ThreadRolledBack  *RollbackEvent  `json:"thread_rolled_back,omitempty"`
	TurnContext       json.RawMessage `json:"turn_context,omitempty"`
	WorldState        json.RawMessage `json:"world_state,omitempty"`
	SecurityRiskScore json.RawMessage `json:"security_risk_score,omitempty"`
	// RetainedContext carries the sparse, model-invisible retained-context event
	// of a `retained_context` line (Rust RolloutItem::RetainedContext). The wire
	// form is Rust's `payload` key, so this field is only populated by the reader.
	RetainedContext json.RawMessage `json:"-"`
	// RealtimeItem carries the canonical timeline item of a `realtime_item`
	// line (Rust RolloutItem::RealtimeItem). The wire form is Rust's `payload`
	// key, so this field is only populated by the reader.
	RealtimeItem json.RawMessage `json:"-"`
	Data         map[string]any  `json:"data,omitempty"`
}

type RollbackEvent struct {
	NumTurns uint32 `json:"num_turns"`
}

type CompactedEvent struct {
	Message            string          `json:"message"`
	ReplacementHistory json.RawMessage `json:"replacement_history,omitempty"`
	// GuardianHistory is the model-invisible bounded review transcript stored
	// beside compacted model history (Rust #42065).
	GuardianHistory json.RawMessage `json:"guardian_history,omitempty"`
	// ReplacementHistoryMetadata is an aligned sidecar for the replacement
	// history's harness metadata (Rust CompactedItemWire
	// replacement_history_metadata, #38058). It is optional; legacy payloads
	// omit it.
	ReplacementHistoryMetadata json.RawMessage `json:"replacement_history_metadata,omitempty"`
	WindowNumber               *uint64         `json:"window_number,omitempty"`
	FirstWindowID              string          `json:"first_window_id,omitempty"`
	PreviousWindowID           string          `json:"previous_window_id,omitempty"`
	WindowID                   string          `json:"window_id,omitempty"`
	// RetainedContext is the bounded host-owned retained snapshot taken with this
	// checkpoint (Rust CompactedItemWire retained_context). The facts live until
	// their instruction boundary is rolled back; compaction does not expire them,
	// so a resumed thread can still show its original instructions to the
	// Guardian reviewer.
	RetainedContext *retainedctx.RetainedContext `json:"retained_context,omitempty"`
	// McpResourceOrigins is the bounded app widget provenance checkpoint
	// (Rust #39192/#70172). Kept as raw JSON here so rollout does not import mcp.
	McpResourceOrigins json.RawMessage `json:"mcp_resource_origins,omitempty"`
	// CompactionResponseID and LatestTokenUsageRecord mirror Rust #41912's
	// checkpoint fields. They serialize as null when absent, matching the Rust
	// wire shape.
	CompactionResponseID   *string           `json:"compaction_response_id"`
	LatestTokenUsageRecord *TokenUsageRecord `json:"latest_token_usage_record"`
}

// TokenUsageRecord mirrors Rust RolloutItem::TokenUsageRecord (#41912): one
// completed Responses API usage observation with response, turn, thread,
// session, and root-turn attribution.
type TokenUsageRecord struct {
	ThreadID   string `json:"thread_id"`
	TurnID     string `json:"turn_id"`
	SessionID  string `json:"session_id"`
	RootTurnID string `json:"root_turn_id"`
	ResponseID string `json:"response_id"`
	// Model is the model that produced this response (Rust #64804). A model can
	// change between steps of one turn, so the record carries per-response
	// attribution; compaction records the model selected at turn start. Records
	// written before the field existed still decode with no attribution.
	Model            *string        `json:"model,omitempty"`
	Usage            map[string]any `json:"usage"`
	TurnTokenUsage   map[string]any `json:"turn_token_usage"`
	ThreadTokenUsage map[string]any `json:"thread_token_usage"`
}

// TokenUsageModel resolves the persisted model attribution for one usage record
// (Rust #64804 state/session.rs `record_token_usage`): the model selected for the
// sampling step, falling back to the model the turn started with. An unknown
// model omits the field instead of writing an empty string.
func TokenUsageModel(samplingModel string, turnModel string) *string {
	model := strings.TrimSpace(samplingModel)
	if model == "" {
		model = strings.TrimSpace(turnModel)
	}
	if model == "" {
		return nil
	}
	return &model
}

type ThreadGoal struct {
	ThreadID        string `json:"threadId"`
	Objective       string `json:"objective"`
	Status          string `json:"status"`
	TokenBudget     *int64 `json:"tokenBudget,omitempty"`
	TokensUsed      int64  `json:"tokensUsed"`
	TimeUsedSeconds int64  `json:"timeUsedSeconds"`
	CreatedAt       int64  `json:"createdAt"`
	UpdatedAt       int64  `json:"updatedAt"`
}

type Recorder struct {
	mu                  sync.Mutex
	path                string
	file                *os.File
	paginated           bool
	threadID            string
	nextOrdinal         uint64
	afterFlush          func(string)
	realtimeSyncPending bool
	directoriesToSync   []string
	directoriesResolved bool
	// persistFullMCPArguments is the Rust #70158 `features.truncate_mcp_arguments`
	// opt-out: when set, oversized MCP tool arguments are persisted verbatim
	// instead of being replaced with JSON null. persistFullMCPArgumentsLookup
	// resolves the same setting from the thread's configuration on demand, so
	// callers without an already-resolved config can install a lookup.
	persistFullMCPArguments       bool
	persistFullMCPArgumentsLookup func() bool
}

type CreateParams struct {
	CodexHome        string
	CreatorUserID    string
	CreatorAccountID string
	AccountScoped    *bool
	SessionID        string
	SessionPrefix    string
	ThreadID         string
	// RolloutID is the immutable physical rollout identifier encoded after
	// `_` in the canonical filename. Empty keeps the legacy ordinary filename
	// where the rollout id equals the thread id. thread/revert sets a fresh ID
	// while keeping ThreadID stable.
	RolloutID                   string
	ForkedFromID                string
	ForkedFromOrdinalExclusive  *uint64
	AttachedThread              bool
	Source                      string
	ThreadSource                string
	Originator                  string
	CWD                         string
	Model                       string
	ModelProvider               string
	HistoryMode                 string
	HistoryBase                 *HistoryPosition
	SubagentHistoryStartOrdinal *uint64
	MemoryMode                  string
	ParentThreadID              string
	BaseInstructions            string
	BaseInstructionsProvenance  *session.BaseInstructionsProvenance
	AgentNickname               string
	AgentRole                   string
	AgentPath                   string
	DynamicTools                []json.RawMessage
	SelectedCapabilityRoots     []json.RawMessage
	MultiAgentVersion           string
	ContextWindow               json.RawMessage
	CLIVersion                  string
	Git                         map[string]string
	RuntimeWorkspaceRoots       *[]string
	ShortEnvironmentIDs         bool
	Extra                       map[string]any
	Now                         time.Time
	// Path pins the created rollout file. The app server records a thread's
	// rollout path when the thread starts, so the recorder must write there even
	// when its own timestamp differs (Rust pins the filename through
	// `RolloutRecorderParams::Create::rollout_id_override`).
	Path string
	// PersistFullMCPArguments keeps oversized MCP tool arguments in paginated
	// history instead of replacing them with JSON null (Rust #70158).
	PersistFullMCPArguments bool
}

func cloneStringSlicePtr(value *[]string) *[]string {
	if value == nil {
		return nil
	}
	cloned := append([]string{}, (*value)...)
	return &cloned
}

// normalizedSessionMetaGit keeps only Rust SessionMetaGitInfo fields.
func normalizedSessionMetaGit(git map[string]string) map[string]string {
	if len(git) == 0 {
		return nil
	}
	out := map[string]string{}
	if v := strings.TrimSpace(git["commit_hash"]); v != "" {
		out["commit_hash"] = v
	} else if v := strings.TrimSpace(git["sha"]); v != "" {
		out["commit_hash"] = v
	}
	if v := strings.TrimSpace(git["branch"]); v != "" {
		out["branch"] = v
	}
	if v := strings.TrimSpace(git["repository_url"]); v != "" {
		out["repository_url"] = v
	} else if v := strings.TrimSpace(git["origin_url"]); v != "" {
		out["repository_url"] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func NewRecorder(params *CreateParams) (*Recorder, error) {
	if params == nil {
		return nil, errors.New("create params are required")
	}
	if params.ThreadID == "" {
		return nil, errors.New("thread id is required")
	}
	sessionID := strings.TrimSpace(params.SessionID)
	if sessionID == "" {
		sessionID = params.ThreadID
	}
	now := params.Now
	if now.IsZero() {
		now = time.Now()
	}
	path := strings.TrimSpace(params.Path)
	if path == "" {
		path = PathForRollout(params.CodexHome, params.ThreadID, params.RolloutID, now)
	}
	directoriesToSync, err := rolloutDirectoriesToSync(path)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	// Rust #70646: new rollout directories and logs are owner-only without
	// touching the modes of directories or files that already exist.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	recorder := &Recorder{
		path:                    path,
		file:                    file,
		paginated:               strings.EqualFold(strings.TrimSpace(params.HistoryMode), "paginated"),
		threadID:                params.ThreadID,
		directoriesToSync:       directoriesToSync,
		directoriesResolved:     true,
		persistFullMCPArguments: params.PersistFullMCPArguments,
	}
	if recorder.paginated && params.HistoryBase != nil {
		recorder.nextOrdinal = params.HistoryBase.EndOrdinalExclusive
	}
	accountScoped := true
	if params.AccountScoped != nil {
		accountScoped = *params.AccountScoped
	}
	meta := &SessionMeta{
		AccountScoped:               accountScoped,
		CreatorUserID:               params.CreatorUserID,
		CreatorAccountID:            params.CreatorAccountID,
		ID:                          params.ThreadID,
		SessionID:                   sessionID,
		SessionPrefix:               params.SessionPrefix,
		ForkedFromID:                params.ForkedFromID,
		ForkedFromOrdinalExclusive:  cloneUint64Ptr(params.ForkedFromOrdinalExclusive),
		AttachedThread:              params.AttachedThread,
		Timestamp:                   now.UTC().Format(time.RFC3339),
		CWD:                         params.CWD,
		Model:                       params.Model,
		Source:                      params.Source,
		ThreadSource:                params.ThreadSource,
		Originator:                  params.Originator,
		ModelProvider:               params.ModelProvider,
		HistoryMode:                 params.HistoryMode,
		HistoryBase:                 cloneHistoryPosition(params.HistoryBase),
		SubagentHistoryStartOrdinal: cloneUint64Ptr(params.SubagentHistoryStartOrdinal),
		MemoryMode:                  params.MemoryMode,
		ParentThreadID:              params.ParentThreadID,
		BaseInstructions:            params.BaseInstructions,
		BaseInstructionsProvenance:  cloneBaseInstructionsProvenance(params.BaseInstructionsProvenance),
		AgentNickname:               params.AgentNickname,
		AgentRole:                   params.AgentRole,
		AgentPath:                   params.AgentPath,
		DynamicTools:                cloneRawMessages(params.DynamicTools),
		SelectedCapabilityRoots:     cloneRawMessages(params.SelectedCapabilityRoots),
		MultiAgentVersion:           params.MultiAgentVersion,
		ContextWindow:               append(json.RawMessage(nil), params.ContextWindow...),
		CLIVersion:                  params.CLIVersion,
		Git:                         normalizedSessionMetaGit(params.Git),
		RuntimeWorkspaceRoots:       cloneStringSlicePtr(params.RuntimeWorkspaceRoots),
		ShortEnvironmentIDs:         params.ShortEnvironmentIDs,
		Extra:                       nil,
	}
	// Go historically kept this selection inside the nested extra object. Write
	// the Rust-compatible top-level field while still accepting the legacy
	// spelling when reading. An explicit RuntimeWorkspaceRoots parameter (used
	// by thread/revert) takes precedence over the legacy map.
	if meta.RuntimeWorkspaceRoots == nil {
		if roots := runtimeWorkspaceRootsFromAny(params.Extra["runtime_workspace_roots"]); roots != nil {
			meta.RuntimeWorkspaceRoots = roots
		}
	}
	if err := recorder.AppendLine(Line{Type: "session_meta", Timestamp: now.UTC().Format(time.RFC3339Nano), Meta: meta}); err != nil {
		file.Close()
		return nil, err
	}
	return recorder, nil
}

func PathForThread(codexHome string, threadID string, now time.Time) string {
	return PathForRollout(codexHome, threadID, "", now)
}

// PathForRollout builds a canonical rollout path. A non-empty rolloutID that
// differs from threadID appends `_<rolloutID>` to the stable thread id in the
// filename, matching Rust's reverted-rollout naming.
func PathForRollout(codexHome string, threadID string, rolloutID string, now time.Time) string {
	if now.IsZero() {
		now = time.Now()
	}
	suffix := strings.TrimSpace(threadID)
	if id := strings.TrimSpace(rolloutID); id != "" && id != suffix {
		suffix += "_" + id
	}
	return filepath.Join(
		codexHome,
		SessionsSubdir,
		now.Format("2006"),
		now.Format("01"),
		now.Format("02"),
		fmt.Sprintf("rollout-%s-%s.jsonl", now.Format("2006-01-02T15-04-05"), suffix),
	)
}

func Resume(path string) (*Recorder, error) {
	return resume(path)
}

// ResumeWithWriter opens an existing rollout for appends while the caller keeps
// cross-process ownership of the thread (Rust's `open_rollout_for_append` with a
// writer lock and `RolloutRecorder::new_with_writer_lock`). Materializing a
// compressed rollout and opening the plain file both happen under the lock, and
// the caller releases it only after the append has been flushed.
func ResumeWithWriter(path string, writer *session.WriterLock) (*Recorder, error) {
	if writer == nil {
		return nil, errors.New("writer lock is required")
	}
	return resume(path)
}

func resume(path string) (*Recorder, error) {
	plain := PlainRolloutPath(strings.TrimSpace(path))
	if plain == "" {
		return nil, errors.New("rollout path is required")
	}
	refreshModifiedTime := false
	if _, err := os.Stat(plain); errors.Is(err, os.ErrNotExist) {
		refreshModifiedTime = true
		if _, compressedErr := os.Stat(plain + ".zst"); compressedErr == nil {
			if _, err := MaterializeRolloutForReference(plain); err != nil {
				return nil, err
			}
		}
	} else if err != nil {
		return nil, err
	}
	lines, _, err := Load(plain)
	if err != nil {
		return nil, err
	}
	paginated := false
	threadID := ""
	nextOrdinal := uint64(0)
	for i := range lines {
		if lines[i].Meta != nil && strings.EqualFold(strings.TrimSpace(lines[i].Meta.HistoryMode), "paginated") {
			paginated = true
		}
		if lines[i].Meta != nil && threadID == "" {
			threadID = lines[i].Meta.ID
		}
		if lines[i].Ordinal != nil && *lines[i].Ordinal >= nextOrdinal {
			nextOrdinal = *lines[i].Ordinal + 1
		}
	}
	file, err := os.OpenFile(plain, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if refreshModifiedTime {
		if err := refreshRolloutModifiedTime(plain); err != nil {
			_ = file.Close()
			return nil, err
		}
	}
	directoriesToSync, err := rolloutDirectoriesToSync(plain)
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return &Recorder{
		path:                plain,
		file:                file,
		paginated:           paginated,
		threadID:            threadID,
		nextOrdinal:         nextOrdinal,
		directoriesToSync:   directoriesToSync,
		directoriesResolved: true,
	}, nil
}

// rolloutDirectoriesToSync lists the directory entries whose durability must
// be confirmed after creating a rollout file. Creating the file changes its
// parent; creating date directories changes each missing ancestor too (Rust
// #61473 RolloutWriterState::directories_to_sync).
func rolloutDirectoriesToSync(path string) ([]string, error) {
	if runtime.GOOS == "windows" {
		return nil, nil
	}
	var directories []string
	for directory := filepath.Dir(path); ; directory = filepath.Dir(directory) {
		directories = append(directories, directory)
		_, err := os.Stat(directory)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			break
		}
	}
	return directories, nil
}

// refreshRolloutModifiedTime makes a restored transcript look active. A
// preserved ACL can allow appending while denying explicit timestamp updates;
// the append itself updates mtime, so that denial must not prevent it.
func refreshRolloutModifiedTime(path string) error {
	now := time.Now()
	err := os.Chtimes(path, now, now)
	if errors.Is(err, os.ErrPermission) {
		return nil
	}
	return err
}

func (line Line) MarshalJSON() ([]byte, error) {
	if line.Type == "session_meta" && line.Meta != nil {
		return json.Marshal(struct {
			Timestamp string       `json:"timestamp"`
			Ordinal   *uint64      `json:"ordinal,omitempty"`
			Type      string       `json:"type"`
			Payload   *SessionMeta `json:"payload"`
		}{Timestamp: line.Timestamp, Ordinal: line.Ordinal, Type: line.Type, Payload: line.Meta})
	}
	if line.Type == "response_item" && len(line.Item) > 0 {
		if len(line.ItemMetadata) > 0 && string(line.ItemMetadata) != "null" {
			return json.Marshal(struct {
				Timestamp string          `json:"timestamp"`
				Ordinal   *uint64         `json:"ordinal,omitempty"`
				Type      string          `json:"type"`
				Payload   json.RawMessage `json:"payload"`
				Metadata  json.RawMessage `json:"metadata"`
			}{Timestamp: line.Timestamp, Ordinal: line.Ordinal, Type: line.Type, Payload: line.Item, Metadata: line.ItemMetadata})
		}
		return json.Marshal(struct {
			Timestamp string          `json:"timestamp"`
			Ordinal   *uint64         `json:"ordinal,omitempty"`
			Type      string          `json:"type"`
			Payload   json.RawMessage `json:"payload"`
		}{Timestamp: line.Timestamp, Ordinal: line.Ordinal, Type: line.Type, Payload: line.Item})
	}
	type lineAlias Line
	return json.Marshal(lineAlias(line))
}

func (r *Recorder) Path() string {
	if r == nil {
		return ""
	}
	return r.path
}

func (r *Recorder) IsPaginated() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.paginated
}

func (r *Recorder) SetAfterFlush(callback func(string)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.afterFlush = callback
	r.mu.Unlock()
}

// SetPersistFullMCPArguments applies the thread owner's
// `features.truncate_mcp_arguments` setting to this recorder (Rust #70158).
// Callers set it when opening a recorder for a thread whose configuration is
// already resolved.
func (r *Recorder) SetPersistFullMCPArguments(persist bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.persistFullMCPArguments = persist
	r.persistFullMCPArgumentsLookup = nil
	r.mu.Unlock()
}

// SetPersistFullMCPArgumentsLookup installs a lazy resolver for
// `features.truncate_mcp_arguments` (Rust #70158). It is consulted only when a
// paginated MCP tool call item is persisted.
func (r *Recorder) SetPersistFullMCPArgumentsLookup(lookup func() bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.persistFullMCPArgumentsLookup = lookup
	r.mu.Unlock()
}

// resolvePersistFullMCPArguments returns the recorder's
// `features.truncate_mcp_arguments` opt-out resolver, nil when the setting is
// not configured for this recorder.
func (r *Recorder) resolvePersistFullMCPArguments() func() bool {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	lookup := r.persistFullMCPArgumentsLookup
	persist := r.persistFullMCPArguments
	r.mu.Unlock()
	if lookup != nil {
		return lookup
	}
	if persist {
		return func() bool { return true }
	}
	return nil
}

func (r *Recorder) AppendItem(item Item) error {
	if r.IsPaginated() {
		return r.appendPaginatedItem(item, time.Now().UTC())
	}
	line, err := LineFromItem(&item, time.Now().UTC())
	if err != nil {
		return err
	}
	return r.AppendLine(*line)
}

// AppendItemStarted persists the canonical lifecycle event emitted before a
// paginated turn item reaches a terminal state.
func (r *Recorder) AppendItemStarted(item json.RawMessage, turnID string, startedAt time.Time) error {
	if len(item) == 0 {
		return errors.New("started item payload is required")
	}
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return errors.New("started item turn id is required")
	}
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	}
	payload, err := json.Marshal(map[string]any{
		"type":          "item_started",
		"thread_id":     r.threadID,
		"turn_id":       turnID,
		"item":          json.RawMessage(item),
		"started_at_ms": startedAt.UTC().UnixMilli(),
	})
	if err != nil {
		return err
	}
	return r.AppendLine(Line{Type: "event_msg", Timestamp: startedAt.UTC().Format(time.RFC3339Nano), Payload: payload})
}

// AppendItemCompleted persists the canonical lifecycle event used by Rust
// paginated rollouts and consumed by the thread-history SQLite projection.
func (r *Recorder) AppendItemCompleted(item json.RawMessage, turnID string, startedAt time.Time, completedAt time.Time) error {
	if len(item) == 0 {
		return errors.New("completed item payload is required")
	}
	// Mirror Rust's persisted ItemCompleted representation (rollout/src/policy.rs)
	// so oversized fields are capped before they reach the durable rollout.
	originalItem := item
	item = applyPersistedItemTruncationWithPolicy(item, r.resolvePersistFullMCPArguments())
	// Rust #50454: measure the persisted size reduction of this item across the
	// persistence projection.
	recordRolloutPersistenceItemSizes(r.threadID, originalItem, item)
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return errors.New("completed item turn id is required")
	}
	if completedAt.IsZero() {
		completedAt = time.Now().UTC()
	}
	payload := map[string]any{
		"type":            "item_completed",
		"thread_id":       r.threadID,
		"turn_id":         turnID,
		"item":            json.RawMessage(item),
		"completed_at_ms": completedAt.UTC().UnixMilli(),
	}
	if !startedAt.IsZero() {
		payload["started_at_ms"] = startedAt.UTC().UnixMilli()
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return r.AppendLine(Line{Type: "event_msg", Timestamp: completedAt.UTC().Format(time.RFC3339Nano), Payload: raw})
}

func (r *Recorder) AppendThreadGoalUpdated(goal ThreadGoal, turnID string, now time.Time) error {
	goal.ThreadID = strings.TrimSpace(goal.ThreadID)
	if goal.ThreadID == "" {
		goal.ThreadID = strings.TrimSpace(r.threadID)
	}
	if goal.ThreadID == "" || strings.TrimSpace(goal.Objective) == "" {
		return errors.New("thread goal payload is invalid")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	payload := struct {
		Type     string     `json:"type"`
		ThreadID string     `json:"threadId"`
		TurnID   string     `json:"turnId,omitempty"`
		Goal     ThreadGoal `json:"goal"`
	}{
		Type: "thread_goal_updated", ThreadID: goal.ThreadID, TurnID: strings.TrimSpace(turnID), Goal: goal,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return r.AppendLine(Line{Type: "event_msg", Timestamp: now.UTC().Format(time.RFC3339Nano), Payload: raw})
}

func (r *Recorder) AppendThreadRolledBack(numTurns uint32, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	payload, err := json.Marshal(struct {
		Type     string `json:"type"`
		NumTurns uint32 `json:"num_turns"`
	}{
		Type:     "thread_rolled_back",
		NumTurns: numTurns,
	})
	if err != nil {
		return err
	}
	return r.AppendLine(Line{
		Type:      "event_msg",
		Timestamp: now.UTC().Format(time.RFC3339Nano),
		Payload:   payload,
	})
}

// AppendThreadSettingsApplied persists the settings snapshot used to restore
// thread-level approval behavior after a cold resume.
func (r *Recorder) AppendThreadSettingsApplied(approvalPolicy string, now time.Time) error {
	return r.AppendThreadSettingsAppliedWithOwner("", approvalPolicy, "", now)
}

// AppendThreadSettingsAppliedWithOwner persists the thread-owned settings
// snapshot used to restore thread-level approval behavior and working directory
// after a cold resume. The owner thread ID and cwd let a resumed thread restore
// its own retained cwd while ignoring snapshots copied from a forking thread
// (Rust #41567). Snapshots without an owner remain readable but do not override
// the startup cwd.
func (r *Recorder) AppendThreadSettingsAppliedWithOwner(threadID, approvalPolicy, cwd string, now time.Time) error {
	return r.AppendThreadSettingsAppliedWithSnapshot(threadID, approvalPolicy, cwd, nil, now)
}

// AppendThreadSettingsAppliedWithSnapshot persists the thread-owned settings
// snapshot, including the collaboration mode when one is set (Rust #45519: a
// resumed thread restores the saved Plan mode from the latest matching
// ThreadSettingsApplied event).
func (r *Recorder) AppendThreadSettingsAppliedWithSnapshot(threadID, approvalPolicy, cwd string, collaborationMode json.RawMessage, now time.Time) error {
	return r.AppendThreadSettingsAppliedWithWorkspaceRoots(threadID, approvalPolicy, cwd, collaborationMode, nil, now)
}

// AppendThreadSettingsAppliedWithWorkspaceRoots persists the thread-owned
// settings snapshot together with the runtime workspace root selection
// (Rust #43848). A non-nil roots pointer preserves an explicit empty list,
// which is distinct from an unknown/omitted selection.
func (r *Recorder) AppendThreadSettingsAppliedWithWorkspaceRoots(threadID, approvalPolicy, cwd string, collaborationMode json.RawMessage, runtimeWorkspaceRoots *[]string, now time.Time) error {
	return r.AppendThreadSettingsAppliedSnapshot(threadID, ThreadSettingsApplied{
		ApprovalPolicy:        approvalPolicy,
		CWD:                   cwd,
		CollaborationMode:     collaborationMode,
		RuntimeWorkspaceRoots: runtimeWorkspaceRoots,
	}, now)
}

// ThreadSettingsApplied is the full thread-owned settings snapshot persisted by
// a `thread_settings_applied` rollout event (Rust ThreadSettingsSnapshot).
// ApprovalsReviewer, PermissionProfile, and ActivePermissionProfile let a
// resumed or forked thread restore the permissions the thread acknowledged
// instead of a stale TurnContext (Rust #57227).
type ThreadSettingsApplied struct {
	Model           string
	ModelProviderID string
	ApprovalPolicy  string
	// ApprovalsReviewer is the effective reviewer after managed requirements;
	// RequestedApprovalsReviewer keeps the explicit choice so removing a
	// requirement can restore it on resume (Rust #59272).
	ApprovalsReviewer          string
	RequestedApprovalsReviewer *string
	PermissionProfile          json.RawMessage
	ActivePermissionProfile    json.RawMessage
	CWD                        string
	ServiceTier                *string
	ReasoningEffort            *string
	ReasoningSummary           *string
	Personality                *string
	CollaborationMode          json.RawMessage
	RuntimeWorkspaceRoots      *[]string
	DisabledPluginIDs          *[]string
	// GuardianRetention is the recorder policy resolved at startup (Rust
	// #62827). Fixed-mode snapshots and older rollouts omit it.
	GuardianRetention *retainedctx.GuardianRetentionPolicy
}

// AppendThreadSettingsAppliedSnapshot persists a full thread-owned settings
// snapshot. A non-nil roots pointer preserves an explicit empty list, which is
// distinct from an unknown/omitted selection.
func (r *Recorder) AppendThreadSettingsAppliedSnapshot(threadID string, settings ThreadSettingsApplied, now time.Time) error {
	approvalPolicy := strings.TrimSpace(settings.ApprovalPolicy)
	approvalsReviewer := strings.TrimSpace(settings.ApprovalsReviewer)
	var requestedApprovalsReviewer *string
	if settings.RequestedApprovalsReviewer != nil {
		if value := strings.TrimSpace(*settings.RequestedApprovalsReviewer); value != "" {
			requestedApprovalsReviewer = &value
		}
	}
	threadID = strings.TrimSpace(threadID)
	cwd := strings.TrimSpace(settings.CWD)
	collaborationMode := append(json.RawMessage(nil), settings.CollaborationMode...)
	permissionProfile := cloneRawJSON(settings.PermissionProfile)
	activePermissionProfile := cloneRawJSON(settings.ActivePermissionProfile)
	var roots *[]string
	if settings.RuntimeWorkspaceRoots != nil {
		copied := make([]string, len(*settings.RuntimeWorkspaceRoots))
		copy(copied, *settings.RuntimeWorkspaceRoots)
		roots = &copied
	}
	serviceTier := cloneStringPtr(settings.ServiceTier)
	reasoningEffort := cloneStringPtr(settings.ReasoningEffort)
	reasoningSummary := cloneStringPtr(settings.ReasoningSummary)
	personality := cloneStringPtr(settings.Personality)
	guardianRetention := settings.GuardianRetention.Clone()
	var disabledPluginIDs *[]string
	if settings.DisabledPluginIDs != nil {
		copied := append([]string{}, (*settings.DisabledPluginIDs)...)
		disabledPluginIDs = &copied
	}
	if strings.TrimSpace(settings.Model) == "" && strings.TrimSpace(settings.ModelProviderID) == "" &&
		approvalPolicy == "" && approvalsReviewer == "" && cwd == "" && len(collaborationMode) == 0 &&
		roots == nil && permissionProfile == nil && activePermissionProfile == nil &&
		serviceTier == nil && reasoningEffort == nil && reasoningSummary == nil && personality == nil &&
		disabledPluginIDs == nil && guardianRetention == nil {
		return errors.New("thread settings require an approval policy or cwd")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	payload, err := json.Marshal(struct {
		Type           string `json:"type"`
		ThreadID       string `json:"thread_id,omitempty"`
		ThreadSettings struct {
			Model                      string                               `json:"model"`
			ModelProviderID            string                               `json:"model_provider_id"`
			ApprovalPolicy             string                               `json:"approval_policy"`
			ApprovalsReviewer          string                               `json:"approvals_reviewer,omitempty"`
			RequestedApprovalsReviewer *string                              `json:"requested_approvals_reviewer,omitempty"`
			PermissionProfile          json.RawMessage                      `json:"permission_profile,omitempty"`
			ActivePermissionProfile    json.RawMessage                      `json:"active_permission_profile,omitempty"`
			CWD                        string                               `json:"cwd,omitempty"`
			ServiceTier                *string                              `json:"service_tier,omitempty"`
			ReasoningEffort            *string                              `json:"reasoning_effort,omitempty"`
			ReasoningSummary           *string                              `json:"reasoning_summary,omitempty"`
			Personality                *string                              `json:"personality,omitempty"`
			CollaborationMode          json.RawMessage                      `json:"collaboration_mode,omitempty"`
			RuntimeWorkspaceRoots      *[]string                            `json:"runtime_workspace_roots,omitempty"`
			DisabledPluginIDs          *[]string                            `json:"disabled_plugin_ids,omitempty"`
			GuardianRetention          *retainedctx.GuardianRetentionPolicy `json:"guardian_retention,omitempty"`
		} `json:"thread_settings"`
	}{
		Type:     "thread_settings_applied",
		ThreadID: threadID,
		ThreadSettings: struct {
			Model                      string                               `json:"model"`
			ModelProviderID            string                               `json:"model_provider_id"`
			ApprovalPolicy             string                               `json:"approval_policy"`
			ApprovalsReviewer          string                               `json:"approvals_reviewer,omitempty"`
			RequestedApprovalsReviewer *string                              `json:"requested_approvals_reviewer,omitempty"`
			PermissionProfile          json.RawMessage                      `json:"permission_profile,omitempty"`
			ActivePermissionProfile    json.RawMessage                      `json:"active_permission_profile,omitempty"`
			CWD                        string                               `json:"cwd,omitempty"`
			ServiceTier                *string                              `json:"service_tier,omitempty"`
			ReasoningEffort            *string                              `json:"reasoning_effort,omitempty"`
			ReasoningSummary           *string                              `json:"reasoning_summary,omitempty"`
			Personality                *string                              `json:"personality,omitempty"`
			CollaborationMode          json.RawMessage                      `json:"collaboration_mode,omitempty"`
			RuntimeWorkspaceRoots      *[]string                            `json:"runtime_workspace_roots,omitempty"`
			DisabledPluginIDs          *[]string                            `json:"disabled_plugin_ids,omitempty"`
			GuardianRetention          *retainedctx.GuardianRetentionPolicy `json:"guardian_retention,omitempty"`
		}{
			Model:                      strings.TrimSpace(settings.Model),
			ModelProviderID:            strings.TrimSpace(settings.ModelProviderID),
			ApprovalPolicy:             approvalPolicy,
			ApprovalsReviewer:          approvalsReviewer,
			RequestedApprovalsReviewer: requestedApprovalsReviewer,
			PermissionProfile:          permissionProfile,
			ActivePermissionProfile:    activePermissionProfile,
			CWD:                        cwd,
			ServiceTier:                serviceTier,
			ReasoningEffort:            reasoningEffort,
			ReasoningSummary:           reasoningSummary,
			Personality:                personality,
			CollaborationMode:          collaborationMode,
			RuntimeWorkspaceRoots:      roots,
			DisabledPluginIDs:          disabledPluginIDs,
			GuardianRetention:          guardianRetention,
		},
	})
	if err != nil {
		return err
	}
	return r.AppendLine(Line{Type: "event_msg", Timestamp: now.UTC().Format(time.RFC3339Nano), Payload: payload})
}

// ThreadSettingsAppliedEqual reports whether two snapshots would persist as the
// same thread-owned checkpoint, applying the same trimming and omission rules as
// AppendThreadSettingsAppliedSnapshot (Rust #56250).
func ThreadSettingsAppliedEqual(left, right ThreadSettingsApplied) bool {
	left = normalizeThreadSettingsApplied(left)
	right = normalizeThreadSettingsApplied(right)
	return left.ApprovalPolicy == right.ApprovalPolicy &&
		left.Model == right.Model &&
		left.ModelProviderID == right.ModelProviderID &&
		left.ApprovalsReviewer == right.ApprovalsReviewer &&
		stringPtrsEqual(left.RequestedApprovalsReviewer, right.RequestedApprovalsReviewer) &&
		left.CWD == right.CWD &&
		rawJSONEqual(left.PermissionProfile, right.PermissionProfile) &&
		rawJSONEqual(left.ActivePermissionProfile, right.ActivePermissionProfile) &&
		stringPtrsEqual(left.ServiceTier, right.ServiceTier) &&
		stringPtrsEqual(left.ReasoningEffort, right.ReasoningEffort) &&
		stringPtrsEqual(left.ReasoningSummary, right.ReasoningSummary) &&
		stringPtrsEqual(left.Personality, right.Personality) &&
		rawJSONEqual(left.CollaborationMode, right.CollaborationMode) &&
		stringSlicesPtrEqual(left.RuntimeWorkspaceRoots, right.RuntimeWorkspaceRoots) &&
		stringSlicesPtrEqual(left.DisabledPluginIDs, right.DisabledPluginIDs) &&
		left.GuardianRetention.Equal(right.GuardianRetention)
}

func normalizeThreadSettingsApplied(settings ThreadSettingsApplied) ThreadSettingsApplied {
	settings.ApprovalPolicy = strings.TrimSpace(settings.ApprovalPolicy)
	settings.Model = strings.TrimSpace(settings.Model)
	settings.ModelProviderID = strings.TrimSpace(settings.ModelProviderID)
	settings.ApprovalsReviewer = strings.TrimSpace(settings.ApprovalsReviewer)
	settings.RequestedApprovalsReviewer = cloneTrimmedStringPtr(settings.RequestedApprovalsReviewer)
	settings.CWD = strings.TrimSpace(settings.CWD)
	settings.PermissionProfile = cloneRawJSON(settings.PermissionProfile)
	settings.ActivePermissionProfile = cloneRawJSON(settings.ActivePermissionProfile)
	settings.ServiceTier = cloneTrimmedStringPtr(settings.ServiceTier)
	settings.ReasoningEffort = cloneTrimmedStringPtr(settings.ReasoningEffort)
	settings.ReasoningSummary = cloneTrimmedStringPtr(settings.ReasoningSummary)
	settings.Personality = cloneTrimmedStringPtr(settings.Personality)
	settings.GuardianRetention = settings.GuardianRetention.Clone()
	settings.CollaborationMode = cloneRawJSON(settings.CollaborationMode)
	if settings.RuntimeWorkspaceRoots != nil {
		roots := make([]string, len(*settings.RuntimeWorkspaceRoots))
		copy(roots, *settings.RuntimeWorkspaceRoots)
		settings.RuntimeWorkspaceRoots = &roots
	}
	if settings.DisabledPluginIDs != nil {
		values := append([]string{}, (*settings.DisabledPluginIDs)...)
		settings.DisabledPluginIDs = &values
	}
	return settings
}

func rawJSONEqual(left, right json.RawMessage) bool {
	if len(left) == 0 || len(right) == 0 {
		return len(left) == 0 && len(right) == 0
	}
	var leftValue, rightValue any
	if json.Unmarshal(left, &leftValue) != nil || json.Unmarshal(right, &rightValue) != nil {
		return bytes.Equal(left, right)
	}
	return reflect.DeepEqual(leftValue, rightValue)
}

func stringPtrsEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// cloneTrimmedStringPtr normalizes a persisted setting the same way the event is
// written, where an empty value is omitted rather than serialized.
func cloneTrimmedStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func stringSlicesPtrEqual(left, right *[]string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return slices.Equal(*left, *right)
}

// cloneRawJSON returns a copy of raw, treating absent and JSON null values as
// nil so an omitted field stays omitted.
func cloneRawJSON(raw json.RawMessage) json.RawMessage {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

// SecurityRiskScorePayload is the durable, rollout-only snapshot of a security
// risk classifier result (Rust codex_protocol::security_risk::SecurityRiskScore).
// In addition to per-category scores it may carry the provenance of the tool
// call and bounded action that produced it (#40901) plus the sampling time.
type SecurityRiskScorePayload struct {
	Scores    map[string]float64 `json:"scores"`
	CallID    *string            `json:"call_id,omitempty"`
	Action    json.RawMessage    `json:"action,omitempty"`
	SampledAt string             `json:"sampled_at,omitempty"`
}

// AppendSecurityRiskScore persists a durable thread-owned snapshot of
// security risk classifier scores (Rust #38567). These records are
// rollout-only and must not enter user-visible thread projections. Scores are
// validated to [0,1] before the whole snapshot is stored.
func (r *Recorder) AppendSecurityRiskScore(scores map[string]float64, now time.Time) error {
	return r.AppendSecurityRiskScoreWithProvenance(scores, nil, nil, now)
}

// AppendSecurityRiskScoreWithProvenance persists a security risk classifier
// result together with the optional tool call and bounded action provenance
// (Rust #40901). callID corresponds to the tool call whose action produced the
// score, and action is the bounded tool action that was reviewed. Both are
// stored rollout-only and never enter user-visible projections.
func (r *Recorder) AppendSecurityRiskScoreWithProvenance(scores map[string]float64, callID *string, action json.RawMessage, now time.Time) error {
	if r == nil {
		return errors.New("recorder is nil")
	}
	if len(scores) == 0 {
		return errors.New("security risk scores are required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	normalized := make(map[string]float64, len(scores))
	for category, score := range scores {
		category = strings.TrimSpace(category)
		if category == "" {
			return errors.New("security risk category is required")
		}
		if score < 0 || score > 1 {
			return fmt.Errorf("invalid security risk score for %s: %v", category, score)
		}
		normalized[category] = score
	}
	sampledAt := ""
	if !now.IsZero() {
		sampledAt = now.UTC().Format(time.RFC3339Nano)
	}
	payload, err := json.Marshal(SecurityRiskScorePayload{
		Scores:    normalized,
		CallID:    callID,
		Action:    action,
		SampledAt: sampledAt,
	})
	if err != nil {
		return err
	}
	return r.AppendLine(Line{Type: "security_risk_score", Timestamp: now.UTC().Format(time.RFC3339Nano), Payload: payload})
}

func (r *Recorder) AppendTurnStarted(turnID string, startedAt time.Time) error {
	return r.AppendTurnStartedWithRoot("", turnID, startedAt)
}

// AppendTurnStartedWithRoot persists a turn-start event with root-turn
// attribution (Rust #44611): the inherited root turn ID when available,
// otherwise the caller passes the turn's own ID. No regular-turn attribution is
// recorded, so non-regular tasks keep the pre-#51402 line shape.
func (r *Recorder) AppendTurnStartedWithRoot(rootTurnID string, turnID string, startedAt time.Time) error {
	return r.AppendTurnStartedWithRootAndClientTurnID(rootTurnID, turnID, "", startedAt)
}

// AppendTurnStartedWithRootAndClientTurnID persists a turn-start event with the
// caller-supplied client turn ID but without regular-turn attribution. It is
// used when reconstructing history from an older or synthetic snapshot.
func (r *Recorder) AppendTurnStartedWithRootAndClientTurnID(rootTurnID string, turnID string, clientTurnID string, startedAt time.Time) error {
	return r.appendTurnStarted(nil, clientTurnID, rootTurnID, turnID, startedAt)
}

// AppendTurnStartedWithAttribution persists a turn-start event carrying both the
// root-turn attribution (Rust #44611) and the regular-turn provenance Rust
// #51402 records before startup work can be suspended (`TurnStartedEvent::
// turn_attribution`). A nil attribution omits the field, which is what Rust
// does for non-regular tasks and what older records look like. Rust #65807 also
// puts the caller-supplied client ID on the event itself; it is derived from
// the attribution so the nested provenance remains the single source of truth.
func (r *Recorder) AppendTurnStartedWithAttribution(attribution *TurnAttribution, rootTurnID string, turnID string, startedAt time.Time) error {
	clientTurnID := ""
	if attribution != nil {
		clientTurnID = attribution.ClientTurnIDValue()
	}
	return r.appendTurnStarted(attribution, clientTurnID, rootTurnID, turnID, startedAt)
}

// TurnStartedDetails carries optional fields emitted by Rust's
// TurnStartedEvent (model context window and collaboration mode kind).
type TurnStartedDetails struct {
	ModelContextWindow    *int64
	CollaborationModeKind string
}

// AppendTurnStartedWithDetails persists a task_started event with the optional
// context-window and collaboration-mode fields Rust always serializes.
func (r *Recorder) AppendTurnStartedWithDetails(attribution *TurnAttribution, rootTurnID string, turnID string, startedAt time.Time, details TurnStartedDetails) error {
	return r.appendTurnStarted(attribution, "", rootTurnID, turnID, startedAt, &details)
}

func (r *Recorder) appendTurnStarted(attribution *TurnAttribution, clientTurnID string, rootTurnID string, turnID string, startedAt time.Time, details ...*TurnStartedDetails) error {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return nil
	}
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	}
	var extra *TurnStartedDetails
	if len(details) > 0 {
		extra = details[0]
	}
	type startedPayload struct {
		Type                  string           `json:"type"`
		TurnID                string           `json:"turn_id"`
		ClientTurnID          *string          `json:"client_turn_id,omitempty"`
		RootTurnID            string           `json:"root_turn_id,omitempty"`
		StartedAt             int64            `json:"started_at"`
		TurnAttribution       *TurnAttribution `json:"turn_attribution,omitempty"`
		ModelContextWindow    *int64           `json:"model_context_window"`
		CollaborationModeKind string           `json:"collaboration_mode_kind"`
	}
	payloadValue := startedPayload{
		Type:                  "task_started",
		TurnID:                turnID,
		ClientTurnID:          cloneTrimmedStringPtr(&clientTurnID),
		RootTurnID:            strings.TrimSpace(rootTurnID),
		StartedAt:             startedAt.UTC().Unix(),
		TurnAttribution:       attribution,
		CollaborationModeKind: "default",
	}
	if extra != nil {
		payloadValue.ModelContextWindow = extra.ModelContextWindow
		if strings.TrimSpace(extra.CollaborationModeKind) != "" {
			payloadValue.CollaborationModeKind = strings.TrimSpace(extra.CollaborationModeKind)
		}
	}
	payload, err := json.Marshal(payloadValue)
	if err != nil {
		return err
	}
	return r.AppendLine(Line{
		Type:      "event_msg",
		Timestamp: startedAt.UTC().Format(time.RFC3339Nano),
		Payload:   payload,
	})
}

// TurnContextRecord is the per-turn context snapshot persisted as a
// `turn_context` rollout line. Rust writes one `TurnContextItem` per real user
// turn "so resume/lazy replay can recover the latest durable baseline", and its
// rollout reconstruction reads the model and compaction compatibility hash back
// from the last record.
// TurnContextSummaryPlaceholder is the legacy placeholder Rust persists for
// `TurnContextItem::summary`: the active reasoning-summary setting is no longer
// recorded, but older readers still expect the field, so the compatibility
// value `"none"` is written instead (Rust #51492).
const TurnContextSummaryPlaceholder = "none"

type TurnContextRecord struct {
	TurnID string `json:"turn_id,omitempty"`
	// RootTurnID is the root turn that owns this turn's attribution, retained
	// across recovery (Rust `TurnContextItem::root_turn_id`, Rust #51402
	// `551bd409eb`). Rust's rollout reconstruction falls back to it when a
	// `turn_started` record predates the persisted `turn_attribution`.
	RootTurnID string `json:"root_turn_id,omitempty"`
	// DirectOnlyToolNamespaces is an explicit per-turn Code Mode routing
	// override (Rust #59481). Nil inherits the thread defaults; a non-nil empty
	// slice records that the turn cleared direct-only routing.
	DirectOnlyToolNamespaces *[]string `json:"direct_only_tool_namespaces,omitempty"`
	// DisabledPluginIDs distinguishes an observed empty selection from older
	// histories that did not capture plugin selection at all.
	DisabledPluginIDs *[]string `json:"disabled_plugin_ids,omitempty"`
	CWD               string    `json:"cwd,omitempty"`
	ApprovalPolicy    string    `json:"approval_policy,omitempty"`
	ApprovalsReviewer string    `json:"approvals_reviewer,omitempty"`
	SandboxPolicy     any       `json:"sandbox_policy,omitempty"`
	// PermissionProfile is the turn's unnamed runtime permission profile
	// (Rust TurnContextItem::permission_profile, #53419). It lets a cold resume
	// restore the profile the turn actually ran with instead of the current
	// configured default.
	PermissionProfile       json.RawMessage `json:"permission_profile,omitempty"`
	ActivePermissionProfile json.RawMessage `json:"active_permission_profile,omitempty"`
	Model                   string          `json:"model,omitempty"`
	CompHash                string          `json:"comp_hash,omitempty"`
	CollaborationMode       json.RawMessage `json:"collaboration_mode,omitempty"`
	MultiAgentVersion       string          `json:"multi_agent_version,omitempty"`
	RealtimeActive          *bool           `json:"realtime_active,omitempty"`
	// CyberAccessProgram is the turn's selected cyber access program (Rust
	// TurnContextItem::cyber_access_program, core snake_case). It is persisted so
	// resume/fork replay can rebuild the model/program pair the turn used
	// (Rust #48224).
	CyberAccessProgram string `json:"cyber_access_program,omitempty"`
	Effort             string `json:"effort,omitempty"`
	// Summary is the compatibility placeholder described by
	// TurnContextSummaryPlaceholder. Rectified fields that Rust removed from
	// `TurnContextItem` (#51492) — `personality` (Go-only field, removed here),
	// plus `workspace_roots`, `current_date`, `timezone`, `network` and
	// `multi_agent_mode` (never persisted by Go) — are deliberately absent.
	Summary string `json:"summary,omitempty"`
}

// AppendTurnContext persists one turn-context record for the turn.
func (r *Recorder) AppendTurnContext(record TurnContextRecord, now time.Time) error {
	payload, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return r.AppendLine(Line{
		Type:      "turn_context",
		Timestamp: now.UTC().Format(time.RFC3339Nano),
		// Rust's RolloutItemWire serializes every variant's body under `payload`
		// (tag = "type"), so a Go-written rollout stays readable by the Rust
		// implementation; the reader maps `payload` back onto TurnContext for
		// this type.
		Payload: payload,
	})
}

// AppendWorldState persists a full world-state comparison baseline. Rust
// compacted replacement histories write this immediately after the Compacted
// item and before the replacement TurnContext (#51117).
func (r *Recorder) AppendWorldState(state json.RawMessage, now time.Time) error {
	return r.appendWorldState(state, true, now)
}

// AppendWorldStatePatch persists an RFC 7386 update to the current world-state
// baseline. Rust writes one before the matching turn context whenever a later
// real user turn changes model-visible comparison state.
func (r *Recorder) AppendWorldStatePatch(state json.RawMessage, now time.Time) error {
	return r.appendWorldState(state, false, now)
}

func (r *Recorder) appendWorldState(state json.RawMessage, full bool, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if len(state) == 0 || string(state) == "null" {
		state = json.RawMessage(`{}`)
	}
	payload, err := json.Marshal(struct {
		Full  bool            `json:"full"`
		State json.RawMessage `json:"state"`
	}{
		Full:  full,
		State: state,
	})
	if err != nil {
		return err
	}
	return r.AppendLine(Line{
		Type:      "world_state",
		Timestamp: now.UTC().Format(time.RFC3339Nano),
		Payload:   payload,
	})
}

// AppendTokenUsageRecord persists one response's usage observation.
func (r *Recorder) AppendTokenUsageRecord(record TokenUsageRecord, now time.Time) error {
	payload, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return r.AppendLine(Line{
		Type:      "token_usage_record",
		Timestamp: now.UTC().Format(time.RFC3339Nano),
		Payload:   payload,
	})
}

// AppendTokenCount persists the accumulated usage and latest rate-limit
// snapshot emitted after a completed response.
func (r *Recorder) AppendTokenCount(info map[string]any, rateLimits map[string]any, now time.Time) error {
	payload, err := json.Marshal(struct {
		Type       string         `json:"type"`
		Info       map[string]any `json:"info"`
		RateLimits map[string]any `json:"rate_limits"`
	}{
		Type:       "token_count",
		Info:       info,
		RateLimits: rateLimits,
	})
	if err != nil {
		return err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return r.AppendLine(Line{
		Type:      "event_msg",
		Timestamp: now.UTC().Format(time.RFC3339Nano),
		Payload:   payload,
	})
}

// AppendRetainedContext persists one sparse retained-context event (Rust
// RolloutItem::RetainedContext): a model-invisible host fact recorded between
// compaction checkpoints, which a resumed thread replays in order.
func (r *Recorder) AppendRetainedContext(event retainedctx.RetainedContextEvent, now time.Time) error {
	event.Bound()
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return r.AppendLine(Line{
		Type:      "retained_context",
		Timestamp: now.UTC().Format(time.RFC3339Nano),
		Payload:   payload,
	})
}

// AppendDynamicToolsUpdated persists a complete dynamic-tool catalog for
// subsequent model steps (Rust #57553 RolloutItem::DynamicToolsUpdated). An
// empty catalog is persisted explicitly so a clear survives resume.
func (r *Recorder) AppendDynamicToolsUpdated(threadID string, tools []json.RawMessage, now time.Time) error {
	if tools == nil {
		tools = []json.RawMessage{}
	}
	payload, err := json.Marshal(DynamicToolsSnapshot{
		ThreadID: strings.TrimSpace(threadID),
		Tools:    tools,
	})
	if err != nil {
		return err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return r.AppendLine(Line{
		Type:      "dynamic_tools_updated",
		Timestamp: now.UTC().Format(time.RFC3339Nano),
		Payload:   payload,
	})
}

// LatestDynamicTools returns the catalog the next model step must use (Rust
// #57553 `latest_dynamic_tools`). It prefers the newest update or compaction
// snapshot that belongs to this rollout's thread, preserving explicit clears,
// and otherwise falls back to the creation metadata.
func LatestDynamicTools(lines []Line) ([]json.RawMessage, bool) {
	var metadata *SessionMeta
	for i := range lines {
		if lines[i].Meta != nil {
			metadata = lines[i].Meta
			break
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		var snapshot *DynamicToolsSnapshot
		switch lines[i].Type {
		case "dynamic_tools_updated":
			var decoded DynamicToolsSnapshot
			if err := json.Unmarshal(lines[i].Payload, &decoded); err != nil {
				continue
			}
			snapshot = &decoded
		case "compacted":
			snapshot = compactedDynamicToolsSnapshot(lines[i].Payload)
		default:
			continue
		}
		if snapshot == nil {
			continue
		}
		if metadata != nil && strings.TrimSpace(metadata.ID) != "" && snapshot.ThreadID != metadata.ID {
			continue
		}
		tools := snapshot.Tools
		if len(tools) == 0 {
			return []json.RawMessage{}, true
		}
		return cloneRawMessages(tools), true
	}
	if metadata != nil && metadata.DynamicTools != nil {
		if len(metadata.DynamicTools) == 0 {
			return []json.RawMessage{}, true
		}
		return cloneRawMessages(metadata.DynamicTools), true
	}
	return nil, false
}

func compactedDynamicToolsSnapshot(payload json.RawMessage) *DynamicToolsSnapshot {
	if len(payload) == 0 {
		return nil
	}
	var compacted struct {
		ResumeMetadata *CompactionResumeMetadata `json:"resume_metadata"`
	}
	if err := json.Unmarshal(payload, &compacted); err != nil || compacted.ResumeMetadata == nil {
		return nil
	}
	return compacted.ResumeMetadata.DynamicTools
}

// RetainedContextEvents returns the sparse retained-context events a rollout
// carries, oldest first. A resumed thread restores its newest checkpoint's
// snapshot and then replays these; re-recording an event the checkpoint already
// holds is idempotent (Rust's `RetainedContext::record`).
func RetainedContextEvents(lines []Line) []retainedctx.RetainedContextEvent {
	events := []retainedctx.RetainedContextEvent{}
	plan := newRetainedRollbackPlan(lines)
	for i := range lines {
		if lines[i].Type != "retained_context" {
			continue
		}
		payload := lines[i].RetainedContext
		if len(payload) == 0 {
			payload = lines[i].Payload
		}
		if len(payload) == 0 {
			continue
		}
		var event retainedctx.RetainedContextEvent
		if err := json.Unmarshal(payload, &event); err != nil {
			continue
		}
		if !plan.keepAnswer(&event.Answer) {
			continue
		}
		events = append(events, event)
	}
	return events
}

// TokenUsageRecords returns durable response usage observations in rollout
// order.
func TokenUsageRecords(lines []Line) []TokenUsageRecord {
	records := []TokenUsageRecord{}
	for i := range lines {
		if lines[i].Type != "token_usage_record" || len(lines[i].Payload) == 0 {
			continue
		}
		var record TokenUsageRecord
		if err := json.Unmarshal(lines[i].Payload, &record); err != nil {
			continue
		}
		records = append(records, record)
	}
	return records
}

// LatestTokenUsageRecord returns the newest durable response usage record.
func LatestTokenUsageRecord(lines []Line) *TokenUsageRecord {
	records := TokenUsageRecords(lines)
	if len(records) == 0 {
		return nil
	}
	return &records[len(records)-1]
}

// TurnContextSettings returns the model, compaction compatibility hash and cyber
// access program from a turn-context payload (Rust's `PreviousTurnSettings`
// fields). ok is false when the payload carries no model, so callers never treat
// an unidentifiable record as a previous turn. An absent program is an empty
// string, which Rust keeps distinct from "inherit the next turn's selection"
// (Rust #48224).
func TurnContextSettings(raw json.RawMessage) (model string, compHash string, cyberAccessProgram string, ok bool) {
	if len(raw) == 0 {
		return "", "", "", false
	}
	var values map[string]any
	if err := json.Unmarshal(raw, &values); err != nil {
		return "", "", "", false
	}
	model = strings.TrimSpace(stringFromAny(values["model"]))
	if model == "" {
		return "", "", "", false
	}
	return model, strings.TrimSpace(stringFromAny(values["comp_hash"])), strings.TrimSpace(stringFromAny(values["cyber_access_program"])), true
}

func (r *Recorder) AppendTurnComplete(turnID string, completedAt time.Time, durationMS int64) error {
	return r.AppendTurnCompleteWithRoot("", turnID, completedAt, durationMS)
}

// TurnCompleteError is the structured error embedded in a failed task_complete
// event. Rust persists terminal turn failures on task_complete instead of
// writing a standalone error event before an otherwise successful completion.
type TurnCompleteError struct {
	Message        string `json:"message"`
	CodexErrorInfo any    `json:"codex_error_info,omitempty"`
}

// AppendTurnCompleteWithError persists a failed turn with its error attached to
// the terminal task_complete event.
func (r *Recorder) AppendTurnCompleteWithError(rootTurnID string, turnID string, turnError TurnCompleteError, completedAt time.Time, durationMS int64) error {
	return r.appendTurnComplete(rootTurnID, turnID, "", nil, &turnError, completedAt, durationMS)
}

// AppendTurnCompleteWithRoot persists completion together with the turn's
// resolved causal root (Rust #51415). An empty root is omitted, matching older
// rollout writers and Rust's absent `root_turn_id`.
func (r *Recorder) AppendTurnCompleteWithRoot(rootTurnID string, turnID string, completedAt time.Time, durationMS int64) error {
	return r.appendTurnComplete(rootTurnID, turnID, "", nil, nil, completedAt, durationMS)
}

// AppendTurnCompleteWithRootAndClientTurnID persists completion with the
// caller-supplied client ID (Rust #65807), in addition to the causal root.
func (r *Recorder) AppendTurnCompleteWithRootAndClientTurnID(rootTurnID string, turnID string, clientTurnID string, completedAt time.Time, durationMS int64) error {
	return r.appendTurnComplete(rootTurnID, turnID, clientTurnID, nil, nil, completedAt, durationMS)
}

// AppendTurnCompleteWithRootAndLastMessage persists a successful turn together
// with the final assistant text exposed by Rust's task_complete event.
func (r *Recorder) AppendTurnCompleteWithRootAndLastMessage(rootTurnID string, turnID string, lastMessage string, completedAt time.Time, durationMS int64) error {
	return r.appendTurnComplete(rootTurnID, turnID, "", &lastMessage, nil, completedAt, durationMS)
}

// TurnCompleteDetails carries optional timing fields emitted by Rust's
// TurnCompleteEvent.
type TurnCompleteDetails struct {
	StartedAt          *int64
	TimeToFirstTokenMS *int64
}

// AppendTurnCompleteWithDetails persists completion with Rust's started_at and
// time_to_first_token_ms fields.
func (r *Recorder) AppendTurnCompleteWithDetails(rootTurnID string, turnID string, clientTurnID string, lastMessage *string, turnError *TurnCompleteError, completedAt time.Time, durationMS int64, details TurnCompleteDetails) error {
	return r.appendTurnComplete(rootTurnID, turnID, clientTurnID, lastMessage, turnError, completedAt, durationMS, &details)
}

func (r *Recorder) appendTurnComplete(rootTurnID string, turnID string, clientTurnID string, lastMessage *string, turnError *TurnCompleteError, completedAt time.Time, durationMS int64, details ...*TurnCompleteDetails) error {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return nil
	}
	if completedAt.IsZero() {
		completedAt = time.Now().UTC()
	}
	var extra *TurnCompleteDetails
	if len(details) > 0 {
		extra = details[0]
	}
	completedAtUnix := completedAt.UTC().Unix()
	type completePayload struct {
		Type               string             `json:"type"`
		RootTurnID         string             `json:"root_turn_id,omitempty"`
		TurnID             string             `json:"turn_id"`
		ClientTurnID       *string            `json:"client_turn_id,omitempty"`
		LastMessage        *string            `json:"last_agent_message"`
		Error              *TurnCompleteError `json:"error,omitempty"`
		StartedAt          *int64             `json:"started_at,omitempty"`
		CompletedAt        int64              `json:"completed_at"`
		DurationMS         int64              `json:"duration_ms"`
		TimeToFirstTokenMS *int64             `json:"time_to_first_token_ms,omitempty"`
	}
	payloadValue := completePayload{
		Type:         "task_complete",
		RootTurnID:   strings.TrimSpace(rootTurnID),
		TurnID:       turnID,
		ClientTurnID: cloneTrimmedStringPtr(&clientTurnID),
		LastMessage:  lastMessage,
		Error:        turnError,
		CompletedAt:  completedAtUnix,
		DurationMS:   durationMS,
	}
	if extra != nil {
		if extra.StartedAt != nil {
			started := *extra.StartedAt
			payloadValue.StartedAt = &started
		}
		if extra.TimeToFirstTokenMS != nil {
			ttft := *extra.TimeToFirstTokenMS
			payloadValue.TimeToFirstTokenMS = &ttft
		}
	}
	payload, err := json.Marshal(payloadValue)
	if err != nil {
		return err
	}
	return r.AppendLine(Line{
		Type:      "event_msg",
		Timestamp: completedAt.UTC().Format(time.RFC3339Nano),
		Payload:   payload,
	})
}

func (r *Recorder) AppendTurnError(message string, now time.Time) error {
	message = strings.TrimSpace(message)
	if message == "" {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	payload, err := json.Marshal(struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}{
		Type:    "error",
		Message: message,
	})
	if err != nil {
		return err
	}
	return r.AppendLine(Line{
		Type:      "event_msg",
		Timestamp: now.UTC().Format(time.RFC3339Nano),
		Payload:   payload,
	})
}

func (r *Recorder) AppendTurnAborted(turnID string, reason string, completedAt time.Time, durationMS int64) error {
	return r.AppendTurnAbortedWithRoot("", turnID, reason, completedAt, durationMS)
}

// TurnAbortedError is the structured ErrorEvent persisted on an interrupted
// turn (Rust #48796). Rollout events use the core protocol's snake_case field
// names, unlike the app-server notification's camelCase schema.
type TurnAbortedError struct {
	Message        string `json:"message"`
	CodexErrorInfo any    `json:"codex_error_info,omitempty"`
}

// AppendTurnAbortedWithRoot persists an interruption together with the turn's
// resolved causal root (Rust #51415).
func (r *Recorder) AppendTurnAbortedWithRoot(rootTurnID string, turnID string, reason string, completedAt time.Time, durationMS int64) error {
	return r.AppendTurnAbortedWithRootAndClientTurnID(rootTurnID, turnID, "", reason, completedAt, durationMS)
}

// AppendTurnAbortedWithRootAndClientTurnID persists an interruption with the
// resolved causal root and caller-supplied client ID (Rust #65807).
func (r *Recorder) AppendTurnAbortedWithRootAndClientTurnID(rootTurnID string, turnID string, clientTurnID string, reason string, completedAt time.Time, durationMS int64) error {
	return r.AppendTurnAbortedWithRootAndClientTurnIDAndError(rootTurnID, turnID, clientTurnID, reason, nil, completedAt, durationMS)
}

// AppendTurnAbortedWithRootAndError persists an interruption together with its
// resolved causal root and optional structured error (Rust #48796).
func (r *Recorder) AppendTurnAbortedWithRootAndError(rootTurnID string, turnID string, reason string, turnError *TurnAbortedError, completedAt time.Time, durationMS int64) error {
	return r.AppendTurnAbortedWithRootAndClientTurnIDAndError(rootTurnID, turnID, "", reason, turnError, completedAt, durationMS)
}

// AppendTurnAbortedWithRootAndClientTurnIDAndError persists an interruption
// together with its root, caller-supplied client ID and optional structured
// error (Rust #65807).
func (r *Recorder) AppendTurnAbortedWithRootAndClientTurnIDAndError(rootTurnID string, turnID string, clientTurnID string, reason string, turnError *TurnAbortedError, completedAt time.Time, durationMS int64) error {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return nil
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "interrupted"
	}
	if completedAt.IsZero() {
		completedAt = time.Now().UTC()
	}
	payload, err := json.Marshal(struct {
		Type         string            `json:"type"`
		RootTurnID   string            `json:"root_turn_id,omitempty"`
		TurnID       string            `json:"turn_id"`
		ClientTurnID *string           `json:"client_turn_id,omitempty"`
		Reason       string            `json:"reason"`
		Error        *TurnAbortedError `json:"error,omitempty"`
		CompletedAt  int64             `json:"completed_at"`
		DurationMS   int64             `json:"duration_ms"`
	}{
		Type:         "turn_aborted",
		RootTurnID:   strings.TrimSpace(rootTurnID),
		TurnID:       turnID,
		ClientTurnID: cloneTrimmedStringPtr(&clientTurnID),
		Reason:       reason,
		Error:        turnError,
		CompletedAt:  completedAt.UTC().Unix(),
		DurationMS:   durationMS,
	})
	if err != nil {
		return err
	}
	return r.AppendLine(Line{
		Type:      "event_msg",
		Timestamp: completedAt.UTC().Format(time.RFC3339Nano),
		Payload:   payload,
	})
}

// TurnAbortedEvent is the decoded `turn_aborted` rollout record (Rust
// TurnAbortedEvent). A fork that closes a turn that never finished omits the
// completion timing, so CompletedAt and DurationMS stay optional.
type TurnAbortedEvent struct {
	TurnID       string
	RootTurnID   string
	ClientTurnID string
	Reason       string
	StartedAt    *int64
	CompletedAt  *int64
	DurationMS   *int64
	Error        *TurnAbortedError
}

// TurnAbortedEventFromLine decodes one `turn_aborted` record. It returns nil for
// any other record, including an `event_msg` line that carries a different
// payload type.
func TurnAbortedEventFromLine(line *Line) *TurnAbortedEvent {
	if line == nil || len(line.Payload) == 0 {
		return nil
	}
	var payload struct {
		Type         string            `json:"type"`
		TurnID       string            `json:"turn_id"`
		RootTurnID   string            `json:"root_turn_id"`
		ClientTurnID *string           `json:"client_turn_id"`
		Reason       string            `json:"reason"`
		StartedAt    *int64            `json:"started_at"`
		CompletedAt  *int64            `json:"completed_at"`
		DurationMS   *int64            `json:"duration_ms"`
		Error        *TurnAbortedError `json:"error"`
	}
	if err := json.Unmarshal(line.Payload, &payload); err != nil {
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(payload.Type), "turn_aborted") {
		return nil
	}
	clientTurnID := ""
	if payload.ClientTurnID != nil {
		clientTurnID = strings.TrimSpace(*payload.ClientTurnID)
	}
	return &TurnAbortedEvent{
		TurnID:       strings.TrimSpace(payload.TurnID),
		RootTurnID:   strings.TrimSpace(payload.RootTurnID),
		ClientTurnID: clientTurnID,
		Reason:       strings.TrimSpace(payload.Reason),
		StartedAt:    payload.StartedAt,
		CompletedAt:  payload.CompletedAt,
		DurationMS:   payload.DurationMS,
		Error:        payload.Error,
	}
}

// AppendUnfinishedTurnAborted persists the abort a fork writes for a turn that
// never finished (Rust #64704 `UnfinishedTurn::close`). The record keeps the
// original turn identity and start time and omits completion timing, because no
// turn terminal event produced them.
func (r *Recorder) AppendUnfinishedTurnAborted(rootTurnID string, turnID string, startedAt time.Time) error {
	return r.AppendUnfinishedTurnAbortedWithClientTurnID(rootTurnID, turnID, "", startedAt)
}

// AppendUnfinishedTurnAbortedWithClientTurnID persists the same fork-closing
// event while retaining the caller-supplied client ID recorded on the unfinished
// turn (Rust #65807 / #64704).
func (r *Recorder) AppendUnfinishedTurnAbortedWithClientTurnID(rootTurnID string, turnID string, clientTurnID string, startedAt time.Time) error {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return nil
	}
	payload := struct {
		Type         string  `json:"type"`
		RootTurnID   string  `json:"root_turn_id,omitempty"`
		TurnID       string  `json:"turn_id"`
		ClientTurnID *string `json:"client_turn_id,omitempty"`
		Reason       string  `json:"reason"`
		StartedAt    *int64  `json:"started_at,omitempty"`
	}{
		Type:         "turn_aborted",
		RootTurnID:   strings.TrimSpace(rootTurnID),
		TurnID:       turnID,
		ClientTurnID: cloneTrimmedStringPtr(&clientTurnID),
		Reason:       "interrupted",
	}
	if !startedAt.IsZero() {
		value := startedAt.UTC().Unix()
		payload.StartedAt = &value
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return r.AppendLine(Line{
		Type:      "event_msg",
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Payload:   data,
	})
}

// CompactionResumeMetadata is the resume metadata Rust #51402
// (`551bd409eb`) persists on a compaction checkpoint
// (`codex_history::CompactionResumeMetadata`): the turn identity that admits
// continuations after a cold resume plus the attribution of the newest regular
// turn, retained independently of continuation eligibility. The reader
// (`turn_attribution_reconstruction.go::selectAttributionCheckpoint`) decodes
// exactly these snake_case wire names, so the writer must not invent a
// different shape. Rust also persists `multi_agent_version` and
// `previous_turn_settings`; Go keeps neither on the compaction path, and both
// are optional on the wire.
type CompactionResumeMetadata struct {
	// LastStartedTurnID is the turn identity the checkpoint was written under.
	// Rust clears it when standalone settings changes invalidate a pending
	// continuation; the saved attribution still identifies the turn.
	LastStartedTurnID *string `json:"last_started_turn_id,omitempty"`
	// TurnAttribution is the provenance of the newest regular turn, independent
	// of continuation eligibility. Rust #51402 (`state.turn_attribution`).
	TurnAttribution *TurnAttribution `json:"turn_attribution,omitempty"`
	// DynamicTools is the producing thread's persisted dynamic-tool catalog at
	// checkpoint time (Rust #57553 CompactionResumeMetadata::dynamic_tools).
	// An explicit resume override is not persisted here.
	DynamicTools *DynamicToolsSnapshot `json:"dynamic_tools,omitempty"`
	// ObservationClockFloorMS retains the realtime observation clock floor when
	// older history is omitted from the resume context (Rust #61473).
	ObservationClockFloorMS *int64 `json:"observation_clock_floor_ms,omitempty"`
}

// DynamicToolsSnapshot is one thread's dynamic-tool catalog, including an
// empty catalog after an explicit clear (Rust #57553).
type DynamicToolsSnapshot struct {
	ThreadID string            `json:"thread_id"`
	Tools    []json.RawMessage `json:"tools"`
}

func (r *Recorder) AppendCompacted(message string, replacement []Item, now time.Time) error {
	return r.AppendCompactedWithContext(message, replacement, nil, now)
}

// AppendCompactedWithContext also persists the checkpoint's retained-context
// snapshot (Rust CompactedItem::retained_context): the host-owned evidence a
// resumed thread must keep even though the model's history was compacted.
func (r *Recorder) AppendCompactedWithContext(message string, replacement []Item, retained *retainedctx.RetainedContext, now time.Time) error {
	return r.AppendCompactedWithResumeMetadata(message, replacement, retained, nil, nil, now)
}

// AppendCompactedWithResumeMetadata also persists the checkpoint's window
// number and its Rust #51402 resume metadata. Rust stamps both on the compacted
// item (`CompactedItem::window_number` / `resume_metadata`) so a cold resume
// restores the window the compaction started and the provenance of the newest
// regular turn instead of falling back to the model-context root. The reader
// only accepts a checkpoint that names a window
// (`selectAttributionCheckpoint`), so the window number is part of the contract,
// not decoration.
func (r *Recorder) AppendCompactedWithResumeMetadata(message string, replacement []Item, retained *retainedctx.RetainedContext, resume *CompactionResumeMetadata, windowNumber *uint64, now time.Time) error {
	return r.AppendCompactedWithCheckpoint(message, replacement, retained, resume, windowNumber, "", nil, nil, now)
}

// AppendCompactedWithCheckpoint also persists the compaction response identity
// and latest response usage record (Rust #41912).
func (r *Recorder) AppendCompactedWithCheckpoint(message string, replacement []Item, retained *retainedctx.RetainedContext, resume *CompactionResumeMetadata, windowNumber *uint64, compactionResponseID string, latestTokenUsage *TokenUsageRecord, guardianHistory json.RawMessage, now time.Time, windowIDs ...string) error {
	return r.AppendCompactedWithCheckpointAndOrigins(message, replacement, retained, resume, windowNumber, compactionResponseID, latestTokenUsage, guardianHistory, nil, now, windowIDs...)
}

// AppendCompactedWithCheckpointAndOrigins is AppendCompactedWithCheckpoint plus
// Rust #39192/#70172's bounded MCP resource-origin provenance snapshot.
func (r *Recorder) AppendCompactedWithCheckpointAndOrigins(message string, replacement []Item, retained *retainedctx.RetainedContext, resume *CompactionResumeMetadata, windowNumber *uint64, compactionResponseID string, latestTokenUsage *TokenUsageRecord, guardianHistory json.RawMessage, mcpResourceOrigins json.RawMessage, now time.Time, windowIDs ...string) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	type historyEntry struct {
		raw      json.RawMessage
		metadata json.RawMessage
	}
	entries := make([]historyEntry, 0, len(replacement))
	hasHarnessMetadata := false
	for i := range replacement {
		item := replacement[i]
		raw := json.RawMessage(nil)
		if importedCompactedItemMarker(&item) && len(item.Raw) > 0 {
			// Imported compaction summaries mirror Rust's freshly exported
			// ResponseItemEnvelope: preserve the raw message verbatim and do not
			// synthesize turn_id/create_time fields that were never part of it.
			raw = append(json.RawMessage(nil), item.Raw...)
		} else {
			line, err := LineFromItem(&item, now)
			if err != nil {
				return err
			}
			raw = line.Item
		}
		if len(raw) == 0 {
			data, marshalErr := json.Marshal(item)
			if marshalErr != nil {
				return marshalErr
			}
			raw = data
		}
		entry := historyEntry{raw: append(json.RawMessage(nil), raw...)}
		if metadata, ok := rolloutItemHarnessMetadata(item); ok {
			entry.metadata = append(json.RawMessage(nil), metadata...)
			hasHarnessMetadata = true
		}
		entries = append(entries, entry)
	}
	history := make([]json.RawMessage, 0, len(entries))
	var historyMetadata []json.RawMessage
	if hasHarnessMetadata {
		// Rust #38058: emit an aligned sidecar only when at least one
		// replacement item carries harness metadata. Missing items use
		// CodexHarnessMetadata::default(), which serializes client_authored:false.
		historyMetadata = make([]json.RawMessage, 0, len(entries))
	}
	for i := range entries {
		history = append(history, entries[i].raw)
		if hasHarnessMetadata {
			if len(entries[i].metadata) > 0 {
				historyMetadata = append(historyMetadata, entries[i].metadata)
			} else {
				historyMetadata = append(historyMetadata, json.RawMessage(`{"client_authored":false}`))
			}
		}
	}
	var compactionID *string
	if value := strings.TrimSpace(compactionResponseID); value != "" {
		compactionID = &value
	}
	firstWindowID, previousWindowID, currentWindowID := "", "", ""
	if len(windowIDs) > 0 {
		firstWindowID = strings.TrimSpace(windowIDs[0])
	}
	if len(windowIDs) > 1 {
		previousWindowID = strings.TrimSpace(windowIDs[1])
	}
	if len(windowIDs) > 2 {
		currentWindowID = strings.TrimSpace(windowIDs[2])
	}
	var encodedReplacementHistory json.RawMessage
	if replacement != nil {
		encoded, marshalErr := json.Marshal(history)
		if marshalErr != nil {
			return marshalErr
		}
		encodedReplacementHistory = encoded
	}
	payloadValues := struct {
		Message                    string                       `json:"message"`
		ReplacementHistory         json.RawMessage              `json:"replacement_history,omitempty"`
		GuardianHistory            json.RawMessage              `json:"guardian_history,omitempty"`
		ReplacementHistoryMetadata []json.RawMessage            `json:"replacement_history_metadata,omitempty"`
		RetainedContext            *retainedctx.RetainedContext `json:"retained_context,omitempty"`
		McpResourceOrigins         json.RawMessage              `json:"mcp_resource_origins,omitempty"`
		WindowNumber               *uint64                      `json:"window_number,omitempty"`
		FirstWindowID              string                       `json:"first_window_id,omitempty"`
		PreviousWindowID           string                       `json:"previous_window_id,omitempty"`
		WindowID                   string                       `json:"window_id,omitempty"`
		ResumeMetadata             *CompactionResumeMetadata    `json:"resume_metadata,omitempty"`
		CompactionResponseID       *string                      `json:"compaction_response_id"`
		LatestTokenUsageRecord     *TokenUsageRecord            `json:"latest_token_usage_record"`
	}{
		Message:                    strings.TrimSpace(message),
		ReplacementHistory:         encodedReplacementHistory,
		GuardianHistory:            guardianHistory,
		ReplacementHistoryMetadata: historyMetadata,
		RetainedContext:            retained,
		McpResourceOrigins:         mcpResourceOrigins,
		WindowNumber:               windowNumber,
		FirstWindowID:              firstWindowID,
		PreviousWindowID:           previousWindowID,
		WindowID:                   currentWindowID,
		ResumeMetadata:             resume,
		CompactionResponseID:       compactionID,
		LatestTokenUsageRecord:     latestTokenUsage,
	}
	payload, err := json.Marshal(payloadValues)
	if err != nil {
		return err
	}
	return r.AppendLine(Line{
		Type:      "compacted",
		Timestamp: now.UTC().Format(time.RFC3339Nano),
		Payload:   payload,
	})
}

// rolloutItemHarnessMetadata returns the harness-owned metadata carried on a
// replacement history item (Rust CodexHarnessMetadata, #38058). It is stored
// out-of-band in the item's data map and never included in the model-visible
// response item payload.

func importedCompactedItemMarker(item *Item) bool {
	if item == nil {
		return false
	}
	for _, fields := range []map[string]any{item.Metadata, item.Data} {
		if flag, ok := fields["externalImportCompaction"].(bool); ok && flag {
			return true
		}
	}
	return false
}

func rolloutItemHarnessMetadata(item Item) (json.RawMessage, bool) {
	if len(item.Data) == 0 {
		return nil, false
	}
	value, ok := item.Data["harness_metadata"]
	if !ok || value == nil {
		return nil, false
	}
	var raw json.RawMessage
	switch typed := value.(type) {
	case json.RawMessage:
		raw = append(json.RawMessage(nil), typed...)
	case []byte:
		raw = append(json.RawMessage(nil), typed...)
	case string:
		if strings.TrimSpace(typed) == "" {
			return nil, false
		}
		raw = json.RawMessage(typed)
	default:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return nil, false
		}
		raw = encoded
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false
	}
	return raw, true
}

func LineFromItem(item *Item, now time.Time) (*Line, error) {
	if item == nil {
		return nil, errors.New("rollout item is nil")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	raw := item.Raw
	if len(raw) > 0 {
		var object map[string]any
		if json.Unmarshal(raw, &object) == nil && !legacyRolloutItemWrapper(object) {
			stampResponseItemTurnID(object, item)
			stampResponseItemCreateTime(object, now)
			if encoded, marshalErr := json.Marshal(object); marshalErr == nil {
				raw = encoded
			}
		}
	}
	if len(raw) == 0 || legacyRolloutRawItem(raw) {
		payload, ok := canonicalResponseItemPayload(item)
		if !ok {
			payload = item
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		raw = data
	}
	if len(raw) > 0 {
		var object map[string]any
		if json.Unmarshal(raw, &object) == nil && !legacyRolloutItemWrapper(object) {
			stampResponseItemCreateTime(object, now)
			if encoded, marshalErr := json.Marshal(object); marshalErr == nil {
				raw = encoded
			}
		}
	}
	line := &Line{
		Type:       "response_item",
		Timestamp:  now.UTC().Format(time.RFC3339Nano),
		Item:       append(json.RawMessage(nil), raw...),
		ItemID:     item.ID,
		Role:       item.Role,
		ResponseID: item.ResponseID,
		Data:       cloneAnyMap(item.Data),
	}
	if raw, ok := item.Data["harness_metadata"].(json.RawMessage); ok {
		line.ItemMetadata = append(json.RawMessage(nil), raw...)
	} else if raw, ok := item.Data["harness_metadata"].(string); ok && strings.TrimSpace(raw) != "" {
		line.ItemMetadata = json.RawMessage(raw)
	}
	if turnID, ok := item.Metadata["turnId"].(string); ok {
		line.TurnID = turnID
	}
	if line.TurnID == "" {
		if turnID, ok := item.Metadata["turn_id"].(string); ok {
			line.TurnID = turnID
		}
	}
	return line, nil
}

func (r *Recorder) AppendLine(line Line) error {
	if r == nil || r.file == nil {
		return errors.New("rollout recorder is closed")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.paginated {
		if line.Ordinal == nil {
			ordinal := r.nextOrdinal
			line.Ordinal = &ordinal
		} else if *line.Ordinal != r.nextOrdinal {
			return fmt.Errorf("paginated rollout expected ordinal %d, got %d", r.nextOrdinal, *line.Ordinal)
		}
	}
	data, err := json.Marshal(line)
	if err != nil {
		return err
	}
	if _, err := r.file.Write(append(data, '\n')); err != nil {
		return err
	}
	if r.paginated {
		r.nextOrdinal++
	}
	if line.Type == "realtime_item" {
		payload := line.Payload
		if len(line.RealtimeItem) > 0 {
			payload = line.RealtimeItem
		}
		if realtimeObservationPresent(payload) {
			r.realtimeSyncPending = true
		}
	}
	return nil
}

func realtimeObservationPresent(payload json.RawMessage) bool {
	if len(payload) == 0 {
		return false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return false
	}
	raw, ok := fields["observed_at_ms"]
	return ok && len(raw) > 0 && string(raw) != "null"
}

// syncRealtimeDirectoriesLocked confirms the directory barriers required by
// the first realtime observation. Callers hold r.mu. A failure leaves the
// barrier pending so the next flush retries it.
func (r *Recorder) syncRealtimeDirectoriesLocked() error {
	if !r.realtimeSyncPending {
		return nil
	}
	if runtime.GOOS == "windows" {
		r.realtimeSyncPending = false
		return nil
	}
	if !r.directoriesResolved {
		directories, err := rolloutDirectoriesToSync(r.path)
		if err != nil {
			return err
		}
		r.directoriesToSync = directories
		r.directoriesResolved = true
	}
	for _, directory := range r.directoriesToSync {
		file, err := os.Open(directory)
		if err != nil {
			return err
		}
		syncErr := file.Sync()
		closeErr := file.Close()
		if syncErr != nil {
			return syncErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	r.directoriesToSync = nil
	r.directoriesResolved = false
	r.realtimeSyncPending = false
	return nil
}

func (r *Recorder) Flush() error {
	r.mu.Lock()
	if r.file == nil {
		r.mu.Unlock()
		return nil
	}
	err := r.file.Sync()
	if err == nil {
		err = r.syncRealtimeDirectoriesLocked()
	}
	path, callback := r.path, r.afterFlush
	r.mu.Unlock()
	if err == nil && callback != nil {
		callback(path)
	}
	return err
}

func (r *Recorder) Close() error {
	r.mu.Lock()
	if r.file == nil {
		syncErr := r.syncRealtimeDirectoriesLocked()
		path, callback := r.path, r.afterFlush
		r.mu.Unlock()
		if syncErr == nil && callback != nil {
			callback(path)
		}
		return syncErr
	}
	syncErr := r.file.Sync()
	if syncErr == nil {
		syncErr = r.syncRealtimeDirectoriesLocked()
	}
	closeErr := r.file.Close()
	r.file = nil
	path, callback := r.path, r.afterFlush
	r.mu.Unlock()
	if syncErr == nil && callback != nil {
		callback(path)
	}
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func cloneHistoryPosition(value *HistoryPosition) *HistoryPosition {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneUint64Ptr(value *uint64) *uint64 {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

// ParseRolloutLine decodes one raw rollout line. It mirrors Rust's public
// parse_rollout_line helper used by bounded history scans.
func ParseRolloutLine(raw []byte) (Line, error) {
	var line Line
	err := unmarshalLine(bytes.TrimRight(raw, "\r\n"), &line)
	return line, err
}

func Load(path string) ([]Line, int, error) {
	// Rust's `open_rollout_line_reader` resolves the current representation and
	// retries a not-found transition, recording one read metric per reader.
	lineReader, err := OpenRolloutLineReader(path)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = lineReader.Close() }()
	var lines []Line
	parseErrors := 0
	for {
		raw, readErr := lineReader.ReadLine()
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return lines, parseErrors, readErr
		}
		raw = bytes.TrimRight(raw, "\r\n")
		// Rust's `load_rollout_items` skips whitespace-only lines instead of
		// counting them as parse errors (rollout/src/recorder.rs:
		// `if line.trim().is_empty() { continue; }`), which keeps the reported
		// parse-error count identical across representations that carry a blank
		// separator line.
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var line Line
		if err := unmarshalLine(raw, &line); err != nil {
			parseErrors++
		} else {
			lines = append(lines, line)
		}
	}
	return lines, parseErrors, nil
}

// EnsureRustCompatibleSessionMeta makes legacy Go rollouts readable by the
// Rust ThreadStore used by the Desktop app. Older Go rollouts omitted required
// string fields when they were empty, so Rust discarded their session_meta
// record. Appending a complete metadata record is safe for an active rollout
// and avoids rewriting a file that another recorder may still have open.
func EnsureRustCompatibleSessionMeta(path string) (string, error) {
	existing, ok := ExistingRolloutPath(path)
	if !ok {
		return "", os.ErrNotExist
	}
	if strings.HasSuffix(strings.ToLower(existing), ".zst") {
		var err error
		existing, err = MaterializeRolloutForReference(existing)
		if err != nil {
			return "", err
		}
	}
	compatible, err := hasRustCompatibleSessionMeta(existing)
	if err != nil {
		return "", err
	}
	if compatible {
		return existing, nil
	}
	meta, err := FirstSessionMeta(existing)
	if err != nil {
		return "", err
	}
	if meta == nil || strings.TrimSpace(meta.ID) == "" {
		return "", errors.New("rollout session metadata is missing a thread id")
	}
	compatibilityMeta := *meta
	if strings.TrimSpace(compatibilityMeta.SessionID) == "" {
		compatibilityMeta.SessionID = compatibilityMeta.ID
	}
	now := time.Now().UTC()
	if strings.TrimSpace(compatibilityMeta.Timestamp) == "" {
		compatibilityMeta.Timestamp = now.Format(time.RFC3339)
	}
	encoded, err := json.Marshal(Line{
		Type:      "session_meta",
		Timestamp: now.Format(time.RFC3339Nano),
		Meta:      &compatibilityMeta,
	})
	if err != nil {
		return "", err
	}
	file, err := os.OpenFile(existing, os.O_APPEND|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	defer file.Close()
	if info, statErr := file.Stat(); statErr != nil {
		return "", statErr
	} else if info.Size() > 0 {
		last := make([]byte, 1)
		if _, readErr := file.ReadAt(last, info.Size()-1); readErr != nil {
			return "", readErr
		}
		if last[0] != '\n' {
			encoded = append([]byte{'\n'}, encoded...)
		}
	}
	encoded = append(encoded, '\n')
	if _, err := file.Write(encoded); err != nil {
		return "", err
	}
	if err := file.Sync(); err != nil {
		return "", err
	}
	return existing, nil
}

func hasRustCompatibleSessionMeta(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	for {
		raw, readErr := reader.ReadBytes('\n')
		if len(raw) > 0 {
			var envelope struct {
				Type    string                     `json:"type"`
				Payload map[string]json.RawMessage `json:"payload"`
			}
			if json.Unmarshal(bytes.TrimSpace(raw), &envelope) == nil && envelope.Type == "session_meta" {
				if rustRequiredSessionMetaStrings(envelope.Payload) {
					return true, nil
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return false, nil
			}
			return false, readErr
		}
	}
}

func rustRequiredSessionMetaStrings(payload map[string]json.RawMessage) bool {
	for _, key := range []string{"session_id", "id", "timestamp", "cwd", "originator", "cli_version"} {
		raw, ok := payload[key]
		if !ok {
			return false
		}
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return false
		}
	}
	return true
}

// PlainRolloutPath returns the canonical state-DB path for either a plain or compressed rollout.
func PlainRolloutPath(path string) string {
	if strings.HasSuffix(strings.ToLower(path), ".jsonl.zst") {
		return strings.TrimSuffix(path, filepath.Ext(path))
	}
	return path
}

// ExistingRolloutPath resolves the canonical plain state-DB path to the
// rollout file that currently exists, including its compressed representation.
func ExistingRolloutPath(path string) (string, bool) {
	plain := PlainRolloutPath(strings.TrimSpace(path))
	if plain == "" {
		return "", false
	}
	for _, candidate := range []string{plain, plain + ".zst"} {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate, true
		}
	}
	return "", false
}

// ReadRolloutPrefix mirrors Rust `read_rollout_prefix`
// (codex-rs/rollout/src/seekable_reader.rs, Rust #44175): it returns at most
// maxBytes DECODED rollout bytes, resolving the plain or compressed
// representation without materializing a durable JSONL file. Plain siblings win
// over a compressed copy, matching `RolloutReader::open`. ok is false for a
// missing or non-regular source (Rust returns `Ok(None)`).
func ReadRolloutPrefix(path string, maxBytes int64) ([]byte, bool, error) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	existing, found := ExistingRolloutPath(path)
	if !found {
		return nil, false, nil
	}
	info, err := os.Stat(existing)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, nil
	}
	file, err := os.Open(existing)
	if err != nil {
		return nil, false, err
	}
	defer file.Close()
	var reader io.Reader = file
	if strings.HasSuffix(strings.ToLower(existing), ".zst") {
		decoder, decodeErr := zstd.NewReader(file)
		if decodeErr != nil {
			return nil, false, decodeErr
		}
		defer decoder.Close()
		reader = decoder
	}
	var buffer bytes.Buffer
	if _, err := io.Copy(&buffer, io.LimitReader(reader, maxBytes)); err != nil {
		return nil, false, err
	}
	return buffer.Bytes(), true, nil
}

// MaterializeRolloutForReference restores a compressed rollout to its
// canonical JSONL path before a HistoryPosition records physical byte offsets.
func MaterializeRolloutForReference(path string) (string, error) {
	materializeReferenceMu.Lock()
	defer materializeReferenceMu.Unlock()

	plain := PlainRolloutPath(strings.TrimSpace(path))
	if plain == "" {
		return "", errors.New("rollout path is required")
	}
	startedAt := time.Now()
	stage := "read_metadata"
	outcome, result, err := materializeRolloutForReferenceLocked(plain, &stage)
	if err != nil {
		rolloutCompressionFailure(rolloutCompressionMaterializeCounter, "outcome", nil, stage, err)
		rolloutCompressionMaterializeDuration("failed", time.Since(startedAt))
		return "", err
	}
	rolloutCompressionMaterialize(outcome)
	if outcome == "decompressed" {
		rolloutCompressionMaterializeDuration(outcome, time.Since(startedAt))
	}
	return result, nil
}

// materializeRolloutForReferenceLocked ports Rust's
// `materialize_rollout_for_append_blocking`: a compressed rollout is decoded to a
// sibling temp file, verified, and published with a no-clobber rename. `stage`
// carries the failing step for the failure metric labels.
func materializeRolloutForReferenceLocked(plain string, stage *string) (string, string, error) {
	if info, err := os.Stat(plain); err == nil && info.Mode().IsRegular() {
		return "plain_exists", plain, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	compressed := plain + ".zst"
	metadata, err := os.Stat(compressed)
	if errors.Is(err, os.ErrNotExist) {
		return "missing", plain, nil
	}
	if err != nil {
		return "", "", err
	}
	*stage = "prepare_directory"
	if parent := filepath.Dir(plain); parent != "" && parent != "." {
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return "", "", err
		}
	}
	*stage = "create_temp"
	// Restoration timestamps can make the staged file look stale. Keep the
	// managed name distinct from the compressed-worker's "*.tmp" cleanup.
	temporary, err := os.CreateTemp(filepath.Dir(plain), ".rollout-materialize-*")
	if err != nil {
		return "", "", err
	}
	temporaryPath := temporary.Name()
	published := false
	defer func() {
		_ = temporary.Close()
		_ = os.Remove(temporaryPath)
	}()
	*stage = "open_source"
	input, err := os.Open(compressed)
	if err != nil {
		return "", "", err
	}
	*stage = "decode_and_write"
	decoder, err := zstd.NewReader(input)
	if err != nil {
		_ = input.Close()
		return "", "", err
	}
	_, copyErr := io.Copy(temporary, decoder)
	decoder.Close()
	closeInputErr := input.Close()
	if copyErr != nil {
		return "", "", copyErr
	}
	if closeInputErr != nil {
		return "", "", closeInputErr
	}
	*stage = "flush"
	if err := temporary.Sync(); err != nil {
		return "", "", err
	}
	*stage = "set_metadata"
	if err := preserveRolloutAccessMetadata(compressed, temporaryPath, metadata); err != nil {
		return "", "", err
	}
	*stage = "verify"
	reopened, err := os.Open(temporaryPath)
	if err != nil {
		return "", "", err
	}
	if err := reopened.Close(); err != nil {
		return "", "", err
	}
	*stage = "sync"
	if err := temporary.Sync(); err != nil {
		return "", "", err
	}
	if err := temporary.Close(); err != nil {
		return "", "", err
	}
	*stage = "publish"
	if err := os.Link(temporaryPath, plain); err == nil {
		published = true
	} else if _, statErr := os.Stat(plain); statErr == nil {
		published = true
	} else {
		destination, createErr := os.OpenFile(plain, os.O_CREATE|os.O_EXCL|os.O_WRONLY, metadata.Mode().Perm())
		if createErr != nil {
			return "", "", createErr
		}
		source, openErr := os.Open(temporaryPath)
		if openErr != nil {
			_ = destination.Close()
			return "", "", openErr
		}
		_, copyErr = io.Copy(destination, source)
		_ = source.Close()
		if copyErr != nil {
			_ = destination.Close()
			_ = os.Remove(plain)
			return "", "", copyErr
		}
		if err := preserveRolloutAccessMetadata(compressed, plain, metadata); err != nil {
			_ = destination.Close()
			_ = os.Remove(plain)
			return "", "", err
		}
		if reopened, err := os.Open(plain); err != nil {
			_ = destination.Close()
			_ = os.Remove(plain)
			return "", "", err
		} else if err := reopened.Close(); err != nil {
			_ = destination.Close()
			_ = os.Remove(plain)
			return "", "", err
		}
		if err := destination.Sync(); err != nil {
			_ = destination.Close()
			_ = os.Remove(plain)
			return "", "", err
		}
		if err := destination.Close(); err != nil {
			_ = os.Remove(plain)
			return "", "", err
		}
		published = true
	}
	if published {
		*stage = "remove_source"
		if err := os.Remove(compressed); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", "", err
		}
	}
	return "decompressed", plain, nil
}

// RolloutByteLength reports the uncompressed JSONL length used by persisted
// HistoryPosition byte offsets.
func RolloutByteLength(path string) (uint64, error) {
	existing, ok := ExistingRolloutPath(path)
	if !ok {
		return 0, os.ErrNotExist
	}
	if !strings.HasSuffix(strings.ToLower(existing), ".zst") {
		info, err := os.Stat(existing)
		if err != nil {
			return 0, err
		}
		return uint64(info.Size()), nil
	}
	file, err := os.Open(existing)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	decoder, err := zstd.NewReader(file)
	if err != nil {
		return 0, err
	}
	defer decoder.Close()
	count, err := io.Copy(io.Discard, decoder)
	if err != nil {
		return 0, err
	}
	return uint64(count), nil
}

func unmarshalLine(data []byte, line *Line) error {
	if err := json.Unmarshal(data, line); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err == nil {
		if metadata, ok := raw["metadata"]; ok && len(metadata) > 0 && string(metadata) != "null" && len(line.ItemMetadata) == 0 {
			line.ItemMetadata = append(json.RawMessage(nil), metadata...)
		}
		if payload, ok := raw["payload"]; ok {
			if len(line.Payload) == 0 {
				line.Payload = append(json.RawMessage(nil), payload...)
			}
			switch line.Type {
			case "session_meta":
				if line.Meta == nil {
					var meta SessionMeta
					if err := json.Unmarshal(payload, &meta); err == nil && meta.ID != "" {
						line.Meta = &meta
					}
				}
			case "response_item":
				if len(line.Item) == 0 {
					line.Item = append(json.RawMessage(nil), payload...)
				}
			case "event_msg":
				if line.ThreadRolledBack == nil {
					line.ThreadRolledBack = rollbackEventFromPayload(payload)
				}
			case "compacted":
				line.Payload = append(json.RawMessage(nil), payload...)
			case "turn_context":
				line.TurnContext = append(json.RawMessage(nil), payload...)
			case "world_state":
				line.WorldState = append(json.RawMessage(nil), payload...)
			case "security_risk_score":
				line.SecurityRiskScore = append(json.RawMessage(nil), payload...)
			case "retained_context":
				line.RetainedContext = append(json.RawMessage(nil), payload...)
			case "realtime_item":
				line.RealtimeItem = append(json.RawMessage(nil), payload...)
			}
		}
		if line.ThreadRolledBack == nil {
			if payload, ok := raw["thread_rolled_back"]; ok {
				line.ThreadRolledBack = rollbackEventFromPayload(payload)
			}
		}
		if len(line.TurnContext) == 0 {
			if payload, ok := raw["turn_context"]; ok {
				line.TurnContext = append(json.RawMessage(nil), payload...)
			}
		}
		if len(line.WorldState) == 0 {
			if payload, ok := raw["world_state"]; ok {
				line.WorldState = append(json.RawMessage(nil), payload...)
			}
		}
		if len(line.SecurityRiskScore) == 0 {
			if payload, ok := raw["security_risk_score"]; ok {
				line.SecurityRiskScore = append(json.RawMessage(nil), payload...)
			}
		}
		if len(line.RetainedContext) == 0 {
			if payload, ok := raw["retained_context"]; ok {
				line.RetainedContext = append(json.RawMessage(nil), payload...)
			}
		}
		if len(line.RealtimeItem) == 0 {
			if payload, ok := raw["realtime_item"]; ok {
				line.RealtimeItem = append(json.RawMessage(nil), payload...)
			}
		}
	}
	if line.Type == "response_item" {
		line.Type = "item"
	}
	return nil
}

// RustCompactedMcpResourceOrigins extracts the mcp_resource_origins raw field
// from a compacted payload (snake_case per Rust CompactedItemWire). It is
// parsed independently because decodeCompactedPayloadFields may normalize
// unrelated keys.
func RustCompactedMcpResourceOrigins(data json.RawMessage) json.RawMessage {
	if len(data) == 0 {
		return nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	value, ok := raw["mcp_resource_origins"]
	if !ok {
		value, ok = raw["mcpResourceOrigins"]
		if !ok {
			return nil
		}
	}
	trimmed := strings.TrimSpace(string(value))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	return append(json.RawMessage(nil), value...)
}

func compactedEventFromPayload(data json.RawMessage) *CompactedEvent {
	if len(data) == 0 {
		return nil
	}
	fields := decodeCompactedPayloadFields(data)
	if !fields.Present {
		return nil
	}
	var event CompactedEvent
	if err := json.Unmarshal(data, &event); err != nil {
		return nil
	}
	// Keep the typed event's presence semantics aligned with CompactedItemWire:
	// absent/null replacement_history is None (nil raw), while [] is Some(empty)
	// and must remain non-nil after a round trip.
	if !fields.HasReplacement {
		event.ReplacementHistory = nil
	} else {
		event.ReplacementHistory = append(json.RawMessage(nil), fields.ReplacementHistory...)
	}
	return &event
}

// ReplayMcpResourceOriginsEvent decodes one rollout event_msg payload into a
// provider-neutral resource-origin observation for cold-resume replay. It
// mirrors Rust ResourceOrigins::observe for TurnStarted, ItemCompleted
// (McpToolCall completed), legacy McpToolCallEnd, and ThreadRolledBack.
// callCurrentTurn is used only by legacy McpToolCallEnd (Rust uses
// current_turn_id, not event.turn_id, for that variant).
type ReplayMcpResourceOriginsEvent struct {
	Kind            string
	TurnID          string
	HasTurnID       bool
	CallID          string
	Server          string
	Tool            string
	Arguments       any
	ConnectorID     string
	HasConnectorID  bool
	LinkID          string
	HasLinkID       bool
	URI             string
	IsError         bool
	Content         []any
	IsSuccess       bool
	NumTurns        int
	CallCurrentTurn bool
}

// DecodeReplayMcpResourceOriginsEvent parses one event_msg payload. It returns
// ok=false for unrelated events. Unknown shapes are ignored like Rust observe.
func DecodeReplayMcpResourceOriginsEvent(data json.RawMessage) (ReplayMcpResourceOriginsEvent, bool) {
	payload := mapFromAny(data)
	if payload == nil {
		return ReplayMcpResourceOriginsEvent{}, false
	}
	kind, _ := payload["type"].(string)
	switch strings.ToLower(kind) {
	case "task_started", "turn_started", "turnstarted":
		turnID, _ := payload["turn_id"].(string)
		if turnID == "" {
			if camel, ok := payload["turnId"].(string); ok {
				turnID = camel
			}
		}
		return ReplayMcpResourceOriginsEvent{Kind: "turn_started", TurnID: turnID, HasTurnID: true}, true
	case "item_completed", "itemcompleted":
		item := mapFromAny(payload["item"])
		if item == nil {
			return ReplayMcpResourceOriginsEvent{}, false
		}
		itemType, _ := item["type"].(string)
		if strings.ToLower(itemType) != "mcptoolcall" && strings.ToLower(itemType) != "mcp_tool_call" {
			if itemType == "" && item["server"] != nil && item["tool"] != nil {
				itemType = "mcpToolCall"
			} else {
				return ReplayMcpResourceOriginsEvent{}, false
			}
		}
		status, _ := item["status"].(string)
		if strings.ToLower(status) != "completed" {
			return ReplayMcpResourceOriginsEvent{}, false
		}
		turnID, _ := payload["turn_id"].(string)
		if turnID == "" {
			if camel, ok := payload["turnId"].(string); ok {
				turnID = camel
			}
		}
		callID := firstNonEmpty(anyString(item, "id", "call_id", "callId"), anyString(mapFromAny(item["appContext"]), "callId"))
		server, _ := item["server"].(string)
		tool, _ := item["tool"].(string)
		appContext := mapFromAny(item["appContext"])
		if appContext == nil {
			appContext = mapFromAny(item["app_context"])
		}
		connectorID, hasConnector := rawFirstStringField(item, "connectorId", "connector_id")
		if !hasConnector && appContext != nil {
			connectorID, hasConnector = rawFirstStringField(appContext, "connectorId", "connector_id")
		}
		linkID, hasLink := rawFirstStringField(item, "linkId", "link_id")
		if !hasLink && appContext != nil {
			linkID, hasLink = rawFirstStringField(appContext, "linkId", "link_id")
		}
		uri, _ := rawFirstStringField(item, "mcpAppResourceUri", "mcp_app_resource_uri")
		if uri == "" && appContext != nil {
			uri, _ = rawFirstStringField(appContext, "resourceUri", "resource_uri")
		}
		ev := ReplayMcpResourceOriginsEvent{
			Kind:           "item_completed",
			TurnID:         turnID,
			HasTurnID:      true,
			CallID:         callID,
			Server:         server,
			Tool:           tool,
			Arguments:      item["arguments"],
			ConnectorID:    connectorID,
			HasConnectorID: hasConnector,
			LinkID:         linkID,
			HasLinkID:      hasLink,
			URI:            uri,
		}
		if result := mapFromAny(item["result"]); result != nil {
			if isError, ok := mcpResultIsError(result); ok {
				ev.IsError = isError
			}
			if content, ok := result["content"].([]any); ok {
				ev.Content = content
			}
		}
		ev.IsSuccess = !ev.IsError
		return ev, true
	case "mcp_tool_call_end", "mcptoolcallend":
		callID, _ := payload["call_id"].(string)
		if callID == "" {
			callID, _ = payload["callId"].(string)
		}
		invocation := mapFromAny(payload["invocation"])
		if invocation == nil {
			return ReplayMcpResourceOriginsEvent{}, false
		}
		server, _ := invocation["server"].(string)
		tool, _ := invocation["tool"].(string)
		connectorID, hasConnector := rawFirstStringField(payload, "connector_id", "connectorId")
		linkID, hasLink := rawFirstStringField(payload, "link_id", "linkId")
		uri, _ := rawFirstStringField(payload, "mcp_app_resource_uri", "mcpAppResourceUri")
		if uri == "" {
			uri, _ = rawFirstStringField(payload, "resource_uri", "resourceUri")
		}
		ev := ReplayMcpResourceOriginsEvent{
			Kind:            "legacy_mcp_tool_call_end",
			CallID:          callID,
			Server:          server,
			Tool:            tool,
			Arguments:       invocation["arguments"],
			ConnectorID:     connectorID,
			HasConnectorID:  hasConnector,
			LinkID:          linkID,
			HasLinkID:       hasLink,
			URI:             uri,
			CallCurrentTurn: true,
		}
		resultEnvelope := mapFromAny(payload["result"])
		if resultEnvelope == nil {
			return ev, true
		}
		if okResult, present := resultEnvelope["Ok"]; present {
			if result := mapFromAny(okResult); result != nil {
				if isError, ok := mcpResultIsError(result); ok {
					ev.IsError = isError
				}
				if content, ok := result["content"].([]any); ok {
					ev.Content = content
				}
			}
			ev.IsSuccess = !ev.IsError
		} else {
			// Err(_) is not a successful call; do not record an origin.
			ev.IsSuccess = false
		}
		return ev, true
	case "thread_rolled_back", "threadrolledback":
		numTurns := 0
		if value, ok := payload["num_turns"].(float64); ok {
			numTurns = int(value)
		} else if value, ok := payload["numTurns"].(float64); ok {
			numTurns = int(value)
		} else if value, ok := payload["num_turns"].(json.Number); ok {
			if n, err := value.Int64(); err == nil {
				numTurns = int(n)
			}
		}
		return ReplayMcpResourceOriginsEvent{Kind: "thread_rolled_back", NumTurns: numTurns}, true
	default:
		return ReplayMcpResourceOriginsEvent{}, false
	}
}

func rollbackEventFromPayload(data json.RawMessage) *RollbackEvent {
	if len(data) == 0 {
		return nil
	}
	var tagged struct {
		Type          string  `json:"type"`
		NumTurns      *uint32 `json:"num_turns"`
		NumTurnsCamel *uint32 `json:"numTurns"`
	}
	if err := json.Unmarshal(data, &tagged); err == nil {
		switch strings.ToLower(tagged.Type) {
		case "thread_rolled_back", "threadrolledback":
			if tagged.NumTurns != nil {
				return &RollbackEvent{NumTurns: *tagged.NumTurns}
			}
			if tagged.NumTurnsCamel != nil {
				return &RollbackEvent{NumTurns: *tagged.NumTurnsCamel}
			}
		}
	}
	if tagged.Type != "" {
		return nil
	}
	var direct struct {
		NumTurns      *uint32 `json:"num_turns"`
		NumTurnsCamel *uint32 `json:"numTurns"`
	}
	if err := json.Unmarshal(data, &direct); err == nil {
		switch {
		case direct.NumTurns != nil:
			return &RollbackEvent{NumTurns: *direct.NumTurns}
		case direct.NumTurnsCamel != nil:
			return &RollbackEvent{NumTurns: *direct.NumTurnsCamel}
		}
	}
	var variant struct {
		ThreadRolledBack *struct {
			NumTurns      *uint32 `json:"num_turns"`
			NumTurnsCamel *uint32 `json:"numTurns"`
		} `json:"ThreadRolledBack"`
		ThreadRolledBackSnake *struct {
			NumTurns      *uint32 `json:"num_turns"`
			NumTurnsCamel *uint32 `json:"numTurns"`
		} `json:"thread_rolled_back"`
	}
	if err := json.Unmarshal(data, &variant); err == nil {
		if variant.ThreadRolledBack != nil {
			if variant.ThreadRolledBack.NumTurns != nil {
				return &RollbackEvent{NumTurns: *variant.ThreadRolledBack.NumTurns}
			}
			if variant.ThreadRolledBack.NumTurnsCamel != nil {
				return &RollbackEvent{NumTurns: *variant.ThreadRolledBack.NumTurnsCamel}
			}
		}
		if variant.ThreadRolledBackSnake != nil {
			if variant.ThreadRolledBackSnake.NumTurns != nil {
				return &RollbackEvent{NumTurns: *variant.ThreadRolledBackSnake.NumTurns}
			}
			if variant.ThreadRolledBackSnake.NumTurnsCamel != nil {
				return &RollbackEvent{NumTurns: *variant.ThreadRolledBackSnake.NumTurnsCamel}
			}
		}
	}
	return nil
}

func ItemsFromLines(lines []Line) []Item {
	items := make([]Item, 0, len(lines))
	for i := range lines {
		if lines[i].ThreadRolledBack != nil {
			items = rollbackItems(items, int(lines[i].ThreadRolledBack.NumTurns))
			continue
		}
		if lines[i].Type == "compacted" {
			if replacement, ok := compactedReplacementItems(lines[i].Payload); ok {
				items = replacement
			}
			continue
		}
		if item, ok := ItemFromLine(&lines[i]); ok {
			items = append(items, *item)
		}
	}
	return items
}

// CompactedRetainedContext returns the retained-context snapshot of the latest
// checkpoint in the rollout, or nil when the rollout has none. It mirrors Rust's
// resume rule of reading `CompactedItem::retained_context` from the newest
// checkpoint before replaying later evidence.
func CompactedRetainedContext(lines []Line) *retainedctx.RetainedContext {
	plan := newRetainedRollbackPlan(lines)
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i].Type != "compacted" {
			continue
		}
		event := compactedEventFromPayload(lines[i].Payload)
		if event == nil || event.RetainedContext == nil {
			continue
		}
		return plan.filterContext(event.RetainedContext)
	}
	return nil
}

// SavedMessageRetention recovers the latest owned recorder policy even when a
// replay starts at a compaction checkpoint (Rust MessageRetention::saved,
// #62828). The newest owned settings snapshot or checkpoint decides; an item of
// the same kind without a policy for this thread ends the search.
func SavedMessageRetention(threadID string, lines []Line) *retainedctx.MessageRetention {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i].Type == "compacted" {
			event := compactedEventFromPayload(lines[i].Payload)
			if event == nil || event.RetainedContext == nil {
				continue
			}
			retention := event.RetainedContext.MessageRetentionPolicy()
			if retention != nil && retention.ThreadID == threadID {
				return retention
			}
			return nil
		}
		snapshot, ok := threadSettingsSnapshotFromEvent(lines[i].Payload)
		if !ok || snapshot.ThreadID != threadID {
			continue
		}
		if snapshot.GuardianRetention == nil {
			return nil
		}
		return &retainedctx.MessageRetention{
			ThreadID:                threadID,
			GuardianRetentionPolicy: *snapshot.GuardianRetention.Clone(),
		}
	}
	return nil
}

// HasCompactionCheckpoint reports whether the rollout contains a compaction
// checkpoint, whether or not that checkpoint carries retained context. A
// checkpoint written before retained context existed still replaced the model
// window, so a resumed thread cannot prove its earlier user instructions are
// complete.
func HasCompactionCheckpoint(lines []Line) bool {
	for i := range lines {
		if lines[i].Type == "compacted" {
			return true
		}
	}
	return false
}

func compactedReplacementItems(payload json.RawMessage) ([]Item, bool) {
	return compactedPayloadReplacementHistory(payload)
}

func rollbackItems(items []Item, numTurns int) []Item {
	if numTurns <= 0 || len(items) == 0 {
		return append([]Item(nil), items...)
	}
	turnIDs := make([]string, 0)
	seen := make(map[string]bool)
	for i := range items {
		turnID := itemTurnID(&items[i], i)
		if seen[turnID] {
			continue
		}
		seen[turnID] = true
		turnIDs = append(turnIDs, turnID)
	}
	if numTurns >= len(turnIDs) {
		return []Item{}
	}
	drop := make(map[string]bool)
	for _, turnID := range turnIDs[len(turnIDs)-numTurns:] {
		drop[turnID] = true
	}
	out := make([]Item, 0, len(items))
	for i := range items {
		if drop[itemTurnID(&items[i], i)] {
			continue
		}
		out = append(out, items[i])
	}
	return out
}

func itemTurnID(item *Item, index int) string {
	if item != nil {
		if value, ok := item.Metadata["turnId"].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
		if value, ok := item.Metadata["turn_id"].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
		if value, ok := item.Data["turnId"].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
		if value, ok := item.Data["turn_id"].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
	}
	return fmt.Sprintf("turn-%d", index+1)
}

func ItemFromLine(line *Line) (*Item, bool) {
	if line == nil || line.Type != "item" {
		return nil, false
	}
	var item Item
	if len(line.Item) > 0 {
		if err := json.Unmarshal(line.Item, &item); err != nil {
			item = Item{Raw: append(json.RawMessage(nil), line.Item...)}
		}
		item.Raw = append(json.RawMessage(nil), line.Item...)
	}
	if item.Type == "" {
		if value, ok := line.Data["type"].(string); ok {
			item.Type = value
		}
	}
	if item.ID == "" {
		item.ID = line.ItemID
	}
	if item.Role == "" {
		item.Role = line.Role
	}
	if item.ResponseID == "" {
		item.ResponseID = line.ResponseID
	}
	if item.Data == nil {
		item.Data = cloneAnyMap(line.Data)
	}
	if len(line.ItemMetadata) > 0 {
		if item.Data == nil {
			item.Data = map[string]any{}
		}
		item.Data["harness_metadata"] = append(json.RawMessage(nil), line.ItemMetadata...)
	}
	if item.Metadata == nil {
		item.Metadata = map[string]any{}
	}
	if line.TurnID != "" {
		item.Metadata["turnId"] = line.TurnID
	}
	if turnID := responseItemTurnID(item.Raw); turnID != "" {
		item.Metadata["turnId"] = turnID
	}
	return &item, item.Type != ""
}

func InputItemsFromLines(lines []Line, includeToolOutputs bool) []any {
	return InputItemsFromItems(ItemsFromLines(lines), includeToolOutputs)
}

func InputItemsFromItems(items []Item, includeToolOutputs bool) []any {
	for i := len(items) - 1; i >= 0; i-- {
		if importedCompactedItemMarker(&items[i]) {
			items = items[i:]
			break
		}
	}
	out := make([]any, 0, len(items))
	for i := range items {
		if input := inputItemFromItem(&items[i], includeToolOutputs); input != nil {
			out = append(out, input)
		}
	}
	return out
}

func rolloutItemDisplayOnly(item *Item) bool {
	if item == nil {
		return false
	}
	if value, _ := item.Metadata["displayOnly"].(bool); value {
		return true
	}
	value, _ := item.Data["displayOnly"].(bool)
	return value
}

func inputItemFromItem(item *Item, includeToolOutputs bool) any {
	if item == nil {
		return nil
	}
	if rolloutItemDisplayOnly(item) {
		return nil
	}
	if len(item.Raw) > 0 {
		var raw any
		if err := json.Unmarshal(item.Raw, &raw); err == nil {
			if object, ok := raw.(map[string]any); ok {
				if legacyRolloutItemWrapper(object) {
					return inputItemFromStructuredItem(item, includeToolOutputs)
				}
				delete(object, "internal_chat_message_metadata_passthrough")
			}
			return raw
		}
	}
	return inputItemFromStructuredItem(item, includeToolOutputs)
}

func inputItemFromStructuredItem(item *Item, includeToolOutputs bool) any {
	switch item.Type {
	case "message", "user_message", "agent_message", "assistant_message":
		return messageInputItem(item)
	case "function_call", "custom_tool_call", "tool_search_call":
		return toolCallInputItem(item)
	case "function_call_output", "custom_tool_call_output", "tool_search_output", "tool_output":
		if !includeToolOutputs {
			return nil
		}
		return toolOutputInputItem(item)
	default:
		if strings.TrimSpace(item.Text) == "" {
			return nil
		}
		return messageInputItem(item)
	}
}

func canonicalResponseItemPayload(item *Item) (any, bool) {
	if item == nil {
		return nil, false
	}
	var payload any
	switch item.Type {
	case "message", "user_message", "agent_message", "assistant_message":
		payload = messageInputItem(item)
	case "function_call", "custom_tool_call", "tool_search_call":
		payload = toolCallInputItem(item)
	case "function_call_output", "custom_tool_call_output", "tool_search_output", "tool_output":
		payload = toolOutputInputItem(item)
	default:
		return nil, false
	}
	object, ok := payload.(map[string]any)
	if !ok || object == nil {
		return nil, false
	}
	if responseItemID := strings.TrimSpace(item.ResponseItemID); responseItemID != "" {
		object["id"] = responseItemID
	} else if strings.TrimSpace(item.ID) != "" {
		object["id"] = item.ID
	}
	if object["type"] == "message" {
		if phase := firstNonEmpty(stringValue(item.Data, "phase"), stringValue(item.Metadata, "phase")); phase != "" {
			object["phase"] = phase
		}
	}
	stampResponseItemTurnID(object, item)
	return object, true
}

func stampResponseItemTurnID(object map[string]any, item *Item) {
	if object == nil || item == nil {
		return
	}
	turnID := firstNonEmpty(stringValue(item.Metadata, "turnId"), stringValue(item.Metadata, "turn_id"), stringValue(item.Data, "turnId"), stringValue(item.Data, "turn_id"))
	if turnID == "" {
		return
	}
	metadata, _ := object["internal_chat_message_metadata_passthrough"].(map[string]any)
	if metadata == nil {
		metadata = map[string]any{}
	}
	if strings.TrimSpace(stringValue(metadata, "turn_id")) == "" {
		metadata["turn_id"] = turnID
	}
	object["internal_chat_message_metadata_passthrough"] = metadata
}

// stampResponseItemCreateTime mirrors Rust #38272. It stores the fractional
// Unix creation time on locally authored durable response items without
// replacing a time already supplied by a client or an upstream response.
func stampResponseItemCreateTime(object map[string]any, now time.Time) {
	if object == nil || !responseItemCreateTimeEligible(object) {
		return
	}
	metadata, _ := object["internal_chat_message_metadata_passthrough"].(map[string]any)
	if metadata == nil {
		metadata = map[string]any{}
	}
	if !responseItemMetadataCreateTime(metadata).IsZero() {
		return
	}
	seconds := float64(now.UnixNano()) / 1e9
	metadata["create_time"] = json.Number(strconv.FormatFloat(seconds, 'f', -1, 64))
	object["internal_chat_message_metadata_passthrough"] = metadata
}

func responseItemCreateTimeEligible(object map[string]any) bool {
	if object == nil {
		return false
	}
	itemType := strings.TrimSpace(stringFromMap(object, "type"))
	if itemType == "message" {
		switch strings.TrimSpace(stringFromMap(object, "role")) {
		case "user", "developer":
			return true
		default:
			return false
		}
	}
	switch itemType {
	case "agent_message", "function_call_output", "custom_tool_call_output", "tool_search_output":
		return true
	default:
		return false
	}
}

func responseItemMetadataCreateTime(metadata map[string]any) time.Time {
	if metadata == nil {
		return time.Time{}
	}
	switch value := metadata["create_time"].(type) {
	case json.Number:
		return createTimeFromJSONNumber(value)
	case string:
		if value == "" {
			return time.Time{}
		}
		return createTimeFromJSONNumber(json.Number(value))
	case float64:
		return time.Unix(0, int64(value*1e9)).UTC()
	}
	return time.Time{}
}

func createTimeFromJSONNumber(value json.Number) time.Time {
	seconds, err := value.Float64()
	if err != nil {
		return time.Time{}
	}
	whole, fraction := math.Modf(seconds)
	if whole < 0 {
		return time.Time{}
	}
	return time.Unix(int64(whole), int64(fraction*1e9)).UTC()
}

func responseItemTurnID(raw json.RawMessage) string {
	var object map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &object) != nil {
		return ""
	}
	metadata, _ := object["internal_chat_message_metadata_passthrough"].(map[string]any)
	return firstNonEmpty(stringValue(metadata, "turn_id"), stringValue(metadata, "turnId"))
}

func legacyRolloutRawItem(raw json.RawMessage) bool {
	var object map[string]any
	return len(raw) > 0 && json.Unmarshal(raw, &object) == nil && legacyRolloutItemWrapper(object)
}

func legacyRolloutItemWrapper(object map[string]any) bool {
	if object == nil {
		return false
	}
	for _, key := range []string{"metadata", "data", "raw", "response_id"} {
		if _, ok := object[key]; ok {
			return true
		}
	}
	itemType := strings.TrimSpace(stringValue(object, "type"))
	_, hasText := object["text"]
	return hasText && (itemType == "message" || itemType == "user_message" || itemType == "agent_message" || itemType == "assistant_message")
}

// Rollout listing only decodes records that can still change a thread summary.
// Rust #62636 skips JSON parsing for lines without the event tag; the escape
// marker keeps records whose tag is spelled with a Unicode escape parseable.
var (
	rolloutListingEventMessageMarker  = []byte(`"event_msg"`)
	rolloutListingUnicodeEscapeMarker = []byte(`\u`)
)

type ThreadItem struct {
	Path             string
	ThreadID         string
	Preview          string
	FirstUserMessage string
	CWD              string
	Source           string
	HistoryMode      string
	ParentThreadID   string
	ForkedFromID     string
	AgentNickname    string
	AgentRole        string
	Model            string
	ModelProvider    string
	CLIVersion       string
	LastResponseID   string
	CreatedAt        time.Time
	UpdatedAt        time.Time
	RecencyAt        time.Time
	Archived         bool
	// AttachedThread marks a saved fork that is attached to its source. The
	// default rollout listing hides these rows (Rust #56351).
	AttachedThread bool
	// hasForkHistory marks a reference-backed fork whose stored prefix carries
	// prior history (Rust HeadTailSummary::has_fork_history). Such a rollout is
	// listed even when its local head has not produced a preview yet.
	hasForkHistory bool
}

// Rust's rollout listing reads only a bounded head of each rollout
// (codex-rs/rollout/src/list.rs: HEAD_RECORD_LIMIT/USER_EVENT_SCAN_LIMIT) so a
// large session history does not turn the resume picker into a full-file scan.
const (
	threadListItemHeadLimit     = 10
	threadListItemUserScanLimit = 200
)

type Page struct {
	Items           []ThreadItem
	NextCursor      string
	NumScannedFiles int
	ReachedScanCap  bool
}

type ListOptions struct {
	PageSize       int
	Cursor         string
	SortKey        SortKey
	SortDirection  SortDirection
	Archived       bool
	AllowedSources []string
	ModelProviders []string
	CWDFilters     []string
	Search         string
	// IncludeAttachedThreads keeps saved attached forks in the result. Ordinary
	// resume and history listings leave this false (Rust #56351).
	IncludeAttachedThreads bool
	// RequirePreview drops rollouts whose head carries no display preview,
	// mirroring Rust's PreviewFilter::RequirePreview (rollout/src/list.rs).
	// Forked rollout prefixes and attached threads stay visible without one.
	RequirePreview bool
	// IncludedThreadIDs restricts the listing to these threads (Rust #61446).
	// Nil means unrestricted; an empty slice matches nothing.
	IncludedThreadIDs []string
}

// threadItemFilters mirrors Rust's SummaryFilters (rollout/src/list.rs #61902):
// the source, provider, cwd, and attached checks run as soon as the first
// session metadata line is read, so an excluded rollout is never scanned for
// preview or user-message events, and copied fork metadata cannot override the
// canonical session metadata the filter saw.
type threadItemFilters struct {
	allowedSources         []string
	modelProviders         []string
	cwdMatcher             utils.PathMatcher
	includeAttachedThreads bool
	requirePreview         bool
}

func listFiltersFromOptions(options *ListOptions) threadItemFilters {
	if options == nil {
		return threadItemFilters{includeAttachedThreads: true}
	}
	return threadItemFilters{
		allowedSources: options.AllowedSources,
		modelProviders: options.ModelProviders,
		// Rust normalizes the cwd filters once per listing
		// (normalize_cwd_for_state_db) instead of canonicalizing every
		// record/filter pair.
		cwdMatcher:             utils.NewPathMatcher(options.CWDFilters),
		includeAttachedThreads: options.IncludeAttachedThreads,
		requirePreview:         options.RequirePreview,
	}
}

// sessionSourceIsNonRootAgent mirrors Rust's SessionSource::is_non_root_agent:
// internal and subagent threads are not user-resumable history, so a fork
// prefix on one of them does not make an empty preview displayable.
func sessionSourceIsNonRootAgent(source string) bool {
	normalized := strings.ToLower(strings.TrimSpace(source))
	normalized = strings.NewReplacer("_", "", "-", "", " ", "").Replace(normalized)
	return strings.HasPrefix(normalized, "subagent") || strings.HasPrefix(normalized, "internal")
}

func (f threadItemFilters) matches(item *ThreadItem) bool {
	if !f.includeAttachedThreads && item.AttachedThread {
		return false
	}
	if len(f.allowedSources) > 0 && !contains(f.allowedSources, item.Source) {
		return false
	}
	if len(f.modelProviders) > 0 && !contains(f.modelProviders, item.ModelProvider) {
		return false
	}
	if f.cwdMatcher.Len() > 0 && !f.cwdMatcher.Matches(item.CWD) {
		return false
	}
	return true
}

func ListThreads(codexHome string, options ListOptions) (*Page, error) {
	root := filepath.Join(codexHome, SessionsSubdir)
	if options.Archived {
		root = filepath.Join(codexHome, ArchivedSessionsSubdir)
	}
	paths, err := collectRolloutPaths(root)
	if err != nil {
		return nil, err
	}
	items := make([]ThreadItem, 0, len(paths))
	filters := listFiltersFromOptions(&options)
	for _, path := range paths {
		item, ok := buildThreadItem(path, options.Archived, filters)
		if !ok {
			continue
		}
		if !matchesOptions(&item, &options) {
			continue
		}
		items = append(items, item)
	}
	sortThreadItems(items, options.SortKey, options.SortDirection)
	start, err := parseCursor(options.Cursor)
	if err != nil {
		return nil, err
	}
	if start > len(items) {
		start = len(items)
	}
	pageSize := options.PageSize
	if pageSize <= 0 || pageSize > len(items)-start {
		pageSize = len(items) - start
	}
	end := start + pageSize
	nextCursor := ""
	if end < len(items) {
		nextCursor = strconv.Itoa(end)
	}
	return &Page{
		Items:           append([]ThreadItem(nil), items[start:end]...),
		NextCursor:      nextCursor,
		NumScannedFiles: len(paths),
	}, nil
}

func BuildThreadItem(path string, archived bool) (ThreadItem, bool) {
	return buildThreadItem(path, archived, threadItemFilters{includeAttachedThreads: true})
}

func buildThreadItem(path string, archived bool, filters threadItemFilters) (ThreadItem, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return ThreadItem{}, false
	}
	modified := info.ModTime().UTC()
	item := ThreadItem{
		Path:      path,
		UpdatedAt: modified,
		RecencyAt: modified,
		Archived:  archived,
	}
	reader, err := OpenRolloutLineReader(path)
	if err != nil {
		return ThreadItem{}, false
	}
	defer func() { _ = reader.Close() }()

	// Rust's rollout listing (codex-rs/rollout/src/list.rs::read_head_summary)
	// reads only the head of the file: the first ten records must be enough to
	// find the session metadata, and the scan is extended to at most 210
	// records only while the preview or first user message is still missing.
	// Reading every rollout in full is prohibitively slow for homes with
	// hundreds of megabytes of session history.
	headLimit := threadListItemHeadLimit
	sawSessionMeta := false
	scanned := 0
	for scanned < headLimit {
		raw, readErr := reader.ReadLine()
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return ThreadItem{}, false
		}
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 {
			continue
		}
		scanned++
		// Rust #62636: after the first session header only an event message can
		// change the summary. A Unicode escape can spell part of the event tag,
		// so either marker still needs a full decode.
		if sawSessionMeta &&
			!bytes.Contains(raw, rolloutListingEventMessageMarker) &&
			!bytes.Contains(raw, rolloutListingUnicodeEscapeMarker) {
			continue
		}
		var line Line
		if err := unmarshalLine(raw, &line); err != nil {
			continue
		}
		if line.Meta != nil {
			if sawSessionMeta {
				continue
			}
			// Rust filters on the first session metadata record only, so later
			// copied fork metadata cannot change whether the rollout is listed
			// (#61902).
			sawSessionMeta = true
			item.ThreadID = line.Meta.ID
			item.CWD = line.Meta.CWD
			item.Source = line.Meta.Source
			item.HistoryMode = line.Meta.HistoryMode
			item.ParentThreadID = line.Meta.ParentThreadID
			item.ForkedFromID = line.Meta.ForkedFromID
			item.AttachedThread = line.Meta.AttachedThread
			item.AgentNickname = line.Meta.AgentNickname
			item.AgentRole = line.Meta.AgentRole
			item.Model = line.Meta.Model
			item.ModelProvider = line.Meta.ModelProvider
			item.CLIVersion = line.Meta.CLIVersion
			item.hasForkHistory = strings.TrimSpace(line.Meta.ForkedFromID) != "" &&
				line.Meta.HistoryBase != nil && line.Meta.HistoryBase.EndOrdinalExclusive > 0 &&
				!sessionSourceIsNonRootAgent(item.Source)
			if created, err := time.Parse(time.RFC3339, line.Meta.Timestamp); err == nil {
				item.CreatedAt = created.UTC()
			}
			if !filters.matches(&item) {
				return ThreadItem{}, false
			}
			if session.IsGuardianReviewSource(item.Source) {
				// Rust #47302: a Guardian review thread's synthetic approval
				// prompt is not display metadata. The summary uses the compact
				// preview and stops scanning user messages.
				item.Preview = session.GuardianThreadPreview
				item.FirstUserMessage = ""
				break
			}
			if item.Preview != "" && item.FirstUserMessage != "" {
				break
			}
			headLimit = threadListItemHeadLimit + threadListItemUserScanLimit
			continue
		}
		if line.ResponseID != "" {
			item.LastResponseID = line.ResponseID
		}
		if preview, fromUser := userPreviewFromLine(&line); preview != "" {
			if item.Preview == "" {
				item.Preview = preview
			}
			if fromUser && item.FirstUserMessage == "" {
				item.FirstUserMessage = preview
			}
		}
		if sawSessionMeta && item.Preview != "" && item.FirstUserMessage != "" {
			break
		}
	}
	if !sawSessionMeta || scanned == 0 {
		return ThreadItem{}, false
	}
	if filters.requirePreview && item.Preview == "" && !item.hasForkHistory &&
		!(item.AttachedThread && strings.TrimSpace(item.ForkedFromID) != "") {
		return ThreadItem{}, false
	}
	if item.CreatedAt.IsZero() {
		if created, ok := ParseTimestampFromFilename(filepath.Base(path)); ok {
			item.CreatedAt = created
		} else {
			item.CreatedAt = item.UpdatedAt
		}
	}
	return item, true
}

func ThreadIDFromPath(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("rollout path is required")
	}
	// Mirrors Rust's rollout_file_name.rs: the stable thread id is the segment
	// before the first '_', so a reverted rollout filename still resolves to the
	// owning thread without reading the file (Rust #54060).
	if parsed, ok := ParseRolloutFileName(filepath.Base(path)); ok {
		return parsed.ThreadID, nil
	}
	lines, _, err := Load(path)
	if err != nil {
		return "", err
	}
	for _, line := range lines {
		if line.Meta == nil {
			continue
		}
		if threadID := strings.TrimSpace(line.Meta.ID); threadID != "" {
			return threadID, nil
		}
	}
	return "", fmt.Errorf("rollout thread id not found: %s", path)
}

const rolloutTimestampLayout = "2006-01-02T15-04-05"

// ThreadIDFromFilename extracts the thread id embedded in a standard rollout
// filename (rollout-<timestamp>-<threadID>.jsonl[.zst]) without opening the
// file. Standard rollouts always encode the thread id in the filename, so
// callers can locate a thread by scanning filenames instead of reading every
// rollout, which is prohibitively slow for homes with thousands of sessions.
func ThreadIDFromFilename(name string) (string, bool) {
	base := strings.TrimSuffix(filepath.Base(name), ".zst")
	base = strings.TrimSuffix(base, ".jsonl")
	if !strings.HasPrefix(base, "rollout-") {
		return "", false
	}
	rest := strings.TrimPrefix(base, "rollout-")
	if len(rest) <= len(rolloutTimestampLayout) {
		return "", false
	}
	if _, err := time.Parse(rolloutTimestampLayout, rest[:len(rolloutTimestampLayout)]); err != nil {
		return "", false
	}
	threadID := strings.TrimPrefix(rest[len(rolloutTimestampLayout):], "-")
	if strings.TrimSpace(threadID) == "" {
		return "", false
	}
	return threadID, true
}

func ParseTimestampFromFilename(name string) (time.Time, bool) {
	name = strings.TrimPrefix(name, "rollout-")
	if len(name) < len(rolloutTimestampLayout) {
		return time.Time{}, false
	}
	stamp := name[:len(rolloutTimestampLayout)]
	created, err := time.Parse(rolloutTimestampLayout, stamp)
	if err != nil {
		return time.Time{}, false
	}
	return created.UTC(), true
}

func Archive(path string, codexHome string) (string, error) {
	return moveRollout(path, filepath.Join(codexHome, ArchivedSessionsSubdir))
}

func Unarchive(path string, codexHome string) (string, error) {
	createdAt, ok := ParseTimestampFromFilename(filepath.Base(PlainRolloutPath(path)))
	if !ok {
		return "", fmt.Errorf("rollout path %q missing filename timestamp", path)
	}
	targetDir := filepath.Join(
		codexHome,
		SessionsSubdir,
		createdAt.Format("2006"),
		createdAt.Format("01"),
		createdAt.Format("02"),
	)
	target, err := moveRollout(path, targetDir)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	if err := os.Chtimes(target, now, now); err != nil {
		return "", err
	}
	return target, nil
}

func Delete(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("rollout path is required")
	}
	if err := os.Remove(path); errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("rollout not found: %s", path)
	} else if err != nil {
		return err
	}
	return nil
}

func FindThreadPath(codexHome string, threadID string, archived bool) (string, error) {
	threadID = strings.TrimSpace(threadID)
	root := filepath.Join(codexHome, SessionsSubdir)
	if archived {
		root = filepath.Join(codexHome, ArchivedSessionsSubdir)
	}
	paths, err := collectRolloutPaths(root)
	if err != nil {
		return "", err
	}
	// Mirrors Rust `visit_rollout_filenames` + `find_thread_path_by_id_from_filenames`
	// (codex-rs/rollout/src/list.rs): the canonical filename decides the candidate
	// set, so unrelated history is never opened (Rust #54060). The newest candidate
	// wins, with the rollout id as a deterministic tie-breaker for files that share
	// a timestamp.
	var fallback string
	var newest *RolloutFileName
	newestPath := ""
	for _, path := range paths {
		parsed, ok := ParseRolloutFileName(filepath.Base(path))
		if !ok {
			// Rust answers a filename-only query (`file_search::run`) here instead of
			// reading rollout metadata; keep the deterministic substring form.
			if fallback == "" && threadID != "" && strings.Contains(filepath.Base(path), threadID) {
				fallback = path
			}
			continue
		}
		if parsed.ThreadID != threadID {
			continue
		}
		if existing, ok := ExistingRolloutPath(PlainRolloutPath(path)); ok {
			// Rust's `RolloutFile::from_path` hides a compressed rollout whose plain
			// sibling exists.
			path = existing
		}
		if newest == nil || parsed.Timestamp.After(newest.Timestamp) ||
			(parsed.Timestamp.Equal(newest.Timestamp) && parsed.RolloutID > newest.RolloutID) {
			parsedCopy := parsed
			newest = &parsedCopy
			newestPath = path
		}
	}
	if newest != nil {
		return newestPath, nil
	}
	if fallback != "" {
		return fallback, nil
	}
	return "", fmt.Errorf("rollout thread not found: %s", threadID)
}

// FindThreadRolloutCopies returns every representation of one thread's
// rollout in recovery order: unarchived copies newest first, then archived
// copies newest first. A plain sibling hides its compressed partner, matching
// FindThreadPath. Rust #58959/#58960 use this ordering to retry an ancestor
// read against another copy when the preferred rollout is truncated; the
// caller still validates each copy's owner and exact history boundary.
func FindThreadRolloutCopies(codexHome string, threadID string) ([]string, error) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return nil, errors.New("rollout thread id is required")
	}
	var copies []string
	seen := map[string]struct{}{}
	for _, subdir := range []string{SessionsSubdir, ArchivedSessionsSubdir} {
		paths, err := collectRolloutPaths(filepath.Join(codexHome, subdir))
		if err != nil {
			return nil, err
		}
		type rolloutCopy struct {
			path   string
			parsed RolloutFileName
		}
		found := make([]rolloutCopy, 0, 1)
		for _, path := range paths {
			parsed, ok := ParseRolloutFileName(filepath.Base(path))
			if !ok || parsed.ThreadID != threadID {
				continue
			}
			if existing, ok := ExistingRolloutPath(PlainRolloutPath(path)); ok {
				path = existing
			}
			if _, ok := seen[path]; ok {
				continue
			}
			seen[path] = struct{}{}
			found = append(found, rolloutCopy{path: path, parsed: parsed})
		}
		sort.SliceStable(found, func(i, j int) bool {
			if !found[i].parsed.Timestamp.Equal(found[j].parsed.Timestamp) {
				return found[i].parsed.Timestamp.After(found[j].parsed.Timestamp)
			}
			return found[i].parsed.RolloutID > found[j].parsed.RolloutID
		})
		for _, copy := range found {
			copies = append(copies, copy.path)
		}
	}
	return copies, nil
}

// FindRolloutPathByRolloutID mirrors Rust `find_rollout_path_by_rollout_id`
// (codex-rs/rollout/src/list.rs, Rust #47653): locate one immutable rollout file
// by its rollout id across the unarchived and archived trees. Unlike
// FindThreadPath it never consults the state DB and never picks among several
// rollouts of one thread - the first canonical filename match wins, with a
// plain sibling preferred over its compressed copy.
func FindRolloutPathByRolloutID(codexHome string, rolloutID string) (string, bool, error) {
	rolloutID = strings.TrimSpace(rolloutID)
	if rolloutID == "" {
		return "", false, nil
	}
	for _, subdir := range []string{SessionsSubdir, ArchivedSessionsSubdir} {
		paths, err := collectRolloutPaths(filepath.Join(codexHome, subdir))
		if err != nil {
			return "", false, err
		}
		// Sort so a filesystem-order change cannot make the answer nondeterministic.
		sort.Strings(paths)
		for _, path := range paths {
			parsed, ok := ParseRolloutFileName(filepath.Base(path))
			if !ok || parsed.RolloutID != rolloutID {
				continue
			}
			if existing, ok := ExistingRolloutPath(PlainRolloutPath(path)); ok {
				path = existing
			}
			return path, true, nil
		}
	}
	return "", false, nil
}

// RolloutFileName is the parsed canonical basename of a rollout file. Ordinary
// rollouts encode one id that is both the thread id and the immutable rollout id;
// reverted rollouts append "_<rollout id>" after the stable thread id. Mirrors
// Rust codex-rollout's `RolloutFileName` (rollout_file_name.rs).
type RolloutFileName struct {
	Timestamp time.Time
	ThreadID  string
	RolloutID string
}

// ParseRolloutFileName parses `rollout-<timestamp>-<threadID>[_<rolloutID>].jsonl[.zst]`.
//
// It mirrors Rust `RolloutFileName::parse` (rollout_file_name.rs, Rust #54060):
// callers decide whether a file is a scan candidate from this value alone, so
// unrelated rollouts never cost a metadata read.
func ParseRolloutFileName(name string) (RolloutFileName, bool) {
	base := filepath.Base(strings.TrimSpace(name))
	base = strings.TrimSuffix(base, ".zst")
	if !strings.HasPrefix(base, "rollout-") || !strings.HasSuffix(base, ".jsonl") {
		return RolloutFileName{}, false
	}
	core := strings.TrimSuffix(strings.TrimPrefix(base, "rollout-"), ".jsonl")
	if len(core) <= len(rolloutTimestampLayout) || core[len(rolloutTimestampLayout)] != '-' {
		return RolloutFileName{}, false
	}
	stamp, err := time.Parse(rolloutTimestampLayout, core[:len(rolloutTimestampLayout)])
	if err != nil {
		return RolloutFileName{}, false
	}
	threadID := core[len(rolloutTimestampLayout)+1:]
	rolloutID := threadID
	if index := strings.Index(threadID, "_"); index >= 0 {
		threadID, rolloutID = threadID[:index], threadID[index+1:]
	}
	if strings.TrimSpace(threadID) == "" || strings.TrimSpace(rolloutID) == "" {
		return RolloutFileName{}, false
	}
	return RolloutFileName{
		Timestamp: stamp.UTC(),
		ThreadID:  threadID,
		RolloutID: rolloutID,
	}, true
}

// ThreadIDFromRolloutPath returns the stable thread ID encoded in a canonical
// rollout filename, including a reverted rollout's name (Rust #57483). It reads
// the name only and never opens the file.
func ThreadIDFromRolloutPath(path string) (string, bool) {
	parsed, ok := ParseRolloutFileName(path)
	if !ok {
		return "", false
	}
	threadID := strings.TrimSpace(parsed.ThreadID)
	if threadID == "" {
		return "", false
	}
	return threadID, true
}

// OwnedUnarchivedThreadRollouts mirrors Rust's `scan_unarchived_threads`
// combined with `owned_rollout_paths_from_index` (Rust #41908, #54060):
// archiving only needs the active rollouts that still have to be moved, so
// discovery is restricted to the `sessions` tree and to canonical filenames
// belonging to the requested threads. Session metadata still decides ownership
// among those candidates, and compressed originals plus reverted replacements
// are included.
func OwnedUnarchivedThreadRollouts(codexHome string, threadIDs []string) ([]string, error) {
	return ownedThreadRollouts(filepath.Join(codexHome, SessionsSubdir), threadIDs)
}

// OwnedArchivedThreadRollouts mirrors Rust's
// `RolloutReferenceIndex::scan_archived_threads` combined with
// `owned_rollout_paths_from_index` (Rust #54060): discovery is restricted to
// archived files whose canonical filenames belong to the requested threads, and
// session metadata still decides ownership among those candidates. Compressed
// originals and reverted replacements are included; unrelated archived history is
// never opened.
func OwnedArchivedThreadRollouts(codexHome string, threadIDs []string) ([]string, error) {
	return ownedThreadRollouts(filepath.Join(codexHome, ArchivedSessionsSubdir), threadIDs)
}

func ownedThreadRollouts(root string, threadIDs []string) ([]string, error) {
	wanted := make(map[string]struct{}, len(threadIDs))
	for _, threadID := range threadIDs {
		if trimmed := strings.TrimSpace(threadID); trimmed != "" {
			wanted[trimmed] = struct{}{}
		}
	}
	if len(wanted) == 0 {
		return nil, nil
	}
	paths, err := collectRolloutPaths(root)
	if err != nil {
		return nil, err
	}
	// Sort first so identical rollout ids resolve deterministically; the Rust index
	// keys rollouts by immutable rollout id and keeps the first entry.
	sort.Strings(paths)
	owned := []string{}
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		parsed, ok := ParseRolloutFileName(filepath.Base(path))
		if !ok {
			continue
		}
		if _, ok := wanted[parsed.ThreadID]; !ok {
			continue
		}
		if existing, ok := ExistingRolloutPath(PlainRolloutPath(path)); ok {
			path = existing
		}
		if _, ok := seen[parsed.RolloutID]; ok {
			continue
		}
		meta, err := FirstSessionMeta(path)
		if err != nil {
			continue
		}
		if _, ok := wanted[meta.ID]; !ok {
			continue
		}
		seen[parsed.RolloutID] = struct{}{}
		owned = append(owned, path)
	}
	sort.Strings(owned)
	return owned, nil
}

// ArchiveThreadRollouts mirrors Rust's `archive_thread_with_paths`
// (thread-store/src/local/archive_thread.rs, Rust #41908): every active rollout
// owned by the requested threads is moved into the archived sessions directory,
// the selected rollout's archived path is reported, and already-archived or
// duplicate entries are skipped. A failed move rolls the earlier moves back.
func ArchiveThreadRollouts(codexHome string, threadIDs []string, selectedActivePath string) (string, error) {
	owned, err := OwnedUnarchivedThreadRollouts(codexHome, threadIDs)
	if err != nil {
		return "", err
	}
	selected := filepath.Clean(strings.TrimSpace(selectedActivePath))
	if strings.TrimSpace(selectedActivePath) != "" && !contains(owned, selected) {
		owned = append(owned, selected)
	}
	archiveDir := filepath.Join(codexHome, ArchivedSessionsSubdir)
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		return "", err
	}
	archivedPath := ""
	moved := make([][2]string, 0, len(owned))
	seen := make(map[string]struct{}, len(owned))
	for _, path := range owned {
		source := filepath.Clean(path)
		if _, ok := seen[source]; ok {
			continue
		}
		seen[source] = struct{}{}
		if rolloutPathIsArchived(codexHome, source) {
			continue
		}
		if _, ok := ParseRolloutFileName(filepath.Base(source)); !ok {
			return "", fmt.Errorf("rollout path %q has an invalid filename", source)
		}
		destination := filepath.Join(archiveDir, filepath.Base(source))
		if source == selected {
			archivedPath = destination
		}
		target, err := moveRollout(source, archiveDir)
		if err != nil {
			for i := len(moved) - 1; i >= 0; i-- {
				_ = os.Rename(moved[i][1], moved[i][0])
			}
			return "", err
		}
		moved = append(moved, [2]string{source, target})
	}
	if archivedPath == "" {
		return "", fmt.Errorf("failed to archive selected rollout for thread %s", strings.Join(threadIDs, ","))
	}
	return archivedPath, nil
}

// RestoreThreadRollouts mirrors Rust's `unarchive_thread`
// (thread-store/src/local/unarchive_thread.rs, Rust #54060): every archived
// rollout owned by threadID is moved back to the dated sessions layout, and the
// requested rollout is the one whose restored path is reported. Moves are rolled
// back when one of them fails.
func RestoreThreadRollouts(codexHome string, threadID string, selectedArchivedPath string) (string, error) {
	owned, err := OwnedArchivedThreadRollouts(codexHome, []string{threadID})
	if err != nil {
		return "", err
	}
	if !contains(owned, selectedArchivedPath) {
		owned = append(owned, selectedArchivedPath)
	}
	restored := ""
	moved := make([][2]string, 0, len(owned))
	seen := make(map[string]struct{}, len(owned))
	for _, path := range owned {
		source := filepath.Clean(path)
		if _, ok := seen[source]; ok {
			continue
		}
		seen[source] = struct{}{}
		if !rolloutPathIsArchived(codexHome, source) {
			continue
		}
		target, err := Unarchive(source, codexHome)
		if err != nil {
			for i := len(moved) - 1; i >= 0; i-- {
				_ = os.Rename(moved[i][1], moved[i][0])
			}
			return "", err
		}
		moved = append(moved, [2]string{source, target})
		if filepath.Clean(selectedArchivedPath) == source {
			restored = target
		}
	}
	if restored == "" {
		return "", fmt.Errorf("failed to unarchive selected rollout for thread %s", threadID)
	}
	return restored, nil
}

// rolloutPathIsArchived mirrors Rust `rollout_path_is_archived`: a path is
// archived when any component is the archived sessions subdirectory.
func rolloutPathIsArchived(codexHome string, path string) bool {
	if strings.HasPrefix(path, filepath.Join(codexHome, ArchivedSessionsSubdir)) {
		return true
	}
	for _, component := range strings.Split(filepath.ToSlash(path), "/") {
		if component == ArchivedSessionsSubdir {
			return true
		}
	}
	return false
}

func moveRollout(path string, targetDir string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("rollout path is required")
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return "", err
	}
	target := filepath.Join(targetDir, filepath.Base(path))
	if filepath.Clean(path) == filepath.Clean(target) {
		return target, nil
	}
	if err := os.Rename(path, target); err != nil {
		return "", err
	}
	return target, nil
}

func matchesOptions(item *ThreadItem, options *ListOptions) bool {
	if options.IncludedThreadIDs != nil && !contains(options.IncludedThreadIDs, item.ThreadID) {
		return false
	}
	// Source, provider, cwd, and attached filters run against the first session
	// metadata record inside buildThreadItem (Rust #61902), so they are not
	// re-evaluated here against values a later copied record may have written.
	if options.Search != "" {
		needle := strings.ToLower(options.Search)
		return strings.Contains(strings.ToLower(item.Preview), needle) ||
			strings.Contains(strings.ToLower(item.FirstUserMessage), needle)
	}
	return true
}

func collectRolloutPaths(root string) ([]string, error) {
	return CollectRolloutPaths(root)
}

// CollectRolloutPaths recursively returns plain and zstd-compressed rollout
// files. Both the legacy flat layout and the date-nested layout are accepted.
func CollectRolloutPaths(root string) ([]string, error) {
	info, err := os.Stat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, nil
	}
	paths := []string{}
	err = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		name := strings.ToLower(entry.Name())
		if strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".jsonl.zst") {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return paths, nil
}

func sortThreadItems(items []ThreadItem, key SortKey, direction SortDirection) {
	if key == "" {
		key = SortCreatedAt
	}
	if direction == "" {
		direction = SortDesc
	}
	sort.SliceStable(items, func(i int, j int) bool {
		left := threadSortTime(&items[i], key)
		right := threadSortTime(&items[j], key)
		if left.Equal(right) {
			if direction == SortAsc {
				return items[i].ThreadID < items[j].ThreadID
			}
			return items[i].ThreadID > items[j].ThreadID
		}
		if direction == SortAsc {
			return left.Before(right)
		}
		return left.After(right)
	})
}

func threadSortTime(item *ThreadItem, key SortKey) time.Time {
	switch key {
	case SortUpdatedAt:
		return item.UpdatedAt
	case SortRecencyAt:
		return item.RecencyAt
	default:
		return item.CreatedAt
	}
}

func parseCursor(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	value, err := strconv.Atoi(cursor)
	if err != nil || value < 0 {
		return 0, fmt.Errorf("invalid cursor %q", cursor)
	}
	return value, nil
}

func userTextFromRaw(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var item Item
	if err := json.Unmarshal(raw, &item); err != nil {
		return ""
	}
	if item.Type != "user_message" && !(item.Type == "message" && item.Role == "user") {
		return ""
	}
	if strings.TrimSpace(item.Text) != "" {
		return item.Text
	}
	if text, ok := item.Data["text"].(string); ok {
		return text
	}
	for i := range item.Content {
		if strings.TrimSpace(item.Content[i].Text) != "" {
			return item.Content[i].Text
		}
	}
	return ""
}

// userPreviewFromLine mirrors the EventMsg arm of Rust's rollout head summary
// (codex-rs/rollout/src/list.rs::event_msg_preview): only event messages carry a
// display preview, and fromUser marks the previews that also fill
// first_user_message. Thread goals fill the preview only.
func userPreviewFromLine(line *Line) (preview string, fromUser bool) {
	if line == nil || line.Type != "event_msg" || len(line.Payload) == 0 {
		return "", false
	}
	var payload struct {
		Type            string            `json:"type"`
		Message         string            `json:"message"`
		Text            string            `json:"text"`
		Images          []json.RawMessage `json:"images"`
		FileIDs         []json.RawMessage `json:"file_ids"`
		LocalImages     []json.RawMessage `json:"local_images"`
		Audio           []json.RawMessage `json:"audio"`
		AudioReferences []json.RawMessage `json:"audio_references"`
		LocalAudio      []json.RawMessage `json:"local_audio"`
		Item            json.RawMessage   `json:"item"`
		Goal            struct {
			Objective string `json:"objective"`
		} `json:"goal"`
	}
	if err := json.Unmarshal(line.Payload, &payload); err != nil {
		return "", false
	}
	switch normalizeRolloutEventType(payload.Type) {
	case "user_message":
		hasImages := len(payload.Images) > 0 || len(payload.FileIDs) > 0 || len(payload.LocalImages) > 0
		hasAudio := len(payload.Audio) > 0 || len(payload.AudioReferences) > 0 || len(payload.LocalAudio) > 0
		return userMessagePreview(firstNonEmpty(payload.Message, payload.Text), hasImages, hasAudio), true
	case "item_completed":
		if preview, fromUser, ok := itemCompletedPreview(payload.Item); ok {
			return preview, fromUser
		}
		return "", false
	case "thread_goal_updated":
		return strings.TrimSpace(payload.Goal.Objective), false
	default:
		return "", false
	}
}

const (
	userMessageImagePreview = "[Image]"
	userMessageAudioPreview = "[Audio]"
)

// itemCompletedUserPreview decodes the paginated ItemCompleted(UserMessage)
// event that newer rollouts use in place of the legacy user_message event.
func itemCompletedPreview(raw json.RawMessage) (preview string, fromUser bool, ok bool) {
	if len(raw) == 0 {
		return "", false, false
	}
	var probe struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return "", false, false
	}
	switch normalizeRolloutEventType(probe.Type) {
	case "user_message":
		preview, ok := itemCompletedUserPreview(raw)
		return preview, true, ok
	case "function_call_output", "functioncalloutput":
		var item struct {
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Namespace string          `json:"namespace"`
			Kind      json.RawMessage `json:"kind"`
			Output    json.RawMessage `json:"output"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return "", false, false
		}
		if len(item.Output) == 0 || string(item.Output) == "null" {
			return "", false, false
		}
		var value any
		if err := json.Unmarshal(item.Output, &value); err != nil {
			return "", false, false
		}
		text, isText := value.(string)
		kind := ""
		if len(item.Kind) > 0 && string(item.Kind) != "null" {
			if json.Unmarshal(item.Kind, &kind) != nil {
				return "", false, false
			}
		}
		if !isText {
			if kind != "" {
				return "", false, false
			}
			parts := []string{}
			for _, block := range promptdeliveryContentBlocks(value) {
				blockType, _ := block["type"].(string)
				if blockType != "" && blockType != "input_text" && blockType != "text" {
					continue
				}
				blockText, _ := block["text"].(string)
				if strings.TrimSpace(blockText) != "" {
					parts = append(parts, blockText)
				}
			}
			text = strings.Join(parts, "\n")
		}
		preview, ok := DeliveredPromptPreview(kind, item.Namespace, item.Name, text)
		return preview, false, ok
	default:
		return "", false, false
	}
}

func promptdeliveryContentBlocks(value any) []map[string]any {
	switch typed := value.(type) {
	case []any:
		out := make([]map[string]any, 0, len(typed))
		for _, entry := range typed {
			if block, ok := entry.(map[string]any); ok {
				out = append(out, block)
			}
		}
		return out
	case []map[string]any:
		return typed
	case map[string]any:
		return []map[string]any{typed}
	default:
		return nil
	}
}

func itemCompletedUserPreview(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var item struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Message string `json:"message"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return "", false
	}
	if normalizeRolloutEventType(item.Type) != "user_message" {
		return "", false
	}
	// Rust's UserMessageItem::message concatenates the text inputs without a
	// separator (codex-rs/protocol/src/items.rs).
	var text strings.Builder
	hasImages := false
	hasAudio := false
	for _, part := range item.Content {
		switch normalizeRolloutEventType(part.Type) {
		case "text", "input_text":
			text.WriteString(part.Text)
		case "image", "input_image", "local_image":
			hasImages = true
		case "audio", "input_audio", "local_audio":
			hasAudio = true
		}
	}
	if text.Len() == 0 {
		// Flat fields cover simplified items written by older clients.
		text.WriteString(firstNonEmpty(item.Message, item.Text))
	}
	return userMessagePreview(text.String(), hasImages, hasAudio), true
}

// userMessagePreview mirrors Rust's protocol::user_message_preview: the
// model-context prefix is stripped, and attachment-only messages fall back to a
// media label so they stay visible in the picker.
func userMessagePreview(message string, hasImages, hasAudio bool) string {
	if preview := stripUserMessagePreviewPrefix(message); preview != "" {
		return preview
	}
	if hasImages {
		return userMessageImagePreview
	}
	if hasAudio {
		return userMessageAudioPreview
	}
	return ""
}

// stripUserMessagePreviewPrefix mirrors protocol::strip_user_message_prefix
// (codex-rs/protocol/src/protocol.rs): IDE context before the request heading is
// not part of the display preview.
func stripUserMessagePreviewPrefix(value string) string {
	const begin = "## My request for Codex:"
	if index := strings.Index(value, begin); index >= 0 {
		return strings.TrimSpace(value[index+len(begin):])
	}
	return strings.TrimSpace(value)
}

func lineItemTime(line Line) time.Time {
	if line.Timestamp == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339Nano, line.Timestamp)
	if err != nil {
		return time.Time{}
	}
	return parsed.UTC()
}

func messageInputItem(item *Item) map[string]any {
	role := firstNonEmpty(item.Role, roleForItemType(item.Type), "user")
	content := contentBlocksFromItem(item, role)
	if len(content) == 0 {
		return nil
	}
	return map[string]any{
		"type":    "message",
		"role":    role,
		"content": content,
	}
}

func toolCallInputItem(item *Item) map[string]any {
	callID := firstNonEmpty(item.CallID, stringValue(item.Data, "call_id"), item.ID)
	switch item.Type {
	case "custom_tool_call":
		return map[string]any{
			"id":      item.ID,
			"type":    "custom_tool_call",
			"call_id": callID,
			"name":    firstNonEmpty(item.Name, stringValue(item.Data, "name")),
			"input":   firstNonEmpty(item.Text, stringValue(item.Data, "input")),
		}
	case "tool_search_call":
		out := map[string]any{
			"id":        item.ID,
			"type":      "tool_search_call",
			"call_id":   callID,
			"execution": firstNonEmpty(stringValue(item.Data, "execution"), "client"),
		}
		if search := mapValue(item.Data, "arguments"); search != nil {
			out["arguments"] = search
		} else if search := mapValue(item.Data, "search"); search != nil {
			out["arguments"] = search
		}
		return out
	default:
		return map[string]any{
			"id":        item.ID,
			"type":      "function_call",
			"call_id":   callID,
			"name":      firstNonEmpty(item.Name, stringValue(item.Data, "name")),
			"arguments": firstNonEmpty(item.Text, stringValue(item.Data, "arguments")),
		}
	}
}

func toolOutputInputItem(item *Item) map[string]any {
	callID := firstNonEmpty(item.CallID, stringValue(item.Data, "call_id"), stringValue(item.Data, "callId"))
	outputType := item.Type
	if outputType == "tool_output" {
		outputType = "function_call_output"
	}
	// Legacy paused-output records without a name paired through their id.
	// Standalone named outputs carry no call_id and must remain unpaired.
	if callID == "" && strings.TrimSpace(item.Name) == "" {
		callID = item.ID
	}
	out := map[string]any{
		"type": outputType,
	}
	if callID != "" {
		out["call_id"] = callID
	}
	if outputType == "tool_search_output" {
		out["status"] = firstNonEmpty(stringValue(item.Data, "status"), "completed")
		out["execution"] = firstNonEmpty(stringValue(item.Data, "execution"), "client")
		if tools, ok := item.Data["tools"]; ok {
			out["tools"] = tools
		}
		return out
	}
	if name := firstNonEmpty(item.Name, stringValue(item.Data, "name")); name != "" {
		out["name"] = name
	}
	if namespace := firstNonEmpty(stringValue(item.Data, "namespace")); namespace != "" {
		out["namespace"] = namespace
	}
	output := any(item.Text)
	if value, ok := item.Data["output"]; ok && value != nil {
		output = value
	}
	if value, ok := item.Data["content_items"]; ok && value != nil {
		output = value
	}
	out["output"] = output
	return out
}

func contentBlocksFromItem(item *Item, role string) []map[string]any {
	if len(item.Content) > 0 {
		blocks := make([]map[string]any, 0, len(item.Content))
		for i := range item.Content {
			block := map[string]any{"type": firstNonEmpty(item.Content[i].Type, defaultContentType(role))}
			if item.Content[i].Text != "" {
				block["text"] = item.Content[i].Text
			}
			if item.Content[i].ImageURL != "" {
				block["image_url"] = item.Content[i].ImageURL
			}
			if item.Content[i].Detail != nil {
				block["detail"] = *item.Content[i].Detail
			}
			blocks = append(blocks, block)
		}
		return blocks
	}
	text := firstNonEmpty(item.Text, stringValue(item.Data, "text"))
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return []map[string]any{{"type": defaultContentType(role), "text": text}}
}

func roleForItemType(itemType string) string {
	switch itemType {
	case "agent_message", "assistant_message":
		return "assistant"
	case "user_message", "message":
		return "user"
	default:
		return ""
	}
}

func defaultContentType(role string) string {
	if role == "assistant" {
		return "output_text"
	}
	return "input_text"
}

func stringValue(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	value, _ := values[key].(string)
	return value
}

func mapValue(values map[string]any, key string) map[string]any {
	if values == nil {
		return nil
	}
	value, _ := values[key].(map[string]any)
	return value
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func cloneAnyMap(values map[string]any) map[string]any {
	if values == nil {
		return nil
	}
	cloned := make(map[string]any, len(values))
	for key, value := range values {
		cloned[key] = value
	}
	return cloned
}

func ensureExtraMap(values map[string]any) map[string]any {
	if values == nil {
		return map[string]any{}
	}
	return values
}

// runtimeWorkspaceRootsFromAny normalizes the runtime workspace root selection
// from record metadata, which may hold either a []string or the []any produced
// by a JSON round trip. A nil result means the field was absent.
func runtimeWorkspaceRootsFromAny(value any) *[]string {
	switch typed := value.(type) {
	case []string:
		roots := append([]string{}, typed...)
		return &roots
	case []any:
		roots := make([]string, 0, len(typed))
		for _, item := range typed {
			text, ok := item.(string)
			if !ok {
				continue
			}
			roots = append(roots, text)
		}
		return &roots
	default:
		return nil
	}
}

func cloneStringMap(values map[string]string) map[string]string {
	if values == nil {
		return nil
	}
	cloned := make(map[string]string, len(values))
	for key, value := range values {
		cloned[key] = value
	}
	return cloned
}

func cloneRawMessages(values []json.RawMessage) []json.RawMessage {
	if len(values) == 0 {
		return nil
	}
	cloned := make([]json.RawMessage, 0, len(values))
	for _, value := range values {
		if len(value) == 0 {
			continue
		}
		cloned = append(cloned, append(json.RawMessage(nil), value...))
	}
	if len(cloned) == 0 {
		return nil
	}
	return cloned
}

func contains(values []string, needle string) bool {
	for _, value := range values {
		if value == needle {
			return true
		}
	}
	return false
}

// LatestCompactionMcpResourceOrigins returns the raw mcp_resource_origins
// checkpoint from the newest compacted line carrying one (Rust #39192/#70172).
func LatestCompactionMcpResourceOrigins(lines []Line) json.RawMessage {
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i].Type != "compacted" {
			continue
		}
		event := compactedEventFromPayload(lines[i].Payload)
		if event == nil {
			continue
		}
		trimmed := strings.TrimSpace(string(event.McpResourceOrigins))
		if trimmed == "" || trimmed == "null" {
			continue
		}
		return append(json.RawMessage(nil), event.McpResourceOrigins...)
	}
	return nil
}
