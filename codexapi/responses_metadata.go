package codexapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

const (
	InstallationIDKey = "installation_id"
	// OriginatorKey carries the client originator inside Responses
	// client_metadata on both HTTP and WebSocket requests (Rust #68053).
	OriginatorKey          = "originator"
	SessionIDKey           = "session_id"
	ThreadIDKey            = "thread_id"
	TurnIDKey              = "turn_id"
	WindowIDKey            = "window_id"
	ContextWindowIDKey     = "context_window_id"
	RequestKindKey         = "request_kind"
	CompactionKey          = "compaction"
	CodeModeToolNamesKey   = "code_mode_tool_names"
	ToolNamespacesInfoKey  = "tool_namespaces_info"
	TurnStartedAtUnixMSKey = "turn_started_at_unix_ms"
	// AnalyticsEnabledKey reports the selected session analytics client's
	// collection state (Rust #44628).
	AnalyticsEnabledKey = "analytics_enabled"
	// HistoryIngestRequestedKey mirrors Rust's HISTORY_INGEST_REQUESTED_KEY:
	// the session's token-budget history-notes extension asks the backend to
	// ingest the request.
	HistoryIngestRequestedKey     = "history_ingest_requested"
	HistoryInitializationKey      = "history_initialization"
	WindowNumberKey               = "window_number"
	ForkedFromThreadIDKey         = "forked_from_thread_id"
	ForkedFromOrdinalExclusiveKey = "forked_from_ordinal_exclusive"
	ParentThreadIDKey             = "parent_thread_id"
	ParentTurnIDKey               = "parent_turn_id"
	RootTurnIDKey                 = "root_turn_id"
	AgentNameKey                  = "agent_name"
	SubagentKindKey               = "subagent_kind"
	ThreadSourceKey               = "thread_source"
	SandboxKey                    = "sandbox"
	SandboxModeKey                = "sandbox_mode"
	AutoReviewEnabledKey          = "auto_review_enabled"
	NodeReplAutoReviewRequiredKey = "node_repl_auto_review_required"
	NodeReplDisabledKey           = "node_repl_disabled"
	WorkspacesKey                 = "workspaces"
	// ModelKey and ReasoningEffortKey carry the captured step settings that
	// issued the request (Rust `ExecutionMetadata::apply_to`). They are not
	// reserved keys, so a client may configure them, but the captured value wins
	// like Rust's insert into the turn-metadata extra map.
	ModelKey           = "model"
	ReasoningEffortKey = "reasoning_effort"
	// UserInputRequestedDuringTurnKey marks that the model asked the user for
	// input during the turn. Rust only serializes it into the MCP turn-metadata
	// document (TurnMetadataState::current_meta_value_for_mcp_request).
	UserInputRequestedDuringTurnKey = "user_input_requested_during_turn"
	// GuardianCreditsRequestedKey is a reserved product-owned key (Rust
	// RESERVED_METADATA_KEYS): clients may not configure it.
	GuardianCreditsRequestedKey = "guardian_credits_requested"
	InstallationIDHeader        = "x-codex-installation-id"
	WindowIDHeader              = "x-codex-window-id"
	TurnMetadataHeader          = "x-codex-turn-metadata"
	ParentThreadIDHeader        = "x-codex-parent-thread-id"
	OpenAISubagentHeader        = "x-openai-subagent"
	RequestKindTurn             = "turn"
	RequestKindPrewarm          = "prewarm"
	RequestKindCompaction       = "compaction"
	RequestKindMemory           = "memory"
)

var reservedMetadataKeys = map[string]bool{
	GuardianCreditsRequestedKey:   true,
	InstallationIDKey:             true,
	InstallationIDHeader:          true,
	SessionIDKey:                  true,
	ThreadIDKey:                   true,
	TurnIDKey:                     true,
	WindowIDKey:                   true,
	WindowNumberKey:               true,
	WindowIDHeader:                true,
	ContextWindowIDKey:            true,
	TurnMetadataHeader:            true,
	ParentThreadIDHeader:          true,
	OpenAISubagentHeader:          true,
	RequestKindKey:                true,
	CompactionKey:                 true,
	CodeModeToolNamesKey:          true,
	ToolNamespacesInfoKey:         true,
	TurnStartedAtUnixMSKey:        true,
	HistoryIngestRequestedKey:     true,
	HistoryInitializationKey:      true,
	AnalyticsEnabledKey:           true,
	ForkedFromThreadIDKey:         true,
	ForkedFromOrdinalExclusiveKey: true,
	ParentThreadIDKey:             true,
	ParentTurnIDKey:               true,
	RootTurnIDKey:                 true,
	AgentNameKey:                  true,
	SubagentKindKey:               true,
	ThreadSourceKey:               true,
	SandboxKey:                    true,
	SandboxModeKey:                true,
	AutoReviewEnabledKey:          true,
	NodeReplAutoReviewRequiredKey: true,
	NodeReplDisabledKey:           true,
	WorkspacesKey:                 true,
}

