package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"codex_go/apps"
)

const (
	maxResourceOrigins     = 64
	maxResourceOriginBytes = 1024
)

// McpResourceOrigin is the original app, account, tool, and URI that authorize
// one widget or resource-link read (Rust #39187/#70172 McpResourceOrigin).
type McpResourceOrigin struct {
	CallID           string  `json:"call_id"`
	TurnID           *string `json:"turn_id,omitempty"`
	Tool             string  `json:"tool"`
	ConnectorID      string  `json:"connector_id"`
	LinkID           *string `json:"link_id,omitempty"`
	URI              string  `json:"uri"`
	AmbiguousAccount bool    `json:"ambiguous_account,omitempty"`
}

// ResourceOriginCheckpoint is the bounded provenance retained across a
// compaction checkpoint (Rust #39192 McpResourceOriginCheckpoint).
type ResourceOriginCheckpoint struct {
	Origins       []McpResourceOrigin `json:"origins"`
	Turns         []string            `json:"turns"`
	CurrentTurnID *string             `json:"current_turn_id,omitempty"`
}

// ResourceOrigins is the thread-owned, bounded provenance for app-hosted
// widgets and resource links (Rust #70172 resource_origin.rs).
type ResourceOrigins struct {
	widgets       []McpResourceOrigin
	links         []McpResourceOrigin
	turns         []string
	currentTurnID *string
}

// ResourceOriginEvent describes one successful or failed App tool call result.
// Only successful results record an origin.
type ResourceOriginEvent struct {
	CallID         string
	ThreadID       string
	TurnID         string
	HasTurnID      bool
	Server         string
	Tool           string
	Arguments      any
	ConnectorID    string
	HasConnectorID bool
	LinkID         string
	HasLinkID      bool
	URI            string
	HasURI         bool
	IsError        bool
	Result         *MCPToolCallResponse
}

// ResourceOriginCheckpoint returns None when no widget origins are retained.
func (r *ResourceOrigins) checkpoint() *ResourceOriginCheckpoint {
	if r == nil || len(r.widgets) == 0 {
		return nil
	}
	return &ResourceOriginCheckpoint{
		Origins:       append([]McpResourceOrigin(nil), r.widgets...),
		Turns:         append([]string(nil), r.turns...),
		CurrentTurnID: cloneStringPtr(r.currentTurnID),
	}
}

func resourceOriginBytes(origin McpResourceOrigin) int {
	total := len(origin.CallID) + len(origin.Tool) + len(origin.ConnectorID) + len(origin.URI)
	if origin.TurnID != nil {
		total += len(*origin.TurnID)
	}
	if origin.LinkID != nil {
		total += len(*origin.LinkID)
	}
	return total
}

// restoreCheckpoint mirrors Rust ResourceOrigins::restore_checkpoint: invalid
// or oversized checkpoints reset the whole store, and restored links are empty.
func (r *ResourceOrigins) restoreCheckpoint(checkpoint *ResourceOriginCheckpoint) {
	if r == nil {
		return
	}
	if checkpoint == nil {
		*r = ResourceOrigins{}
		return
	}
	invalid := len(checkpoint.Origins) > maxResourceOrigins || len(checkpoint.Turns) > maxResourceOrigins
	if !invalid {
		for _, origin := range checkpoint.Origins {
			if resourceOriginBytes(origin) > maxResourceOriginBytes || strings.TrimSpace(origin.ConnectorID) == "" {
				invalid = true
				break
			}
		}
	}
	if !invalid {
		for _, turnID := range checkpoint.Turns {
			if len(turnID) > maxResourceOriginBytes {
				invalid = true
				break
			}
		}
	}
	if !invalid && checkpoint.CurrentTurnID != nil && len(*checkpoint.CurrentTurnID) > maxResourceOriginBytes {
		invalid = true
	}
	if invalid {
		*r = ResourceOrigins{}
		return
	}
	*r = ResourceOrigins{
		widgets:       append([]McpResourceOrigin(nil), checkpoint.Origins...),
		links:         nil,
		turns:         append([]string(nil), checkpoint.Turns...),
		currentTurnID: cloneStringPtr(checkpoint.CurrentTurnID),
	}
}

