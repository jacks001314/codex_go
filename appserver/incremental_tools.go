package appserver

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"codex_go/codemode"
	"codex_go/config"
	"codex_go/features"
	"codex_go/model"
	"codex_go/session"
	"codex_go/turn"
)

// This file wires the Responses Lite incremental tool catalog into the turn
// boundary (Rust `codex-rs/core/src/context/world_state/top_level_tools.rs`,
// #50540 `Send incremental tool catalog updates in Responses Lite`, plus
// #51188 base instructions and #51202/#51119 removal and namespace update
// notices).
//
// With `incremental_tools` enabled for a Responses Lite model a context window
// records its catalog once at window start - an `additional_tools` item and the
// base-instruction developer message - as ordinary history ahead of the
// window's first user message. Later turns of the same window append only added
// or changed declarations, plus developer notices for removals, so the
// declarations already sent keep their position and the request prefix stays
// byte-identical. A window replacement (compaction or a context reset)
// re-derives the full catalog from the current settings, exactly like a fresh
// thread.

// incrementalToolCatalogKind is the harness metadata kind recorded on the
// history entries the incremental catalog writes.
const incrementalToolCatalogKind = "tools.incremental_catalog"

// incrementalToolCatalogResult reports what the incremental catalog path
// produced for one turn.
type incrementalToolCatalogResult struct {
	// Active reports that this turn belongs to an incremental tools window, so
	// the caller must not fall back to the frozen declaration prefix.
	Active bool
	// Items are the declarations or updates this turn adds to the request.
	Items []any
	// Prefix reports Items open the window and must therefore be placed ahead of
	// the existing input, mirroring the window start of Rust #50540/#51188.
	Prefix bool
	// SessionItems carries Items as harness-authored history entries, persisted
	// when the window opens so later turns replay them from history instead of
	// re-declaring them.
	SessionItems []session.Item
}

// incrementalToolsEnabledForTurn mirrors Rust
// `StepContext::incremental_tools_enabled`: Responses Lite windows use the
// stable default-on `incremental_tools` feature, and regular Responses windows
// served by one of the two bundled Amazon Bedrock providers opt in through
// `incremental_tools_legacy`. Rust #59832 introduced the legacy flag for OpenAI
// and #60040 (762f87d5bb) narrowed it to Bedrock. Other providers keep the full
// declaration prefix on every request.
func incrementalToolsEnabledForTurn(cfg *config.Config, info *model.ModelInfo, providerID string) bool {
	if cfg == nil || info == nil {
		return false
	}
	feature := ""
	switch {
	case info.UseResponsesLite:
		feature = "incremental_tools"
	case model.IsBedrockProviderID(strings.TrimSpace(providerID)):
		feature = "incremental_tools_legacy"
	case strings.TrimSpace(providerID) == model.GCPProviderID:
		feature = "incremental_tools_legacy_gcp"
	default:
		return false
	}
	return features.Enabled(cfg.FeatureSettings(), feature)
}

// suppressModelChangeAnnouncements reports the default-off feature that omits
// the model ID announcement from incremental context after a model switch while
// still sending changed base instructions and tool definitions (Rust #58405).
func (r *RuntimeRouter) suppressModelChangeAnnouncements() bool {
	cfg := r.effectiveConfigForSessionTelemetry()
	if cfg == nil {
		return false
	}
	return features.Enabled(cfg.FeatureSettings(), "suppress_model_change_announcements")
}

func incrementalToolMessageOverrides(messages *model.ModelMessages) *session.IncrementalToolMessageOverrides {
	if messages == nil || messages.Tools == nil || messages.Tools.IncrementalTools == nil {
		return nil
	}
	incremental := messages.Tools.IncrementalTools
	return &session.IncrementalToolMessageOverrides{
		ToolUpdateHint:                    incremental.ToolUpdateHint,
		RemovedToolsHeader:                incremental.RemovedToolsHeader,
		RemovedNamespacesHeader:           incremental.RemovedNamespacesHeader,
		AddedDirectToolNamespacesHeader:   incremental.AddedDirectToolNamespacesHeader,
		RemovedDirectToolNamespacesHeader: incremental.RemovedDirectToolNamespacesHeader,
		NamespaceInstructionsPrefix:       incremental.NamespaceInstructionsPrefix,
		NamespaceInstructionsCleared:      incremental.NamespaceInstructionsCleared,
		ExecToolsUpdateHint:               incremental.ExecToolsUpdateHint,
		ExecToolsRemovedHeader:            incremental.ExecToolsRemovedHeader,
	}
}

