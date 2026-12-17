package appserver

import (
	"context"
	"encoding/json"
	"strings"

	codexctx "codex_go/context"
	"codex_go/mcp"
	"codex_go/model"
	"codex_go/state"
	"codex_go/tool"
	"codex_go/turn"
)

// nodeReplReviewTextBlocks extracts the retained text blocks from a node_repl
// code-mode result (Rust #38397): encrypted blocks are excluded and an empty
// text result falls back to the structured content, mirroring the Rust
// McpHandler::on_tool_result_accepted.
func nodeReplReviewTextBlocks(output *tool.Output) []string {
	if output == nil || output.Data == nil {
		return nil
	}
	rawContent, ok := output.Data["content"].([]any)
	if !ok {
		return nil
	}
	blocks := make([]string, 0, len(rawContent))
	hasEncrypted := false
	for _, raw := range rawContent {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if nodeReplItemEncrypted(item) {
			hasEncrypted = true
			continue
		}
		if typeName, _ := item["type"].(string); typeName != "text" {
			continue
		}
		text, _ := item["text"].(string)
		if strings.TrimSpace(text) == "" {
			continue
		}
		blocks = append(blocks, text)
	}
	if len(blocks) == 0 && !hasEncrypted {
		if structured, ok := output.Data["structuredContent"]; ok && structured != nil {
			if text, err := json.Marshal(structured); err == nil {
				blocks = append(blocks, string(text))
			}
		}
	}
	return blocks
}

func nodeReplItemEncrypted(item map[string]any) bool {
	meta, _ := item["_meta"].(map[string]any)
	if meta == nil {
		return false
	}
	encrypted, _ := meta["codex/encryptedContent"].(bool)
	return encrypted
}

func nodeReplReviewImageURLs(output *tool.Output) []string {
	if output == nil || output.Data == nil {
		return nil
	}
	rawContent, ok := output.Data["content"].([]any)
	if !ok {
		return nil
	}
	var urls []string
	capturedBytes := 0
	for _, raw := range rawContent {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		typeName, _ := item["type"].(string)
		if typeName != "image" {
			continue
		}
		if nodeReplItemEncrypted(item) {
			continue
		}
		url, imageBytes := nodeReplReviewImageURL(item)
		if url == "" {
			continue
		}
		// Rust #64811 caps the total captured screenshot bytes at the evidence
		// retention budget, so one oversized result cannot evict every other
		// response.
		if capturedBytes+imageBytes > codexctx.MaxNodeReplRetainedBytes {
			continue
		}
		capturedBytes += imageBytes
		urls = append(urls, url)
	}
	return urls
}

// nodeReplReviewImageURL normalizes one MCP image content item into the inline
// data URL the reviewer consumes and reports the bytes it contributes to the
// retention budget (Rust #64811). The MCP wire shape carries `data` plus
// `mimeType`; older emitters that already provide `image_url`/`url` are
// accepted unchanged.
func nodeReplReviewImageURL(item map[string]any) (string, int) {
	payload, _ := item["data"].(string)
	if strings.TrimSpace(payload) != "" {
		mimeType := nodeReplImageMimeType(item)
		if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(mimeType)), "image/") {
			return "", 0
		}
		if strings.HasPrefix(strings.ToLower(payload), "data:") {
			return payload, len(payload)
		}
		normalized := strings.ToLower(strings.TrimSpace(mimeType))
		return "data:" + normalized + ";base64," + payload, len(payload) + len("data:;base64,") + len(normalized)
	}
	url, _ := item["image_url"].(string)
	if strings.TrimSpace(url) == "" {
		url, _ = item["url"].(string)
	}
	url = strings.TrimSpace(url)
	if url == "" {
		return "", 0
	}
	return url, len(url)
}

func nodeReplImageMimeType(item map[string]any) string {
	if value, ok := item["mimeType"].(string); ok && strings.TrimSpace(value) != "" {
		return value
	}
	if value, ok := item["mime_type"].(string); ok && strings.TrimSpace(value) != "" {
		return value
	}
	return ""
}

// recordNodeReplReviewEvidence captures accepted, successful node_repl
// code-mode results for Guardian review evidence (Rust #38397).
func (r *RuntimeRouter) recordNodeReplReviewEvidence(threadID, turnID string, execution *turn.ToolExecutionResult) {
	r.recordNodeReplReviewEvidenceForStep(context.Background(), threadID, turnID, execution)
}