func (r *ResourceOrigins) observeTurnStarted(turnID string) {
	if r == nil || len(turnID) > maxResourceOriginBytes {
		return
	}
	turn := turnID
	r.currentTurnID = &turn
	if len(r.turns) == 0 || r.turns[len(r.turns)-1] != turnID {
		r.turns = append(r.turns, turnID)
		if len(r.turns) > maxResourceOrigins {
			r.turns = r.turns[1:]
		}
	}
}

func (r *ResourceOrigins) observeRollback(numTurns int) {
	if r == nil || numTurns <= 0 {
		return
	}
	for i := 0; i < numTurns; i++ {
		if len(r.turns) == 0 {
			*r = ResourceOrigins{}
			return
		}
		turnID := r.turns[len(r.turns)-1]
		r.turns = r.turns[:len(r.turns)-1]
		for _, origins := range []*[]McpResourceOrigin{&r.widgets, &r.links} {
			filtered := (*origins)[:0]
			for _, origin := range *origins {
				if origin.TurnID != nil && *origin.TurnID != turnID {
					filtered = append(filtered, origin)
				}
			}
			*origins = filtered
		}
	}
	if len(r.turns) > 0 {
		turn := r.turns[len(r.turns)-1]
		r.currentTurnID = &turn
	} else {
		r.currentTurnID = nil
	}
}

// remember records provenance for one successful codex_apps tool call.
func (r *ResourceOrigins) remember(event ResourceOriginEvent) {
	if r == nil || event.Server != RuntimeCodexAppsMCPServerName || event.IsError {
		return
	}
	if event.HasConnectorID && event.ConnectorID == "" {
		return
	}
	connectorID := event.ConnectorID
	if strings.TrimSpace(connectorID) == "" {
		return
	}
	linkID := event.LinkID
	if event.HasLinkID && event.LinkID == "" {
		linkID = ""
	}
	if strings.TrimSpace(linkID) == "" {
		linkID = ""
	}
	argumentLinkID := rawLinkIDFromArguments(event.Arguments)
	if strings.TrimSpace(argumentLinkID) == "" {
		argumentLinkID = ""
	}
	ambiguous := argumentLinkID != "" && argumentLinkID != linkID
	origin := func(uri string) McpResourceOrigin {
		out := McpResourceOrigin{
			CallID:           event.CallID,
			Tool:             event.Tool,
			ConnectorID:      connectorID,
			URI:              uri,
			AmbiguousAccount: ambiguous,
		}
		if event.HasTurnID {
			turn := event.TurnID
			out.TurnID = &turn
		} else if strings.TrimSpace(event.TurnID) != "" {
			turn := event.TurnID
			out.TurnID = &turn
		} else if r.currentTurnID != nil {
			out.TurnID = cloneStringPtr(r.currentTurnID)
		}
		if linkID != "" {
			id := linkID
			out.LinkID = &id
		}
		return out
	}
	if (!event.HasURI && event.URI != "") || (event.HasURI && event.URI != "") {
		insertResourceOrigin(&r.widgets, origin(event.URI))
	}
	if linkID == "" || (event.Result != nil && event.Result.IsError != nil && *event.Result.IsError) {
		return
	}
	if event.Result == nil {
		return
	}
	for _, block := range event.Result.Content {
		raw := block.Map()
		if stringFromAnyMap(raw, "type") != "resource_link" {
			continue
		}
		uri, ok := raw["uri"].(string)
		if !ok || uri == "" {
			continue
		}
		parsed, err := url.Parse(uri)
		if err != nil {
			continue
		}
		scheme := strings.ToLower(parsed.Scheme)
		if scheme == "plugin" || scheme == "skill" {
			continue
		}
		insertResourceOrigin(&r.links, origin(uri))
	}
}

func insertResourceOrigin(origins *[]McpResourceOrigin, origin McpResourceOrigin) {
	if resourceOriginBytes(origin) > maxResourceOriginBytes {
		return
	}
	filtered := (*origins)[:0]
	for _, existing := range *origins {
		if existing.CallID != origin.CallID || existing.URI != origin.URI {
			filtered = append(filtered, existing)
		}
	}
	*origins = filtered
	if len(*origins) >= maxResourceOrigins {
		*origins = (*origins)[1:]
	}
	*origins = append(*origins, origin)
}