const (
	maxExtraMetadataEntries    = 16
	maxExtraMetadataKeyBytes   = 64
	maxExtraMetadataValueBytes = 128
)

type ResponsesRequestKind struct {
	Kind       string                       `json:"kind"`
	Compaction *ResponsesCompactionMetadata `json:"compaction,omitempty"`
}

type ResponsesCompactionMetadata struct {
	Trigger        string `json:"trigger"`
	Reason         string `json:"reason"`
	Implementation string `json:"implementation"`
	Phase          string `json:"phase"`
	Strategy       string `json:"strategy"`
}

func NewResponsesCompactionMetadata(trigger string, reason string, implementation string, phase string) *ResponsesCompactionMetadata {
	return &ResponsesCompactionMetadata{Trigger: trigger, Reason: reason, Implementation: implementation, Phase: phase, Strategy: "memento"}
}

type ResponsesWorkspace struct {
	AssociatedRemoteURLs map[string]string `json:"associated_remote_urls,omitempty"`
	LatestGitCommitHash  string            `json:"latest_git_commit_hash,omitempty"`
	HasChanges           *bool             `json:"has_changes,omitempty"`
}

type ResponsesMetadata struct {
	InstallationID     string
	SessionID          string
	ThreadID           string
	TurnID             string
	WindowID           string
	ContextWindowID    string
	RequestKind        *ResponsesRequestKind
	ForkedFromThreadID string
	// ForkedFromOrdinalExclusive is the logical fork cutoff captured before
	// later appends or reverts (Rust #40987).
	ForkedFromOrdinalExclusive *uint64
	ParentThreadID             string
	ParentTurnID               string
	SubagentHeader             string
	SubagentKind               string
	ThreadSource               string
	Sandbox                    string
	SandboxMode                string
	Workspaces                 map[string]ResponsesWorkspace
	TurnStartedAtUnixMS        *int64
	Extra                      map[string]string
}

func NewResponsesMetadata(installationID string, sessionID string, threadID string, windowID string) *ResponsesMetadata {
	return &ResponsesMetadata{
		InstallationID: installationID,
		SessionID:      sessionID,
		ThreadID:       threadID,
		WindowID:       windowID,
		Workspaces:     map[string]ResponsesWorkspace{},
		Extra:          map[string]string{},
	}
}

// MaxTurnMetadataBytes is the Responses API's limit for one client_metadata
// value. Turn metadata is ASCII JSON, so byte and character lengths are equal
// (Rust #61488).
const MaxTurnMetadataBytes = 8096

// asciiJSONString encodes value as ASCII-only JSON so it is safe as an HTTP
// header value; non-ASCII runes are escaped to \uXXXX (Rust
// to_ascii_json_string).
func asciiJSONString(value any) (string, bool) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", false
	}
	encoded := strings.TrimSuffix(buffer.String(), "\n")
	var out strings.Builder
	out.Grow(len(encoded))
	for _, character := range encoded {
		if character >= 0x20 && character < 0x7f {
			out.WriteRune(character)
			continue
		}
		if character > 0xffff {
			// Encode astral runes as a UTF-16 surrogate pair.
			value := character - 0x10000
			fmt.Fprintf(&out, "\\u%04x\\u%04x", 0xd800+(value>>10), 0xdc00+(value&0x3ff))
			continue
		}
		fmt.Fprintf(&out, "\\u%04x", character)
	}
	return out.String(), true
}

// boundedTurnMetadataJSON serializes turn metadata under the Responses API
// limit. When the document is too large it keeps every non-remote field and
// fits complete remote URLs into the remaining budget, preferring `origin` and
// then shorter entries. Remotes are omitted rather than truncated, so a
// repository identity is never rewritten (Rust #61488).
func boundedTurnMetadataJSON(payload map[string]any) (string, bool) {
	encoded, _, ok := BoundTurnMetadataJSON(payload)
	return encoded, ok
}