// responsesLiteToolDeclarations resolves the serialized Responses Lite tool
// catalog for a turn: the model-visible tool definitions, which is the value
// Rust sends through `create_tools_json_for_responses_lite(&model_visible_specs())`.
// hostedTools is the pre-#50540 fallback used when no turn runtime is available
// (tests that build the appserver config without a runtime).
func responsesLiteToolDeclarations(turnRuntime *turn.Runtime, toolMode string, disableCodeModeFallback bool, hostedTools []any) []any {
	if turnRuntime != nil {
		if definitions := turnRuntime.ModelVisibleToolDefinitions(toolMode, disableCodeModeFallback); definitions != nil {
			return definitions
		}
	}
	return hostedTools
}

// incrementalToolCatalogForTurn diffs the turn's catalog against the catalog
// recorded for the thread's current context window and returns the updates to
// add to the request (Rust `build_world_state_for_step` + `render_diff`).
//
// The result is inactive when the thread's current window is not an incremental
// tools window: a non-lite model, a window recorded before this feature existed
// (Rust legacy resume), or an existing window whose catalog was never
// snapshotted. The caller then keeps the pre-existing declaration behavior.
func (r *RuntimeRouter) incrementalToolCatalogForTurn(threadID string, historyItems []any, definitions []any, instructions string, turnID string, createdAt time.Time) (incrementalToolCatalogResult, error) {
	return r.incrementalToolCatalogForTurnWithModel(threadID, historyItems, definitions, instructions, "", turnID, createdAt)
}

func (r *RuntimeRouter) incrementalToolCatalogForTurnWithModel(threadID string, historyItems []any, definitions []any, instructions string, modelID string, turnID string, createdAt time.Time) (incrementalToolCatalogResult, error) {
	return r.incrementalToolCatalogForTurnWithModelMessages(threadID, historyItems, definitions, instructions, modelID, turnID, createdAt, nil, false)
}

func (r *RuntimeRouter) incrementalToolCatalogForTurnWithModelMessages(threadID string, historyItems []any, definitions []any, instructions string, modelID string, turnID string, createdAt time.Time, messageOverrides *session.IncrementalToolMessageOverrides, preserveParentTools bool) (incrementalToolCatalogResult, error) {
	return r.incrementalToolCatalogForTurnWithOptions(threadID, historyItems, definitions, instructions, modelID, turnID, createdAt, incrementalToolCatalogOptions{
		messageOverrides:    messageOverrides,
		preserveParentTools: preserveParentTools,
	})
}

func (r *RuntimeRouter) incrementalToolCatalogForTurnWithExec(threadID string, historyItems []any, definitions []any, instructions string, modelID string, turnID string, createdAt time.Time, messageOverrides *session.IncrementalToolMessageOverrides, preserveParentTools bool, execDefinitions *codemode.ExecDefinitions) (incrementalToolCatalogResult, error) {
	return r.incrementalToolCatalogForTurnWithOptions(threadID, historyItems, definitions, instructions, modelID, turnID, createdAt, incrementalToolCatalogOptions{
		messageOverrides:    messageOverrides,
		preserveParentTools: preserveParentTools,
		execDefinitions:     execDefinitions,
	})
}

// incrementalToolCatalogOptions carries the captured-step inputs of the
// incremental catalog render (Rust `build_world_state_for_step`).
type incrementalToolCatalogOptions struct {
	messageOverrides    *session.IncrementalToolMessageOverrides
	preserveParentTools bool
	execDefinitions     *codemode.ExecDefinitions
	// directToolNamespaceUpdates is the `direct_tool_namespace_updates`
	// feature (#69224) for this step.
	directToolNamespaceUpdates bool
}