// findWidget searches the reverse call order, matching Rust ResourceOrigins::find_widget.
func (r *ResourceOrigins) findWidget(callID string) (McpResourceOrigin, error) {
	if r == nil {
		return McpResourceOrigin{}, errors.New("originating MCP tool call was not found or did not complete successfully")
	}
	for i := len(r.widgets) - 1; i >= 0; i-- {
		if r.widgets[i].CallID == callID {
			return r.widgets[i], nil
		}
	}
	return McpResourceOrigin{}, errors.New("originating MCP tool call was not found or did not complete successfully")
}

// findLink searches the forward call order and requires both call id and URI.
func (r *ResourceOrigins) findLink(callID string, uri string) (McpResourceOrigin, error) {
	if r == nil {
		return McpResourceOrigin{}, errors.New("resource link expired or does not match the originating call")
	}
	for _, origin := range r.links {
		if origin.CallID == callID && origin.URI == uri {
			return origin, nil
		}
	}
	return McpResourceOrigin{}, errors.New("resource link expired or does not match the originating call")
}

// annotateLinks removes any provider-supplied origin_call_id and attaches the
// call id only when this call returned the exact link URI.
func (r *ResourceOrigins) annotateLinks(callID string, content []MCPToolCallContent) {
	for i := range content {
		raw := content[i].Map()
		if stringFromAnyMap(raw, "type") != "resource_link" {
			continue
		}
		delete(raw, "origin_call_id")
		uri, _ := raw["uri"].(string)
		if _, err := r.findLink(callID, uri); err == nil {
			raw["origin_call_id"] = callID
		}
		updated := MCPToolCallContent{Raw: raw, Type: "resource_link"}
		if text, _ := raw["text"].(string); text != "" {
			updated.Text = text
		}
		content[i] = updated
	}
}

// requiresExplicitLinkID mirrors Rust ToolInfo::requires_explicit_link_id.
func requiresExplicitLinkID(toolInfo *MCPToolInfo) bool {
	if toolInfo == nil {
		return false
	}
	routing := metadataMap(toolInfo.Meta)
	if routing == nil {
		return false
	}
	codexApps := metadataMap(routing[MCPToolCodexAppsMetaKey])
	if codexApps == nil {
		return false
	}
	flag, _ := codexApps["requires_explicit_link_id"].(bool)
	return flag
}

// catalogLinkID mirrors Rust ToolInfo::catalog_link_id. Only the top-level
// `link_id` metadata entry is consulted; empty/blank values are ignored and
// the original value is returned without trimming.
func catalogLinkID(toolInfo *MCPToolInfo) (string, bool) {
	if toolInfo == nil {
		return "", false
	}
	meta := metadataMap(toolInfo.Meta)
	if meta == nil {
		return "", false
	}
	value, ok := meta["link_id"].(string)
	if !ok || strings.TrimSpace(value) == "" {
		return "", false
	}
	return value, true
}

// allowsResourceLink mirrors Rust ToolInfo::allows_resource_link.
func allowsResourceLink(toolInfo *MCPToolInfo, linkID string, hasLinkID bool) bool {
	if !requiresExplicitLinkID(toolInfo) {
		catalogLink, ok := catalogLinkID(toolInfo)
		if !hasLinkID {
			return !ok
		}
		return ok && catalogLink == linkID
	}
	if !hasLinkID {
		return false
	}
	if toolInfo == nil {
		return false
	}
	meta := metadataMap(toolInfo.Meta)
	if meta == nil {
		return false
	}
	var accounts []any
	switch typed := meta["link_accounts"].(type) {
	case []any:
		accounts = typed
	case []map[string]any:
		accounts = make([]any, len(typed))
		for i := range typed {
			accounts[i] = typed[i]
		}
	default:
		return false
	}
	for _, raw := range accounts {
		account, _ := raw.(map[string]any)
		if value, ok := account["link_id"].(string); ok && value == linkID {
			return true
		}
	}
	return false
}