func (r *RuntimeRouter) recordNodeReplReviewEvidenceForStep(ctx context.Context, threadID, turnID string, execution *turn.ToolExecutionResult) {
	if r == nil || execution == nil || execution.Invocation == nil || execution.Output == nil {
		return
	}
	if !execution.Output.Success {
		return
	}
	if !r.nodeReplBackedInvocation(execution.Invocation) {
		return
	}
	step := guardianIssuingStepFor(ctx, threadID, turnID)
	var mode codexctx.NodeReplReviewEvidenceMode
	if step != nil {
		mode = step.evidenceMode
	} else {
		mode = r.nodeReplEvidenceModeForTurn(threadID, turnID)
	}
	if mode == codexctx.NodeReplEvidenceDisabled {
		return
	}
	source := strings.TrimSpace(execution.Invocation.Source)
	direct := source == "" || source == turn.ToolTraceSourceDirect
	if !direct && source != tool.InvocationSourceCodeMode {
		// Rust #64811 never records evidence for DirectPlaintextMessage calls.
		return
	}
	var imageURLs []string
	if mode == codexctx.NodeReplEvidenceMultimodal {
		imageURLs = nodeReplReviewImageURLs(execution.Output)
	}
	if direct {
		// Rust #64811: an accepted direct node_repl/cua_repl result contributes
		// its screenshots only when multimodal review evidence is enabled, and
		// never contributes review text.
		if mode != codexctx.NodeReplEvidenceMultimodal || len(imageURLs) == 0 {
			return
		}
		evidence := r.nodeReplEvidenceForThread(strings.TrimSpace(threadID))
		evidence.RecordDirectImages(r.nodeReplEvidenceToolName(execution.Invocation), strings.TrimSpace(execution.Invocation.CallID), imageURLs)
		return
	}
	blocks := nodeReplReviewTextBlocks(execution.Output)
	if len(blocks) == 0 && len(imageURLs) == 0 {
		return
	}
	cellID, _ := execution.Invocation.Context[tool.CodeModeCellIDContextKey].(string)
	callID := strings.TrimSpace(execution.Invocation.CallID)
	evidence := r.nodeReplEvidenceForThread(strings.TrimSpace(threadID))
	evidence.RecordMultimodal(r.nodeReplEvidenceToolName(execution.Invocation), cellID, callID, blocks, imageURLs)
}

// nodeReplEvidenceToolName renders Rust's `{server_name}.{tool_name}` evidence
// provenance. The registry's executor knows the resolved MCP server name; a
// namespace is the fallback for tools registered without an executor.
func (r *RuntimeRouter) nodeReplEvidenceToolName(invocation *tool.Invocation) string {
	if invocation == nil {
		return ""
	}
	server := ""
	if r != nil && r.services.ToolRouter != nil {
		if executor, ok := r.services.ToolRouter.Executor(invocation.ToolName); ok && executor != nil {
			if namer, ok := executor.(interface{ MCPServerName() string }); ok {
				server = strings.TrimSpace(namer.MCPServerName())
			}
		}
	}
	if server == "" {
		namespace := strings.TrimRight(strings.TrimSpace(invocation.ToolName.Namespace), "_")
		server = strings.TrimPrefix(namespace, mcp.LegacyMCPToolNamePrefix)
	}
	name := strings.TrimLeft(strings.TrimSpace(invocation.ToolName.Name), "_")
	if server == "" {
		return name
	}
	return server + "." + name
}

// nodeReplEvidenceModeForTurn resolves the reviewed turn's node_repl evidence
// mode from its model policy and feature flags (Rust's
// node_repl_review_evidence_mode). An empty turnID falls back to the thread's
// active turn, matching Rust's use of the running turn's context.
func (r *RuntimeRouter) nodeReplEvidenceModeForTurn(threadID, turnID string) codexctx.NodeReplReviewEvidenceMode {
	if r == nil {
		return codexctx.NodeReplEvidenceDisabled
	}
	threadID = strings.TrimSpace(threadID)
	if strings.TrimSpace(turnID) == "" {
		if active := r.threads.ActiveTurn(threadID); active != nil {
			turnID = active.TurnID
		}
	}
	active := r.activeRuntimeTurnStateSnapshot(threadID, turnID)
	if active == nil || active.Params == nil {
		return codexctx.NodeReplEvidenceDisabled
	}
	cfg := r.guardianTurnConfig(active)
	modelID := strings.TrimSpace(active.Params.Model)
	if active.RunConfig != nil {
		modelID = firstNonEmpty(active.RunConfig.Model, modelID)
	}
	info := capturedModelInfoForRunConfig(active.RunConfig, modelID)
	if info == nil && cfg != nil {
		info = r.modelInfoForRuntimeWithConfig(modelID, cfg)
	}
	return guardianNodeReplEvidenceMode(cfg, info)
}