func (r *RuntimeRouter) incrementalToolCatalogForTurnWithOptions(threadID string, historyItems []any, definitions []any, instructions string, modelID string, turnID string, createdAt time.Time, options incrementalToolCatalogOptions) (incrementalToolCatalogResult, error) {
	if r == nil || r.services.ThreadRouter == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return incrementalToolCatalogResult{}, nil
	}
	record, err := r.threadRecord(session.ThreadID(threadID), true, true)
	if err != nil || record == nil {
		return incrementalToolCatalogResult{}, err
	}
	if strings.TrimSpace(modelID) == "" {
		modelID = strings.TrimSpace(record.Metadata.Model)
	}
	windowNumber := r.windowNumberForThread(threadID)
	extra := cloneAnyMap(record.Metadata.Extra)
	// Rust #51480 `current_window_uses_incremental_tools`: a window replacement
	// or a fresh thread adopts the current setting, an existing window keeps
	// whatever it recorded.
	mode, _, changed := model.ResolveToolDeclarationWindow(extra, historyItems, windowNumber, true, true)
	if mode != model.ToolDeclarationIncremental {
		return incrementalToolCatalogResult{}, nil
	}
	state, err := session.DecodeWorldState(record.Metadata.WorldState)
	if err != nil {
		return incrementalToolCatalogResult{}, err
	}
	// Rust's top_level_tools snapshot carries no window number; Go keeps the
	// recorded window in thread metadata and treats a snapshot from another
	// window as absent, so a replacement re-declares the full catalog.
	var recordedWindow *uint64
	if storedWindow, storedKnown := model.ToolDeclarationWindowNumberFromStored(extra); storedKnown {
		recordedWindow = &storedWindow
	}
	previousSnapshot, previousKnown := session.TopLevelToolsSnapshotStateForWindow(state.TopLevelTools, windowNumber, recordedWindow)
	previousHashes := previousSnapshot.Tools
	if changed {
		previousKnown = false
	}
	if !changed && !previousKnown {
		// An existing window that never recorded a catalog snapshot (a window
		// whose declarations were rebuilt on every request, Rust legacy resume)
		// keeps that shape: only a window boundary starts a recorded catalog.
		return incrementalToolCatalogResult{}, nil
	}
	previousModel, previousBaseHash, baseKnown, previousHasInstructions := "", "", false, false
	if !changed {
		previousModel, previousBaseHash, baseKnown, previousHasInstructions = session.DecodeModelStateSnapshot(state.Model)
		if !previousHasInstructions {
			// Migrate the retired Go-only base_instructions section when it still
			// belongs to this window.
			if legacyModel, legacyHash, legacyKnown := session.ModelInstructionsSnapshotForWindow(state.BaseInstructions, windowNumber); legacyKnown {
				previousModel, previousBaseHash, baseKnown, previousHasInstructions = legacyModel, legacyHash, true, true
			}
		}
	}

	compactionPending := false
	if r.threads != nil {
		if asyncCompaction := r.threads.existingAsyncCompactionState(threadID); asyncCompaction != nil {
			compactionPending = asyncCompaction.isPending()
		}
	}
	var nextSnapshot session.TopLevelToolsSnapshot
	var hashes map[string]string
	var toolUpdates []session.WorldStateUpdate
	if options.preserveParentTools && !changed {
		// Rust #57287: an inherited context window keeps the parent's
		// declarations; only a new window re-declares the current tools.
		hashes = previousHashes
		nextSnapshot = previousSnapshot
	} else {
		direct := session.DirectToolNamespaceUpdates{}
		if options.directToolNamespaceUpdates && (options.messageOverrides == nil || options.messageOverrides.RemovedNamespacesHeader == nil) {
			// Rust #69224: a pending compaction may discard the declaration but
			// keep the update, so only a live baseline can restore by name.
			baselineKnown := previousKnown && !compactionPending
			direct = session.PrepareDirectToolNamespaceUpdates(previousSnapshot, baselineKnown, definitions, historyItems)
		}
		messages := session.ResolveIncrementalToolMessages(options.messageOverrides)
		nextSnapshot, toolUpdates, err = session.TopLevelToolsUpdatesForTurn(definitions, previousSnapshot, previousKnown, messages, direct, options.execDefinitions)
		hashes = nextSnapshot.Tools
		if err != nil {
			return incrementalToolCatalogResult{}, err
		}
		// Rust #54133 records the per-tool deltas of the same rendered diff. The
		// recorder now lives with the render step in `session`
		// (`record_changed_tool_metrics` sits in the same file as `render_diff`),
		// so this is its single call site.
		session.RecordChangedToolMetrics(definitions, previousHashes, previousKnown, hashes)
	}
	baseHash, baseUpdates, advanceModelSnapshot := session.ModelInstructionsUpdate(modelID, instructions, previousModel, previousBaseHash, baseKnown, previousHasInstructions, r.suppressModelChangeAnnouncements())
	items := session.MergeWorldStateUpdates(append(toolUpdates, baseUpdates...))
	for i := range items {
		if identified, ok := incrementalToolCatalogRequestItem(items[i], threadID); ok {
			items[i] = identified
		}
	}

	result := incrementalToolCatalogResult{Active: true, Items: items, Prefix: changed}
	for i := range items {
		if item, ok := incrementalToolCatalogSessionItem(turnID, i, items[i], createdAt); ok {
			result.SessionItems = append(result.SessionItems, item)
		}
	}

	updated := false
	if changed || !previousKnown || !sameTopLevelToolsSnapshot(nextSnapshot, previousSnapshot) {
		snapshot, encodeErr := session.EncodeTopLevelToolsSnapshotState(nextSnapshot)
		if encodeErr != nil {
			return incrementalToolCatalogResult{}, encodeErr
		}
		state.TopLevelTools = snapshot
		updated = true
	}
	if changed || advanceModelSnapshot || !previousHasInstructions {
		snapshot, encodeErr := session.EncodeModelStateSnapshot(modelID, baseHash)
		if encodeErr != nil {
			return incrementalToolCatalogResult{}, encodeErr
		}
		state.Model = snapshot
		updated = true
	}
	if updated {
		// The retired Go-only section must not survive next to `model`.
		state.BaseInstructions = nil
	}
	if changed {
		// Freeze the window decision so a resumed window keeps its catalog even
		// when the feature is later disabled (Rust #51480). The declarations
		// themselves live in history, so no prefix is frozen for replay.
		if extra == nil {
			extra = map[string]any{}
		}
		extra[model.ToolDeclarationWindowNumberKey] = windowNumber
		extra[model.ToolDeclarationModeKey] = string(model.ToolDeclarationIncremental)
		delete(extra, model.ToolDeclarationItemsKey)
		record.Metadata.Extra = extra
		updated = true
	}
	if len(result.SessionItems) > 0 && result.Prefix {
		// A window replacement rebuilds the history, and the re-derived prefix
		// opens it (Rust #51188 `assemble_compaction_history`: the tool
		// declarations and the base-instruction developer message are chained
		// ahead of the rebuilt history, which keeps the compaction summary
		// last). Appending instead would place the catalog behind the summary,
		// so the next turn would read the declarations after it even though the
		// request that opened the window sent them first.
		record.Items = append(append([]session.Item(nil), result.SessionItems...), record.Items...)
		if record.UpdatedAt.Before(createdAt) {
			record.UpdatedAt = createdAt
		}
		if record.RecencyAt.Before(createdAt) {
			record.RecencyAt = createdAt
		}
		updated = true
	}
	if updated {
		encoded, encodeErr := session.EncodeWorldState(state)
		if encodeErr != nil {
			return incrementalToolCatalogResult{}, encodeErr
		}
		record.Metadata.WorldState = encoded
		if saveErr := r.runtimeSaveThreadRecord(record); saveErr != nil {
			return incrementalToolCatalogResult{}, saveErr
		}
	}
	if len(result.SessionItems) > 0 && !result.Prefix {
		// A later turn of a live window only appends added or changed
		// declarations, so the ones already sent keep their position (Rust
		// `record_context_updates_and_set_reference_context_item`).
		if _, appendErr := r.runtimeAppendItems(session.ThreadID(threadID), result.SessionItems); appendErr != nil {
			return incrementalToolCatalogResult{}, appendErr
		}
	}
	if len(result.SessionItems) > 0 {
		_ = r.appendRuntimeRollout(threadID, result.SessionItems, createdAt)
	}
	return result, nil
}