// readForOrigin validates the recorded provenance against the current live
// catalog, account policy, and requested URI before setting the routing meta
// (Rust #70172 read_for_origin).
func readForOrigin(origin McpResourceOrigin, params *MCPResourceReadParams, toolInfo *MCPToolInfo, policy *apps.AppToolPolicyEvaluator, threadID string) (*MCPResourceReadParams, error) {
	if params == nil {
		params = &MCPResourceReadParams{}
	}
	if origin.URI != params.URI {
		return nil, errors.New("originating MCP tool call does not match the requested resource")
	}
	if origin.AmbiguousAccount {
		return nil, errors.New("originating MCP tool call has ambiguous account selection")
	}
	if toolInfo == nil {
		return nil, errors.New("originating MCP tool is unavailable")
	}
	if strings.TrimSpace(origin.ConnectorID) == "" {
		return nil, errors.New("originating MCP tool connector does not match its app context")
	}
	// The connector id on the tool descriptor is resolved from nested/flat
	// metadata (rmcp meta_string trims it); the origin retains its raw value,
	// so the comparison must be exact.
	connector := ConnectorToolInfoFromMCPTool(RuntimeCodexAppsMCPServerName, toolInfo)
	if connector == nil || connector.ConnectorID != origin.ConnectorID {
		return nil, errors.New("originating MCP tool connector does not match its app context")
	}
	if !allowsResourceLink(toolInfo, ptrStringValue(origin.LinkID), origin.LinkID != nil) {
		return nil, errors.New("originating MCP tool link does not match its app context")
	}
	var destructiveHint, openWorldHint *bool
	if annotations := runtimeToolAnnotations(toolInfo.Annotations); annotations != nil {
		destructiveHint = annotations.DestructiveHint
		openWorldHint = annotations.OpenWorldHint
	}
	linkIDValue := ptrStringValue(origin.LinkID)
	if policy == nil {
		policy = apps.NewAppToolPolicyEvaluator(apps.AppsConfigFromValues(map[string]any{}))
	}
	enabled := policy.Policy(apps.AppToolPolicyInput{
		ConnectorID:     origin.ConnectorID,
		LinkID:          linkIDValue,
		ToolName:        toolInfo.Name,
		ToolTitle:       toolInfo.Title,
		DestructiveHint: destructiveHint,
		OpenWorldHint:   openWorldHint,
	}).Enabled
	if !enabled {
		return nil, errors.New("originating MCP tool is disabled by app configuration")
	}
	out := *params
	out.Meta = cloneAnyMap(params.Meta)
	if out.Meta == nil {
		out.Meta = map[string]any{}
	}
	if threadID = strings.TrimSpace(threadID); threadID != "" {
		out.Meta["threadId"] = threadID
	}
	if origin.LinkID != nil {
		// An originCallId scope suppresses the direct target on the wire
		// (mcpResourceReadRequestParams), so host-verified routing is carried on
		// internal fields and written into _meta after caller metadata validation.
		out.Target = nil
		out.ConnectorID = ""
		out.routedConnectorID = origin.ConnectorID
		out.routedLinkID = cloneStringPtr(origin.LinkID)
	} else {
		// Preserve legacy routing. An absent origin link cannot authorize no-auth.
		out.Target = nil
		out.ConnectorID = origin.ConnectorID
		out.Meta[MCPToolTurnMetadataMetaKey] = map[string]any{
			"mcp_request_meta": map[string]any{
				"selected_connector_ids": []string{origin.ConnectorID},
			},
		}
	}
	return &out, nil
}

func ptrStringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// resourceOriginsForThreadLocked returns the thread-owned provenance store.
// Rust keeps ResourceOrigins inside each Session's McpRuntime; the Go service
// serves multiple threads, so stores are keyed by thread id (empty for legacy
// threadless callers).
func (s *MCPService) resourceOriginsForThreadLocked(threadID string) *ResourceOrigins {
	if s.resourceOriginsByThread == nil {
		s.resourceOriginsByThread = map[string]*ResourceOrigins{}
	}
	threadID = strings.TrimSpace(threadID)
	origins := s.resourceOriginsByThread[threadID]
	if origins == nil {
		origins = &ResourceOrigins{}
		s.resourceOriginsByThread[threadID] = origins
	}
	return origins
}