// BoundTurnMetadataJSON serializes turn metadata under the Responses API limit
// and also reports the workspaces that were actually sent when remote URLs had
// to be trimmed. Rust #65158 compares that fitted form with an earlier snapshot
// before replacing one with the other, so callers need to know what was dropped.
// The fitted map is nil when the payload went out unchanged.
func BoundTurnMetadataJSON(payload map[string]any) (string, map[string]ClientWorkspaceMetadata, bool) {
	if payload == nil {
		return "", nil, false
	}
	full, ok := asciiJSONString(payload)
	if !ok {
		return "", nil, false
	}
	if len(full) <= MaxTurnMetadataBytes {
		return full, nil, true
	}
	switch workspaces := payload[WorkspacesKey].(type) {
	case map[string]ResponsesWorkspace:
		encoded, ok := boundResponsesWorkspaceRemotes(payload, workspaces, full)
		return encoded, nil, ok
	case map[string]ClientWorkspaceMetadata:
		encoded, fitted, ok := boundClientWorkspaceRemotes(payload, workspaces, full)
		return encoded, fitted, ok
	default:
		return full, nil, true
	}
}

func boundResponsesWorkspaceRemotes(payload map[string]any, workspaces map[string]ResponsesWorkspace, full string) (string, bool) {
	plain := make(map[string]ResponsesWorkspace, len(workspaces))
	for path, workspace := range workspaces {
		workspace.AssociatedRemoteURLs = nil
		plain[path] = workspace
	}
	projected, ok := asciiJSONString(payloadWithWorkspaces(payload, plain))
	if !ok {
		return "", false
	}
	if len(projected) > MaxTurnMetadataBytes {
		return full, true
	}
	selected := selectBoundedRemoteURLs(MaxTurnMetadataBytes-len(projected), sortedResponsesWorkspacePaths(plain),
		func(path string) map[string]string { return workspaces[path].AssociatedRemoteURLs },
		func(path string, remotes map[string]string) (string, bool) {
			workspace, ok := plain[path]
			if !ok {
				return "", false
			}
			workspace.AssociatedRemoteURLs = remotes
			return asciiJSONString(workspace)
		})
	for path, remotes := range selected {
		workspace := plain[path]
		workspace.AssociatedRemoteURLs = remotes
		plain[path] = workspace
	}
	return asciiJSONString(payloadWithWorkspaces(payload, plain))
}

func boundClientWorkspaceRemotes(payload map[string]any, workspaces map[string]ClientWorkspaceMetadata, full string) (string, map[string]ClientWorkspaceMetadata, bool) {
	plain := make(map[string]ClientWorkspaceMetadata, len(workspaces))
	for path, workspace := range workspaces {
		workspace.AssociatedRemoteURLs = nil
		plain[path] = workspace
	}
	projected, ok := asciiJSONString(payloadWithWorkspaces(payload, plain))
	if !ok {
		return "", nil, false
	}
	if len(projected) > MaxTurnMetadataBytes {
		return full, nil, true
	}
	selected := selectBoundedRemoteURLs(MaxTurnMetadataBytes-len(projected), sortedClientWorkspacePaths(plain),
		func(path string) map[string]string { return workspaces[path].AssociatedRemoteURLs },
		func(path string, remotes map[string]string) (string, bool) {
			workspace, ok := plain[path]
			if !ok {
				return "", false
			}
			workspace.AssociatedRemoteURLs = remotes
			return asciiJSONString(workspace)
		})
	for path, remotes := range selected {
		workspace := plain[path]
		workspace.AssociatedRemoteURLs = remotes
		plain[path] = workspace
	}
	encoded, ok := asciiJSONString(payloadWithWorkspaces(payload, plain))
	if !ok || encoded == full {
		return encoded, nil, ok
	}
	return encoded, plain, true
}