// incrementalToolCatalogRequestItem stamps the deterministic id a responses-lite
// prefix item carries (Rust client.rs #40962 derives it from the thread id and
// the serialized payload), so re-sending an unchanged declaration keeps its
// identity and the server-side prefix cache stays warm.
func incrementalToolCatalogRequestItem(input any, threadID string) (any, bool) {
	object, ok := input.(map[string]any)
	if !ok || object == nil {
		return input, false
	}
	switch strings.TrimSpace(stringFromAny(object["type"])) {
	case "additional_tools":
		payload, err := json.Marshal(object["tools"])
		if err != nil {
			return input, false
		}
		object["id"] = model.ResponsesLiteItemID("at", payload, threadID)
		return object, true
	case "message":
		text := strings.TrimSpace(textFromInputItemContent(object["content"]))
		if text == "" {
			return input, false
		}
		object["id"] = model.ResponsesLiteItemID("msg", []byte(text), threadID)
		return object, true
	default:
		return input, false
	}
}

// incrementalToolCatalogSessionItem converts a world-state request item into the
// history entry that records it, mirroring the other harness-authored world
// state entries (`realtimeWorldStateSessionItemForTurn`): the raw response item
// is preserved byte for byte and the entry stays hidden from the thread view.
func incrementalToolCatalogSessionItem(turnID string, index int, input any, createdAt time.Time) (session.Item, bool) {
	object, ok := input.(map[string]any)
	if !ok || object == nil {
		return session.Item{}, false
	}
	itemType := strings.TrimSpace(stringFromAny(object["type"]))
	switch itemType {
	case "additional_tools", "message":
	default:
		return session.Item{}, false
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		return session.Item{}, false
	}
	role := strings.TrimSpace(stringFromAny(object["role"]))
	text := strings.TrimSpace(textFromInputItemContent(object["content"]))
	hidden := map[string]any{
		"kind":             incrementalToolCatalogKind,
		"hiddenFromThread": true,
	}
	return session.Item{
		ID:        "tool-catalog-" + safeIdentifier(turnID) + "-" + strconv.Itoa(index),
		Type:      itemType,
		Role:      role,
		Text:      text,
		CreatedAt: createdAt,
		Data:      map[string]any{"kind": incrementalToolCatalogKind, "hiddenFromThread": true},
		Metadata:  appTurnMetadata(turnID, hidden),
		Raw:       encoded,
	}, true
}

// sameToolDeclarationHashes reports whether two catalog hash maps agree.
func sameToolDeclarationHashes(left map[string]string, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for name, hash := range left {
		if right[name] != hash {
			return false
		}
	}
	return true
}

func sameTopLevelToolsSnapshot(left session.TopLevelToolsSnapshot, right session.TopLevelToolsSnapshot) bool {
	if left.WithExec != right.WithExec || !sameToolDeclarationHashes(left.Tools, right.Tools) || !sameToolDeclarationHashes(left.Withdrawn, right.Withdrawn) || !sameToolDeclarationHashes(left.Exec, right.Exec) {
		return false
	}
	if left.ExecHelpers == nil || right.ExecHelpers == nil {
		return left.ExecHelpers == nil && right.ExecHelpers == nil
	}
	return *left.ExecHelpers == *right.ExecHelpers
}