// RecordResourceOriginFromCall records provenance for one codex_apps call.
func (s *MCPService) RecordResourceOriginFromCall(event ResourceOriginEvent) {
	if s == nil {
		return
	}
	s.resourceOriginsMu.Lock()
	origins := s.resourceOriginsForThreadLocked(event.ThreadID)
	origins.remember(event)
	s.resourceOriginsMu.Unlock()
}

// RecordResourceOriginFromCallForThread records provenance for a specific
// thread, keeping each session's app origins isolated.
func (s *MCPService) RecordResourceOriginFromCallForThread(threadID string, event ResourceOriginEvent) {
	event.ThreadID = threadID
	s.RecordResourceOriginFromCall(event)
}

func rawLinkIDFromArguments(arguments any) string {
	switch value := arguments.(type) {
	case map[string]any:
		linkID, _ := value["link_id"].(string)
		return linkID
	case json.RawMessage:
		var decoded map[string]any
		if json.Unmarshal(value, &decoded) == nil {
			return rawLinkIDFromArguments(decoded)
		}
	case string:
		var decoded map[string]any
		if json.Unmarshal([]byte(value), &decoded) == nil {
			return rawLinkIDFromArguments(decoded)
		}
	}
	return ""
}

// ObserveResourceOriginTurnStarted advances the turn stack used by rollback.
func (s *MCPService) ObserveResourceOriginTurnStarted(turnID string) {
	s.ObserveResourceOriginTurnStartedForThread("", turnID)
}

// ObserveResourceOriginTurnStartedForThread advances one thread's turn stack.
func (s *MCPService) ObserveResourceOriginTurnStartedForThread(threadID string, turnID string) {
	if s == nil {
		return
	}
	s.resourceOriginsMu.Lock()
	s.resourceOriginsForThreadLocked(threadID).observeTurnStarted(turnID)
	s.resourceOriginsMu.Unlock()
}

// ObserveResourceOriginRollback drops provenance belonging to rolled-back turns.
func (s *MCPService) ObserveResourceOriginRollback(numTurns int) {
	s.ObserveResourceOriginRollbackForThread("", numTurns)
}

// ObserveResourceOriginRollbackForThread drops one thread's rolled-back turns.
func (s *MCPService) ObserveResourceOriginRollbackForThread(threadID string, numTurns int) {
	if s == nil {
		return
	}
	s.resourceOriginsMu.Lock()
	s.resourceOriginsForThreadLocked(threadID).observeRollback(numTurns)
	s.resourceOriginsMu.Unlock()
}

// AnnotateResourceLinks annotates eligible resource_link blocks in place.
// Content slices are copied by Go callers, so the annotated blocks are returned
// for the caller to store back on its response.
func (s *MCPService) AnnotateResourceLinks(callID string, content []MCPToolCallContent) []MCPToolCallContent {
	return s.AnnotateResourceLinksForThread("", callID, content)
}

// AnnotateResourceLinksForThread annotates links using one thread's origins.
func (s *MCPService) AnnotateResourceLinksForThread(threadID string, callID string, content []MCPToolCallContent) []MCPToolCallContent {
	if s == nil {
		return content
	}
	s.resourceOriginsMu.Lock()
	s.resourceOriginsForThreadLocked(threadID).annotateLinks(callID, content)
	s.resourceOriginsMu.Unlock()
	return content
}

// ResourceOriginCheckpoint snapshots widget provenance for compaction.
func (s *MCPService) ResourceOriginCheckpoint() *ResourceOriginCheckpoint {
	return s.ResourceOriginCheckpointForThread("")
}

// ResourceOriginCheckpointForThread snapshots one thread's provenance.
func (s *MCPService) ResourceOriginCheckpointForThread(threadID string) *ResourceOriginCheckpoint {
	if s == nil {
		return nil
	}
	s.resourceOriginsMu.Lock()
	defer s.resourceOriginsMu.Unlock()
	return s.resourceOriginsForThreadLocked(threadID).checkpoint()
}

// RestoreResourceOriginCheckpoint restores widget provenance on resume.
func (s *MCPService) RestoreResourceOriginCheckpoint(checkpoint *ResourceOriginCheckpoint) {
	s.RestoreResourceOriginCheckpointForThread("", checkpoint)
}