// RefreshTurnMetadataWorkspaces replaces a request document's workspace
// snapshot with a later one, mirroring Rust #65158's frame refresh. The earlier
// snapshot stays when the refreshed document only fits by dropping a remote URL
// the earlier one sent, or when the earlier document fit and the refreshed one
// does not; every other frame field keeps its refreshed value. It returns nil
// when the document needs no refresh.
func RefreshTurnMetadataWorkspaces(current map[string]string, workspaces map[string]ClientWorkspaceMetadata) map[string]string {
	if len(current) == 0 || len(workspaces) == 0 {
		return nil
	}
	raw := strings.TrimSpace(current[ClientCodexTurnMetadataHeader])
	if raw == "" {
		return nil
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(raw), &document); err != nil || len(document) == 0 {
		return nil
	}
	previous := documentWorkspaces(document)
	if sameWorkspaces(previous, workspaces) {
		return nil
	}
	encoded, fitted, ok := BoundTurnMetadataJSON(turnMetadataWithWorkspaces(document, workspaces))
	if !ok {
		return nil
	}
	if fitted == nil && len(encoded) <= MaxTurnMetadataBytes {
		return replaceTurnMetadataDocument(current, encoded)
	}
	// Only on overflow: compare what both snapshots can send with the same frame
	// fields, so a URL that never fit cannot block a late Git update.
	original, originalFitted, ok := BoundTurnMetadataJSON(turnMetadataWithWorkspaces(document, previous))
	if !ok {
		return nil
	}
	if len(original) <= MaxTurnMetadataBytes && len(encoded) > MaxTurnMetadataBytes {
		return replaceTurnMetadataDocument(current, original)
	}
	if droppedSentRemoteURL(fitted, originalFitted, previous) {
		return replaceTurnMetadataDocument(current, original)
	}
	return replaceTurnMetadataDocument(current, encoded)
}

// documentWorkspaces decodes the workspace snapshot an outgoing document
// carries, so a refresh can tell whether the later snapshot changed anything.
func documentWorkspaces(document map[string]any) map[string]ClientWorkspaceMetadata {
	raw, err := json.Marshal(document[WorkspacesKey])
	if err != nil {
		return nil
	}
	var workspaces map[string]ClientWorkspaceMetadata
	if err := json.Unmarshal(raw, &workspaces); err != nil {
		return nil
	}
	return workspaces
}

func sameWorkspaces(left map[string]ClientWorkspaceMetadata, right map[string]ClientWorkspaceMetadata) bool {
	if len(left) != len(right) {
		return false
	}
	for path, workspace := range left {
		other, ok := right[path]
		if !ok || workspace.LatestGitCommitHash != other.LatestGitCommitHash || len(workspace.AssociatedRemoteURLs) != len(other.AssociatedRemoteURLs) {
			return false
		}
		for name, url := range workspace.AssociatedRemoteURLs {
			if other.AssociatedRemoteURLs[name] != url {
				return false
			}
		}
		switch {
		case workspace.HasChanges == nil && other.HasChanges == nil:
		case workspace.HasChanges == nil || other.HasChanges == nil:
			return false
		case *workspace.HasChanges != *other.HasChanges:
			return false
		}
	}
	return true
}

func turnMetadataWithWorkspaces(document map[string]any, workspaces map[string]ClientWorkspaceMetadata) map[string]any {
	refreshed := make(map[string]any, len(document)+1)
	for key, value := range document {
		refreshed[key] = value
	}
	if len(workspaces) == 0 {
		delete(refreshed, WorkspacesKey)
		return refreshed
	}
	refreshed[WorkspacesKey] = workspaces
	return refreshed
}

// droppedSentRemoteURL reports whether fitting the refreshed snapshot dropped a
// remote URL the earlier frame already sent. The earlier snapshot is compared in
// its own fitted form, so a URL that never fit does not block the update.
func droppedSentRemoteURL(fitted map[string]ClientWorkspaceMetadata, originalFitted map[string]ClientWorkspaceMetadata, previous map[string]ClientWorkspaceMetadata) bool {
	if fitted == nil {
		return false
	}
	baseline := originalFitted
	if baseline == nil {
		baseline = previous
	}
	for path, workspace := range baseline {
		kept := fitted[path]
		for name, url := range workspace.AssociatedRemoteURLs {
			if kept.AssociatedRemoteURLs[name] != url {
				return true
			}
		}
	}
	return false
}

func replaceTurnMetadataDocument(current map[string]string, encoded string) map[string]string {
	out := make(map[string]string, len(current))
	for key, value := range current {
		out[key] = value
	}
	out[ClientCodexTurnMetadataHeader] = encoded
	return out
}

func payloadWithWorkspaces(payload map[string]any, workspaces any) map[string]any {
	cloned := make(map[string]any, len(payload))
	for key, value := range payload {
		cloned[key] = value
	}
	cloned[WorkspacesKey] = workspaces
	return cloned
}

type remoteURLCandidate struct {
	path             string
	name             string
	url              string
	entryLen         int
	firstMapOverhead int
}