// guardianNodeReplResultTokenLimit mirrors Rust's node_repl_result_token_limit
// (#57176): enhanced node_repl transcripts admit the larger per-entry output
// cap, while a disabled evidence mode keeps the ordinary tool entry cap.
func (r *RuntimeRouter) guardianNodeReplResultTokenLimit(threadID string) int {
	return guardianNodeReplResultTokenLimitForMode(r.nodeReplEvidenceModeForTurn(threadID, ""))
}

// guardianNodeReplResultTokenLimitForMode holds Rust's
// node_repl_result_token_limit branch: the enhanced cap applies whenever any
// node_repl evidence mode is enabled.
func guardianNodeReplResultTokenLimitForMode(mode codexctx.NodeReplReviewEvidenceMode) int {
	if mode == codexctx.NodeReplEvidenceDisabled {
		return state.MaxToolEntryTokens
	}
	return codexctx.GuardianMaxNodeReplToolResultTokens
}

func (r *RuntimeRouter) nodeReplBackedInvocation(invocation *tool.Invocation) bool {
	if invocation == nil {
		return false
	}
	namespace := strings.TrimRight(strings.TrimSpace(invocation.ToolName.Namespace), "_")
	if isNodeReplBackedNamespace(namespace) {
		return true
	}
	connectorID := ""
	if r != nil && r.services.ToolRouter != nil {
		connectorID, _ = r.services.ToolRouter.MCPConnectorInfo(invocation)
	}
	server := strings.TrimPrefix(namespace, "mcp__")
	return mcp.IsNodeReplBackedConnector(server, connectorID)
}

// isNodeReplBackedNamespace reports whether the tool namespace routes through a
// Node REPL-backed MCP server (node_repl or cua_repl), mirroring Rust
// codex_protocol::mcp::is_node_repl_backed_server (#40257).
func isNodeReplBackedNamespace(namespace string) bool {
	switch namespace {
	case "node_repl", "cua_repl", "mcp__node_repl", "mcp__cua_repl":
		return true
	default:
		return false
	}
}

func (r *RuntimeRouter) nodeReplEvidenceForThread(threadID string) *codexctx.NodeReplReviewEvidence {
	r.nodeReplEvidenceMu.Lock()
	defer r.nodeReplEvidenceMu.Unlock()
	if r.nodeReplEvidence == nil {
		r.nodeReplEvidence = map[string]*codexctx.NodeReplReviewEvidence{}
	}
	evidence := r.nodeReplEvidence[threadID]
	if evidence == nil {
		evidence = &codexctx.NodeReplReviewEvidence{}
		r.nodeReplEvidence[threadID] = evidence
	}
	return evidence
}

// guardianReviewNodeReplEvidence returns a renderable snapshot of node_repl
// evidence admitted since the given reviewed sequence.
func (r *RuntimeRouter) guardianReviewNodeReplEvidence(threadID string, reviewedSequence uint64) *codexctx.NodeReplReviewEvidenceFragment {
	if r == nil {
		return nil
	}
	r.nodeReplEvidenceMu.Lock()
	evidence := r.nodeReplEvidence[strings.TrimSpace(threadID)]
	r.nodeReplEvidenceMu.Unlock()
	if evidence == nil {
		return nil
	}
	return evidence.SnapshotSince(reviewedSequence)
}

// clearNodeReplReviewEvidence drops retained node_repl evidence when a thread
// is rolled back (Rust #38397).
func (r *RuntimeRouter) clearNodeReplReviewEvidence(threadID string) {
	if r == nil {
		return
	}
	threadID = strings.TrimSpace(threadID)
	r.nodeReplEvidenceMu.Lock()
	evidence := r.nodeReplEvidence[threadID]
	delete(r.nodeReplEvidence, threadID)
	r.nodeReplEvidenceMu.Unlock()
	if evidence != nil {
		evidence.Clear()
	}
}

// nodeReplReviewedSequenceForModel derives a node_repl auto-review requirement
// for a model info, honoring a model-provided Guardian computer-use policy over
// the legacy node_repl_auto_review_required bit (Rust #42744).
func nodeReplAutoReviewRequiredForModel(info *model.ModelInfo) bool {
	return info != nil && info.ComputerUseReviewRequired()
}