// RestoreResourceOriginCheckpointForThread restores one thread's provenance.
func (s *MCPService) RestoreResourceOriginCheckpointForThread(threadID string, checkpoint *ResourceOriginCheckpoint) {
	if s == nil {
		return
	}
	s.resourceOriginsMu.Lock()
	s.resourceOriginsForThreadLocked(threadID).restoreCheckpoint(checkpoint)
	s.resourceOriginsMu.Unlock()
}

// ResetResourceOriginsForThread clears one thread's provenance (for revert).
func (s *MCPService) ResetResourceOriginsForThread(threadID string) {
	if s == nil {
		return
	}
	s.resourceOriginsMu.Lock()
	if s.resourceOriginsByThread != nil {
		delete(s.resourceOriginsByThread, strings.TrimSpace(threadID))
	}
	s.resourceOriginsMu.Unlock()
}

// CopyResourceOriginsTo migrates provenance to a replacement service handle.
func (s *MCPService) CopyResourceOriginsTo(dst *MCPService) {
	if s == nil || dst == nil || s == dst {
		return
	}
	s.resourceOriginsMu.Lock()
	cloned := make(map[string]*ResourceOrigins, len(s.resourceOriginsByThread))
	for threadID, origins := range s.resourceOriginsByThread {
		if origins == nil {
			continue
		}
		copyOrigins := &ResourceOrigins{
			widgets:       append([]McpResourceOrigin(nil), origins.widgets...),
			links:         append([]McpResourceOrigin(nil), origins.links...),
			turns:         append([]string(nil), origins.turns...),
			currentTurnID: cloneStringPtr(origins.currentTurnID),
		}
		cloned[threadID] = copyOrigins
	}
	s.resourceOriginsMu.Unlock()
	dst.resourceOriginsMu.Lock()
	if dst.resourceOriginsByThread == nil {
		dst.resourceOriginsByThread = map[string]*ResourceOrigins{}
	}
	for threadID, origins := range cloned {
		dst.resourceOriginsByThread[threadID] = origins
	}
	dst.resourceOriginsMu.Unlock()
}

// ReadResourceForLink performs a resource-link read authorized by the
// originating codex_apps call (Rust #70172 read_resource_link).
func (s *MCPService) ReadResourceForLink(callID string, params *MCPResourceReadParams) (*MCPResourceReadResponse, error) {
	if params == nil {
		params = &MCPResourceReadParams{}
	}
	if s == nil {
		return nil, invalidMCPRequest("codex_apps MCP server is unavailable")
	}
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return nil, invalidMCPRequest("originCallId requires codex_apps")
	}
	uri := params.URI
	if err := validateMCPResourceReadCallerMeta(params.Meta, RuntimeCodexAppsMCPServerName); err != nil {
		return nil, err
	}
	if threadIDFromResourceReadParams(params) == "" {
		return nil, invalidMCPRequest("originCallId requires threadId")
	}
	threadID := threadIDFromResourceReadParams(params)
	s.resourceOriginsMu.Lock()
	origin, err := s.resourceOriginsForThreadLocked(threadID).findLink(callID, uri)
	s.resourceOriginsMu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.readResourceForOrigin(origin, callID, params)
}

// readResourceForOrigin resolves the live app tool info and app policy, then
// dispatches the actual resources/read with the verified account routing.
// Rust's current_apps_binding waits for the configured codex_apps server to
// become ready before building a binding; when no catalog snapshot exists yet
// (for example after a cold resume of a rollout carrying a compaction
// checkpoint), start the server so its tool declaration can be resolved.
func (s *MCPService) readResourceForOrigin(origin McpResourceOrigin, originCallID string, params *MCPResourceReadParams) (*MCPResourceReadResponse, error) {
	if _, ok := s.toolInfoForCodexApps(origin.Tool); !ok && s != nil {
		threadID := ""
		if params != nil && params.ThreadID != nil {
			threadID = strings.TrimSpace(*params.ThreadID)
		}
		// Best-effort readiness wait; startup errors surface as the same
		// "originating MCP tool is unavailable" error below.
		_ = s.WaitForServerStartup(nil, RuntimeCodexAppsMCPServerName, threadID)
	}
	toolInfo, ok := s.toolInfoForCodexApps(origin.Tool)
	if !ok {
		return nil, errors.New("originating MCP tool is unavailable")
	}
	policy := s.appsToolPolicy()
	threadID := ""
	if params != nil && params.ThreadID != nil {
		threadID = strings.TrimSpace(*params.ThreadID)
	}
	readParams, err := readForOrigin(origin, params, &toolInfo, policy, threadID)
	if err != nil {
		return nil, err
	}
	readParams.OriginCallID = originCallID
	readParams.Server = RuntimeCodexAppsMCPServerName
	readParams.ServerName = ""
	response, err := s.readResourceDirect(readParams)
	if err != nil {
		return nil, err
	}
	if response != nil && originCallID != "" {
		response.OriginCallID = originCallID
	}
	return response, nil
}