// selectBoundedRemoteURLs picks the remote entries that fit in budget. The
// ordering matches Rust: `origin` first, then shorter entries, then path/name.
func selectBoundedRemoteURLs(budget int, paths []string, remotesOf func(string) map[string]string, marshalWorkspace func(string, map[string]string) (string, bool)) map[string]map[string]string {
	candidates := make([]remoteURLCandidate, 0)
	for _, path := range paths {
		remotes := remotesOf(path)
		if len(remotes) == 0 {
			continue
		}
		withoutRemotes, ok := marshalWorkspace(path, nil)
		if !ok {
			continue
		}
		// Go serializes the workspaces map's keys in order, so
		// `associated_remote_urls` is always the first field of an object with
		// remote URLs. The first entry therefore pays for the field separator
		// only when another workspace field already exists.
		firstMapOverhead := len(`"associated_remote_urls":{}`)
		if withoutRemotes != "{}" {
			firstMapOverhead++
		}
		names := make([]string, 0, len(remotes))
		for name := range remotes {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			entry, ok := asciiJSONString([2]string{name, remotes[name]})
			if !ok {
				continue
			}
			candidates = append(candidates, remoteURLCandidate{
				path:             path,
				name:             name,
				url:              remotes[name],
				entryLen:         len(entry) - 2,
				firstMapOverhead: firstMapOverhead,
			})
		}
	}
	sort.SliceStable(candidates, func(left, right int) bool {
		a, b := candidates[left], candidates[right]
		if (a.name != "origin") != (b.name != "origin") {
			return a.name == "origin"
		}
		if a.entryLen != b.entryLen {
			return a.entryLen < b.entryLen
		}
		if a.path != b.path {
			return a.path < b.path
		}
		return a.name < b.name
	})
	selected := map[string]map[string]string{}
	for _, candidate := range candidates {
		overhead := candidate.firstMapOverhead
		if existing, ok := selected[candidate.path]; ok && len(existing) > 0 {
			overhead = 1
		}
		if candidate.entryLen+overhead > budget {
			continue
		}
		budget -= candidate.entryLen + overhead
		if selected[candidate.path] == nil {
			selected[candidate.path] = map[string]string{}
		}
		selected[candidate.path][candidate.name] = candidate.url
	}
	return selected
}