// toolInfoForCodexApps resolves the raw tool declaration from the live client
// catalog first (which includes app-only tools), then the published status.
func (s *MCPService) toolInfoForCodexApps(toolName string) (MCPToolInfo, bool) {
	if s == nil {
		return MCPToolInfo{}, false
	}
	toolName = strings.TrimSpace(toolName)
	if toolName == "" {
		return MCPToolInfo{}, false
	}
	server := RuntimeCodexAppsMCPServerName
	if catalog := s.liveClientToolCatalog(server); catalog != nil {
		var (
			found bool
			info  MCPToolInfo
		)
		catalog.read(func(_ uint64, tools []MCPToolInfo) {
			for _, candidate := range tools {
				if strings.TrimSpace(candidate.Name) == toolName {
					info = cloneMCPToolInfoForDefinition(candidate)
					found = true
					return
				}
			}
		})
		if found {
			return info, true
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Prefer the most recently captured binding catalog (includes app-only
	// tools even if the live connection has since been replaced/refreshed).
	var capturedRevision uint64
	haveCaptured := false
	for revision := range s.capturedAppTools {
		if !haveCaptured || revision > capturedRevision {
			capturedRevision = revision
			haveCaptured = true
		}
	}
	if haveCaptured {
		for _, candidate := range s.capturedAppTools[capturedRevision] {
			if strings.TrimSpace(candidate.Name) == toolName {
				return cloneMCPToolInfoForDefinition(candidate), true
			}
		}
	}
	key, ok := s.serverKeyLocked(server)
	if !ok {
		return MCPToolInfo{}, false
	}
	status, ok := s.servers[key]
	if !ok {
		return MCPToolInfo{}, false
	}
	for _, candidate := range status.Tools {
		if strings.TrimSpace(candidate.Name) == toolName {
			return cloneMCPToolInfoForDefinition(candidate), true
		}
	}
	return MCPToolInfo{}, false
}

// SetAppsPolicy installs the effective Codex Apps policy snapshot used when a
// scoped resource read revalidates its originating tool.
func (s *MCPService) SetAppsPolicy(policy *apps.AppToolPolicyEvaluator) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appsPolicy = policy
}

func (s *MCPService) appsToolPolicy() *apps.AppToolPolicyEvaluator {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appsPolicy
}

// IsCodexAppsToolInfoForOrigin reports whether a tool descriptor belongs to the
// default codex_apps registration.
func IsCodexAppsToolInfoForOrigin(server string) bool {
	return strings.TrimSpace(server) == RuntimeCodexAppsMCPServerName
}

// MarshalResourceOriginCheckpoint encodes a checkpoint for rollout persistence.
func MarshalResourceOriginCheckpoint(checkpoint *ResourceOriginCheckpoint) (json.RawMessage, error) {
	if checkpoint == nil {
		return nil, nil
	}
	return json.Marshal(checkpoint)
}

// UnmarshalResourceOriginCheckpoint decodes a persisted checkpoint.
func UnmarshalResourceOriginCheckpoint(raw json.RawMessage) (*ResourceOriginCheckpoint, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var checkpoint ResourceOriginCheckpoint
	if err := json.Unmarshal(raw, &checkpoint); err != nil {
		return nil, fmt.Errorf("decode mcp_resource_origins: %w", err)
	}
	return &checkpoint, nil
}