func sortedResponsesWorkspacePaths(workspaces map[string]ResponsesWorkspace) []string {
	paths := make([]string, 0, len(workspaces))
	for path := range workspaces {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

func sortedClientWorkspacePaths(workspaces map[string]ClientWorkspaceMetadata) []string {
	paths := make([]string, 0, len(workspaces))
	for path := range workspaces {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}
func (m *ResponsesMetadata) HasTurnMetadata() bool {
	return m != nil && m.RequestKind != nil
}

func (m *ResponsesMetadata) TurnMetadataValue() map[string]any {
	if m == nil {
		return nil
	}
	payload := map[string]any{}
	hasTurnIdentity := m.RequestKind == nil || m.RequestKind.Kind != RequestKindMemory
	hasRequestIdentity := m.RequestKind != nil && m.RequestKind.Kind != RequestKindMemory
	if hasRequestIdentity {
		putStringAny(payload, InstallationIDKey, m.InstallationID)
		putStringAny(payload, WindowIDKey, m.WindowID)
		putStringAny(payload, ContextWindowIDKey, m.ContextWindowID)
	}
	if hasTurnIdentity {
		putStringAny(payload, SessionIDKey, m.SessionID)
		putStringAny(payload, ThreadIDKey, m.ThreadID)
		putStringAny(payload, TurnIDKey, m.TurnID)
	}
	if m.RequestKind != nil {
		putStringAny(payload, RequestKindKey, m.RequestKind.Kind)
		if m.RequestKind.Compaction != nil {
			payload[CompactionKey] = m.RequestKind.Compaction
		}
	}
	putStringAny(payload, ForkedFromThreadIDKey, m.ForkedFromThreadID)
	if m.ForkedFromOrdinalExclusive != nil {
		payload[ForkedFromOrdinalExclusiveKey] = *m.ForkedFromOrdinalExclusive
	}
	putStringAny(payload, ParentThreadIDKey, m.ParentThreadID)
	putStringAny(payload, ParentTurnIDKey, m.ParentTurnID)
	putStringAny(payload, SubagentKindKey, m.SubagentKind)
	putStringAny(payload, ThreadSourceKey, m.ThreadSource)
	putStringAny(payload, SandboxKey, m.Sandbox)
	putStringAny(payload, SandboxModeKey, m.SandboxMode)
	if len(m.Workspaces) > 0 {
		payload[WorkspacesKey] = m.Workspaces
	}
	if m.TurnStartedAtUnixMS != nil {
		payload[TurnStartedAtUnixMSKey] = *m.TurnStartedAtUnixMS
	}
	for _, key := range sortedKeys(m.Extra) {
		if !reservedMetadataKeys[key] {
			payload[key] = m.Extra[key]
		}
	}
	return payload
}

func (m *ResponsesMetadata) TurnMetadataJSON() (string, bool) {
	if m == nil {
		return "", false
	}
	return boundedTurnMetadataJSON(m.TurnMetadataValue())
}

func (m *ResponsesMetadata) ClientMetadata() map[string]string {
	if m == nil {
		return nil
	}
	out := map[string]string{
		InstallationIDHeader: m.InstallationID,
		SessionIDKey:         m.SessionID,
		ThreadIDKey:          m.ThreadID,
		WindowIDHeader:       m.WindowID,
	}
	putStringString(out, TurnIDKey, m.TurnID)
	putStringString(out, OpenAISubagentHeader, m.SubagentHeader)
	putStringString(out, ParentThreadIDHeader, m.ParentThreadID)
	putStringString(out, ParentTurnIDKey, m.ParentTurnID)
	if m.HasTurnMetadata() {
		if encoded, ok := m.TurnMetadataJSON(); ok {
			out[TurnMetadataHeader] = encoded
		}
	}
	return out
}

func (m *ResponsesMetadata) CompatibilityHeaders() map[string]string {
	if m == nil {
		return nil
	}
	out := map[string]string{WindowIDHeader: m.WindowID}
	if m.HasTurnMetadata() {
		value := m.TurnMetadataValue()
		delete(value, CodeModeToolNamesKey)
		if encoded, ok := boundedTurnMetadataJSON(value); ok {
			out[TurnMetadataHeader] = encoded
		}
	}
	putStringString(out, ParentThreadIDHeader, m.ParentThreadID)
	putStringString(out, OpenAISubagentHeader, m.SubagentHeader)
	return out
}

func FilterExtraMetadata(extra map[string]string) map[string]string {
	out := make(map[string]string, len(extra))
	for key, value := range extra {
		if reservedMetadataKeys[key] {
			continue
		}
		out[key] = value
	}
	return out
}

// ValidateResponsesAPIMetadata mirrors Rust validate_extra_metadata
// (9e301c8c9a): bounded product-owned metadata for `responses_api_metadata`
// with ASCII identifier keys, no reserved Codex keys, and bounded values.
func ValidateResponsesAPIMetadata(metadata map[string]string) error {
	count := 0
	for key, value := range metadata {
		count++
		if count > maxExtraMetadataEntries {
			return fmt.Errorf("responses_api_metadata may contain at most %d entries", maxExtraMetadataEntries)
		}
		if len(key) > maxExtraMetadataKeyBytes || !validExtraMetadataKey(key) {
			return fmt.Errorf("responses_api_metadata keys must be short ASCII identifiers")
		}
		if reservedMetadataKeys[key] {
			return fmt.Errorf("responses_api_metadata contains a reserved key")
		}
		if len(value) > maxExtraMetadataValueBytes {
			return fmt.Errorf("responses_api_metadata values may contain at most %d bytes", maxExtraMetadataValueBytes)
		}
	}
	return nil
}

func validExtraMetadataKey(key string) bool {
	if key == "" {
		return false
	}
	for index, character := range []byte(key) {
		if index == 0 {
			if !(character >= 'a' && character <= 'z') && !(character >= 'A' && character <= 'Z') {
				return false
			}
			continue
		}
		isAlphanumeric := (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') || (character >= '0' && character <= '9')
		if !isAlphanumeric && character != '_' && character != '.' && character != '-' {
			return false
		}
	}
	return true
}

func SubagentHeaderValue(sessionSource string) string {
	switch strings.TrimSpace(sessionSource) {
	case "review":
		return "review"
	case "compact":
		return "compact"
	case "memory_consolidation":
		return "memory_consolidation"
	case "thread_spawn":
		return "collab_spawn"
	default:
		if strings.HasPrefix(sessionSource, "subagent:") {
			return strings.TrimPrefix(sessionSource, "subagent:")
		}
		return ""
	}
}

func putStringString(target map[string]string, key string, value string) {
	if strings.TrimSpace(value) != "" {
		target[key] = value
	}
}

func putStringAny(target map[string]any, key string, value string) {
	if strings.TrimSpace(value) != "" {
		target[key] = value
	}
}

func sortedKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
