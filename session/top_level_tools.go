package session

import (
	"bytes"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"codex_go/codemode"
	contextfrag "codex_go/context"
	"codex_go/eventmap"
	"codex_go/metrics"
)

// This file ports the Responses Lite incremental tool catalog world-state
// section (Rust `codex-rs/core/src/context/world_state/top_level_tools.rs`,
// #50540 `Send incremental tool catalog updates in Responses Lite`), the base
// instruction section that sits next to it (Rust
// `context/world_state/base_instructions.rs`, #51188), and the ordered
// world-state update model they use (Rust `context/world_state/mod.rs`, #50441).
//
// When `IncrementalTools` is enabled for a Responses Lite model the initial
// catalog is recorded once at the start of a context window and later turns
// append only added or changed declarations, plus developer notices for
// removals and namespace instruction changes, so an existing request prefix
// stays byte-identical.

const (
	// ToolUpdateHint precedes an incremental namespace declaration batch
	// (Rust `ResolvedIncrementalToolMessages::tool_update_hint`, #52295).
	ToolUpdateHint = "This is an incremental tools update. Previously declared tools remain available for direct calls unless explicitly marked unavailable. If a tool is redefined here, its latest definition replaces the earlier one."
	// NamespaceUpdateHint is the pre-#52295 name for ToolUpdateHint.
	NamespaceUpdateHint = ToolUpdateHint
	// codeModeExecToolName is the Code Mode container tool whose declaration
	// carries the global helper signatures (Rust #63046).
	codeModeExecToolName = "exec"
	// removedToolsHeader and removedNamespacesHeader head the two sections of a
	// single removal notice (#51202 distinguishes whole namespace removals).
	removedToolsHeader      = "The following tools are no longer available. Do not call them:"
	removedNamespacesHeader = "The following namespaces are no longer available. Do not call tools in them unless those tools are declared in a later update:"
	// directNamespacesRemovedHeader and directNamespacesRestoredHeader word the
	// #69224 notices that withdraw a whole direct namespace or restore it by name.
	directNamespacesRemovedHeader  = "Removed direct tool namespaces (disabled, don't search):"
	directNamespacesRestoredHeader = "Restored direct tool namespaces (call directly again):"
	// directFunctionNamespace is Rust's DEFAULT_FUNCTION_NAMESPACE, which keeps
	// its ordinary removal notice even when direct namespace updates are enabled.
	directFunctionNamespace = "functions"
	// withdrawnNamespacesKey is the snapshot key of the withdrawal checkpoints.
	withdrawnNamespacesKey = "withdrawn"

	// Content kinds recorded on the harness-authored developer messages.
	ToolCatalogDeveloperInstructionsKind = "generic.developer_instructions"
	ToolCatalogUpdateHintKind            = "tools.incremental_update"
	ToolCatalogRemovedDefinitionKind     = "tools.removed_definition"
	DirectNamespacesRemovedKind          = "tools.direct_namespaces_removed"
	DirectNamespacesRestoredKind         = "tools.direct_namespaces_restored"
	BaseInstructionsContentKind          = "model.base_instructions"
	execToolsUpdateHint                  = "Use these definitions and namespace instructions with `functions.exec`. Each replaces its earlier version in full. Unlisted tools keep their latest definitions and `tools` methods."
	execToolsRemovedDefinitionsHeader    = "Listed `Tool:` entries are unavailable until redefined or rediscovered. `Namespace instructions:` removes guidance only. Unlisted entries are unchanged."
)

// IncrementalToolMessageOverrides carries model-catalog notice wording before
// Rust-compatible fallback validation (#52736).
type IncrementalToolMessageOverrides struct {
	ToolUpdateHint                    *string
	RemovedToolsHeader                *string
	RemovedNamespacesHeader           *string
	AddedDirectToolNamespacesHeader   *string
	RemovedDirectToolNamespacesHeader *string
	NamespaceInstructionsPrefix       *string
	NamespaceInstructionsCleared      *string
	ExecToolsUpdateHint               *string
	ExecToolsRemovedHeader            *string
}

// ResolvedIncrementalToolMessages is the bounded wording used by one tool
// catalog diff. Runtime-owned names and instructions remain the caller's.
type ResolvedIncrementalToolMessages struct {
	ToolUpdateHint                    string
	RemovedToolsHeader                string
	RemovedNamespacesHeader           string
	AddedDirectToolNamespacesHeader   string
	RemovedDirectToolNamespacesHeader string
	NamespaceInstructionsPrefix       string
	NamespaceInstructionsCleared      string
	ExecToolsUpdateHint               string
	ExecToolsRemovedHeader            string
}

// ResolveIncrementalToolMessages applies the Rust #52736 fallback table.
func ResolveIncrementalToolMessages(overrides *IncrementalToolMessageOverrides) ResolvedIncrementalToolMessages {
	resolve := func(value *string, fallback string) string {
		if value == nil || len(*value) > 512 {
			return fallback
		}
		return *value
	}
	// Rust #69224: blank direct namespace headers fall back to bundled wording.
	resolveDirect := func(value *string, fallback string) string {
		if value == nil || strings.TrimSpace(*value) == "" {
			return fallback
		}
		return resolve(value, fallback)
	}
	return ResolvedIncrementalToolMessages{
		ToolUpdateHint:                    resolve(ptrFromOverrides(overrides, func(v *IncrementalToolMessageOverrides) *string { return v.ToolUpdateHint }), ToolUpdateHint),
		RemovedToolsHeader:                resolve(ptrFromOverrides(overrides, func(v *IncrementalToolMessageOverrides) *string { return v.RemovedToolsHeader }), removedToolsHeader),
		RemovedNamespacesHeader:           resolve(ptrFromOverrides(overrides, func(v *IncrementalToolMessageOverrides) *string { return v.RemovedNamespacesHeader }), removedNamespacesHeader),
		AddedDirectToolNamespacesHeader:   resolveDirect(ptrFromOverrides(overrides, func(v *IncrementalToolMessageOverrides) *string { return v.AddedDirectToolNamespacesHeader }), directNamespacesRestoredHeader),
		RemovedDirectToolNamespacesHeader: resolveDirect(ptrFromOverrides(overrides, func(v *IncrementalToolMessageOverrides) *string { return v.RemovedDirectToolNamespacesHeader }), directNamespacesRemovedHeader),
		NamespaceInstructionsPrefix:       resolve(ptrFromOverrides(overrides, func(v *IncrementalToolMessageOverrides) *string { return v.NamespaceInstructionsPrefix }), "Updated instructions for the {name} namespace:\n"),
		NamespaceInstructionsCleared:      resolve(ptrFromOverrides(overrides, func(v *IncrementalToolMessageOverrides) *string { return v.NamespaceInstructionsCleared }), "The {name} namespace no longer has additional instructions."),
		ExecToolsUpdateHint:               resolve(ptrFromOverrides(overrides, func(v *IncrementalToolMessageOverrides) *string { return v.ExecToolsUpdateHint }), execToolsUpdateHint),
		ExecToolsRemovedHeader:            resolve(ptrFromOverrides(overrides, func(v *IncrementalToolMessageOverrides) *string { return v.ExecToolsRemovedHeader }), execToolsRemovedDefinitionsHeader),
	}
}

func ptrFromOverrides(overrides *IncrementalToolMessageOverrides, selectValue func(*IncrementalToolMessageOverrides) *string) *string {
	if overrides == nil {
		return nil
	}
	return selectValue(overrides)
}

// WorldStatePlacement mirrors Rust `Placement`: how one world-state
// contribution is placed when the context is assembled (#50441).
type WorldStatePlacement int

const (
	// WorldStateMergeable fragments merge into one developer message.
	WorldStateMergeable WorldStatePlacement = iota
	// WorldStateStandalone fragments keep their own message boundary.
	WorldStateStandalone
	// WorldStatePrefix content is placed at the front of the initial context.
	WorldStatePrefix
)

// WorldStateUpdate mirrors Rust `WorldStateUpdate`: one ordered contribution to
// the model context, either a ready response item or a developer fragment.
type WorldStateUpdate struct {
	Placement WorldStatePlacement
	// Item is a ready response item (an `additional_tools` declaration); when
	// non-nil the fragment fields are ignored.
	Item map[string]any
	// Role is the fragment role; an empty role defaults to "developer".
	Role string
	// Text is the fragment body.
	Text string
	// ContentItems carries typed fragment content (Rust #54776's
	// `RenderedWorldStateFragment` body): when non-empty it replaces Text as the
	// message body, so contributions can carry images and audio. Text stays the
	// fragment's text fallback and must be set for a text-only contribution.
	ContentItems []eventmap.ContentItem
	// Kind is the fragment's content_item_kind, recorded as message metadata.
	Kind string
	// Standalone marks a fragment that must not merge with its neighbours.
	// (Placement==WorldStateStandalone carries the same meaning; this field is
	// kept for callers that build updates positionally.)
}

// topLevelToolsLegacySnapshot is the retired Go wire shape: the context window
// and the catalog hashes in one object. It stays decodable so an existing store
// upgrades in place, but EncodeTopLevelToolsSnapshot never writes it again.
type topLevelToolsLegacySnapshot struct {
	Window *uint64           `json:"window,omitempty"`
	Hashes map[string]string `json:"hashes,omitempty"`
}

// topLevelToolsUpdatesSnapshot is Rust's TopLevelToolsSnapshot::WithUpdates
// shape (codex-rs/core/src/context/world_state/top_level_tools.rs, #69224):
// the ordinary tool hashes plus optional direct namespace withdrawal
// checkpoints, granular functions.exec hashes, and their helper signatures.
// The exec baseline stays a pointer so an advertised empty catalog serializes
// while an unknown one is omitted.
type topLevelToolsUpdatesSnapshot struct {
	Tools       map[string]string  `json:"tools"`
	Withdrawn   map[string]string  `json:"withdrawn,omitempty"`
	Exec        *map[string]string `json:"exec,omitempty"`
	ExecHelpers *string            `json:"exec_helpers,omitempty"`
}

// TopLevelToolsSnapshot is the decoded comparison state for ordinary tool
// declarations, direct namespace withdrawal checkpoints, and, when WithExec is
// true, granular functions.exec entries.
type TopLevelToolsSnapshot struct {
	Tools       map[string]string
	Withdrawn   map[string]string
	Exec        map[string]string
	ExecHelpers *string
	WithExec    bool
}

// BaseInstructionsSnapshot is the persisted comparison state of the recorded
// base instructions (#51188).
type BaseInstructionsSnapshot struct {
	Window *uint64 `json:"window,omitempty"`
	Hash   string  `json:"hash,omitempty"`
	// Model records the independently tracked model identity for incremental
	// tool windows (#53872). Older snapshots omit it and remain hash-only.
	Model string `json:"model,omitempty"`
}

// DecodeTopLevelToolsSnapshot reads Rust's untagged TopLevelToolsSnapshot:
// either a bare `{name: hash}` map (ToolsOnly) or `{tools, exec}` (WithExec).
// It also accepts the retired Go `{window, hashes}` object, returning its
// recorded window so the caller can keep the old window-replacement rule.
// ok is false when nothing usable was recorded, which callers treat as
// "absent" (a fresh window) or "unknown" (retained history without a typed
// snapshot).
func DecodeTopLevelToolsSnapshot(raw json.RawMessage) (hashes map[string]string, legacyWindow *uint64, ok bool) {
	snapshot, legacyWindow, ok := DecodeTopLevelToolsSnapshotState(raw)
	return snapshot.Tools, legacyWindow, ok
}

// DecodeTopLevelToolsSnapshotState preserves Rust's WithUpdates comparison
// state instead of projecting only its ordinary tools half.
func DecodeTopLevelToolsSnapshotState(raw json.RawMessage) (snapshot TopLevelToolsSnapshot, legacyWindow *uint64, ok bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '{' {
		return TopLevelToolsSnapshot{}, nil, false
	}
	var legacy topLevelToolsLegacySnapshot
	if err := json.Unmarshal(trimmed, &legacy); err == nil && legacy.Window != nil {
		if legacy.Hashes == nil {
			legacy.Hashes = map[string]string{}
		}
		return TopLevelToolsSnapshot{Tools: legacy.Hashes}, legacy.Window, true
	}
	var withUpdates topLevelToolsUpdatesSnapshot
	if err := json.Unmarshal(trimmed, &withUpdates); err == nil && (withUpdates.Tools != nil || withUpdates.Exec != nil || withUpdates.Withdrawn != nil) {
		if withUpdates.Tools == nil {
			withUpdates.Tools = map[string]string{}
		}
		snapshot := TopLevelToolsSnapshot{
			Tools:       withUpdates.Tools,
			Withdrawn:   withUpdates.Withdrawn,
			ExecHelpers: withUpdates.ExecHelpers,
		}
		if withUpdates.Exec != nil {
			snapshot.Exec = *withUpdates.Exec
			if snapshot.Exec == nil {
				snapshot.Exec = map[string]string{}
			}
			snapshot.WithExec = true
		}
		return snapshot, nil, true
	}
	var bare map[string]string
	if err := json.Unmarshal(trimmed, &bare); err != nil {
		return TopLevelToolsSnapshot{}, nil, false
	}
	if bare == nil {
		bare = map[string]string{}
	}
	return TopLevelToolsSnapshot{Tools: bare}, nil, true
}

// DecodeBaseInstructionsSnapshot decodes a persisted base-instruction snapshot.
func DecodeBaseInstructionsSnapshot(raw json.RawMessage) (BaseInstructionsSnapshot, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return BaseInstructionsSnapshot{}, false
	}
	var snapshot BaseInstructionsSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return BaseInstructionsSnapshot{}, false
	}
	if snapshot.Window == nil {
		return BaseInstructionsSnapshot{}, false
	}
	return snapshot, true
}

// TopLevelToolsSnapshotForWindow returns the recorded catalog hashes for a
// specific context window. Rust's snapshot carries no window, so recordedWindow
// (Go's own bookkeeping in Record.Metadata.Extra) decides whether a Rust-shaped
// snapshot still belongs to this window. A snapshot recorded for another window
// is treated as absent: a window replacement (compaction or context reset)
// re-derives the full catalog, so there is nothing to diff against.
func TopLevelToolsSnapshotForWindow(raw json.RawMessage, window uint64, recordedWindow *uint64) (map[string]string, bool) {
	snapshot, ok := TopLevelToolsSnapshotStateForWindow(raw, window, recordedWindow)
	return snapshot.Tools, ok
}

// TopLevelToolsSnapshotStateForWindow applies the context-window guard while
// retaining granular exec hashes and helper signatures.
func TopLevelToolsSnapshotStateForWindow(raw json.RawMessage, window uint64, recordedWindow *uint64) (TopLevelToolsSnapshot, bool) {
	snapshot, legacyWindow, ok := DecodeTopLevelToolsSnapshotState(raw)
	if !ok {
		return TopLevelToolsSnapshot{}, false
	}
	if legacyWindow != nil {
		if *legacyWindow != window {
			return TopLevelToolsSnapshot{}, false
		}
		return snapshot, true
	}
	if recordedWindow != nil {
		if *recordedWindow != window {
			return TopLevelToolsSnapshot{}, false
		}
	}
	return snapshot, true
}

// BaseInstructionsSnapshotForWindow returns the recorded base-instruction hash
// for a specific context window, applying the same window-replacement rule as
// TopLevelToolsSnapshotForWindow (#51188).
func BaseInstructionsSnapshotForWindow(raw json.RawMessage, window uint64) (string, bool) {
	snapshot, ok := DecodeBaseInstructionsSnapshot(raw)
	if !ok || snapshot.Window == nil || *snapshot.Window != window {
		return "", false
	}
	return snapshot.Hash, true
}

// ModelInstructionsSnapshotForWindow returns the recorded model identity and
// base-instruction hash for a specific incremental-tool context window.
func ModelInstructionsSnapshotForWindow(raw json.RawMessage, window uint64) (modelID string, hash string, ok bool) {
	snapshot, ok := DecodeBaseInstructionsSnapshot(raw)
	if !ok || snapshot.Window == nil || *snapshot.Window != window {
		return "", "", false
	}
	return snapshot.Model, snapshot.Hash, true
}

// ModelStateSnapshot is Rust's ModelInstructionsSnapshot::WithInstructions
// branch (codex-rs/core/src/context/world_state/model.rs): the `model` section
// records the model identity together with the base-instruction fragment hash
// inside an incremental-tool window.
type ModelStateSnapshot struct {
	Model        string `json:"model"`
	Instructions string `json:"instructions"`
}

// DecodeModelStateSnapshot reads Rust's untagged ModelInstructionsSnapshot from
// the `model` section: a bare string is ModelOnly, an object with both fields is
// WithInstructions. modelKnown is true for either shape; hasInstructions is
// true only for the object form (the instructions hash is present).
func DecodeModelStateSnapshot(raw json.RawMessage) (modelID string, instructionsHash string, modelKnown bool, hasInstructions bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", "", false, false
	}
	var modelOnly string
	if err := json.Unmarshal(trimmed, &modelOnly); err == nil {
		return strings.TrimSpace(modelOnly), "", strings.TrimSpace(modelOnly) != "", false
	}
	var snapshot ModelStateSnapshot
	if err := json.Unmarshal(trimmed, &snapshot); err != nil {
		return "", "", false, false
	}
	modelID = strings.TrimSpace(snapshot.Model)
	instructionsHash = strings.TrimSpace(snapshot.Instructions)
	if modelID == "" || instructionsHash == "" {
		return modelID, instructionsHash, modelID != "", false
	}
	return modelID, instructionsHash, true, true
}

// EncodeModelStateSnapshot serializes Rust's ModelInstructionsSnapshot::
// WithInstructions branch for the `model` section.
func EncodeModelStateSnapshot(modelID string, instructionsHash string) (json.RawMessage, error) {
	return json.Marshal(ModelStateSnapshot{Model: strings.TrimSpace(modelID), Instructions: instructionsHash})
}

// EncodeTopLevelToolsSnapshot serializes Rust's ToolsOnly snapshot: the bare
// `{name: hash}` catalog map. The context window stays in Record.Metadata.Extra
// because Rust does not persist it in the section.
func EncodeTopLevelToolsSnapshot(hashes map[string]string) (json.RawMessage, error) {
	if hashes == nil {
		hashes = map[string]string{}
	}
	return json.Marshal(hashes)
}

// EncodeTopLevelToolsSnapshotState serializes Rust's TopLevelToolsSnapshot:
// ToolsOnly when there is neither a granular exec baseline nor a direct
// namespace withdrawal checkpoint, otherwise the WithUpdates object (#69224).
func EncodeTopLevelToolsSnapshotState(snapshot TopLevelToolsSnapshot) (json.RawMessage, error) {
	if !snapshot.WithExec && len(snapshot.Withdrawn) == 0 {
		return EncodeTopLevelToolsSnapshot(snapshot.Tools)
	}
	updates := topLevelToolsUpdatesSnapshot{Tools: snapshot.Tools}
	if updates.Tools == nil {
		updates.Tools = map[string]string{}
	}
	if len(snapshot.Withdrawn) > 0 {
		updates.Withdrawn = snapshot.Withdrawn
	}
	if snapshot.WithExec {
		exec := snapshot.Exec
		if exec == nil {
			exec = map[string]string{}
		}
		updates.Exec = &exec
	}
	updates.ExecHelpers = snapshot.ExecHelpers
	return json.Marshal(updates)
}

// EncodeTopLevelToolsExecSnapshot serializes a snapshot that carries the
// granular functions.exec baseline (Rust's WithUpdates variant).
func EncodeTopLevelToolsExecSnapshot(snapshot TopLevelToolsSnapshot) (json.RawMessage, error) {
	snapshot.WithExec = true
	return EncodeTopLevelToolsSnapshotState(snapshot)
}

// EncodeBaseInstructionsSnapshot serializes a base-instruction snapshot.
func EncodeBaseInstructionsSnapshot(window uint64, hash string) (json.RawMessage, error) {
	return json.Marshal(BaseInstructionsSnapshot{Window: &window, Hash: hash})
}

// EncodeModelInstructionsSnapshot serializes a model identity and
// base-instruction hash for an incremental-tool window.
func EncodeModelInstructionsSnapshot(window uint64, modelID string, hash string) (json.RawMessage, error) {
	return json.Marshal(BaseInstructionsSnapshot{
		Window: &window,
		Hash:   hash,
		Model:  strings.TrimSpace(modelID),
	})
}

// TopLevelToolsHashes computes the stable per-declaration hashes of a serialized
// Responses Lite catalog (Rust `TopLevelToolsState::new`). Namespace members are
// hashed by their qualified `namespace.member` name; a namespace header is
// hashed without its members so a member-only change leaves the header stable.
func TopLevelToolsHashes(definitions []any) (map[string]string, error) {
	hashes := map[string]string{}
	insert := func(name string, definition any) error {
		if name == "" {
			return fmt.Errorf("responses lite tool declaration without a name or type")
		}
		if _, exists := hashes[name]; exists {
			return fmt.Errorf("responses lite tool declaration collision: %s", name)
		}
		hashes[name] = worldStateJSONHash(definition)
		return nil
	}
	for _, definition := range definitions {
		name := topLevelDefinitionName(definition)
		if members, ok := topLevelDefinitionMembers(definition); ok {
			for _, member := range members {
				memberName := topLevelDefinitionName(member)
				if err := insert(name+"."+memberName, member); err != nil {
					return nil, err
				}
			}
		}
		header, err := cloneJSONWithoutKey(definition, "tools")
		if err != nil {
			return nil, err
		}
		if err := insert(name, header); err != nil {
			return nil, err
		}
	}
	return hashes, nil
}

// TopLevelToolsUpdates diffs the current catalog against the recorded snapshot
// and returns the snapshot to persist plus the ordered updates to append
// (Rust `TopLevelToolsState::render_diff`). previousKnown is false for a fresh
// window or when only retained history (without a typed snapshot) exists; both
// start a fresh catalog rather than migrating legacy history.
//
// The first update, when present, is the `additional_tools` prefix item holding
// only added or changed declarations. Namespace instruction changes and the
// removal notice follow as developer messages.
func TopLevelToolsUpdates(definitions []any, previous map[string]string, previousKnown bool) (map[string]string, []WorldStateUpdate, error) {
	return TopLevelToolsUpdatesWithMessages(definitions, previous, previousKnown, ResolveIncrementalToolMessages(nil))
}

// TopLevelToolsUpdatesWithMessages is TopLevelToolsUpdates with resolved
// model-catalog notice wording.
func TopLevelToolsUpdatesWithMessages(definitions []any, previous map[string]string, previousKnown bool, messages ResolvedIncrementalToolMessages) (map[string]string, []WorldStateUpdate, error) {
	hashes, updates, _, err := topLevelToolsDiff(definitions, TopLevelToolsSnapshot{Tools: previous}, previousKnown, messages, DirectToolNamespaceUpdates{})
	return hashes, updates, err
}

// DirectToolNamespaceUpdates is the captured-step state for Rust's
// `direct_tool_namespace_updates` feature (#69224): whether withdrawals and
// name-only restorations apply, and which definitions still have a complete
// identical direct declaration in the retained history.
type DirectToolNamespaceUpdates struct {
	Enabled  bool
	Retained []bool
}

// PrepareDirectToolNamespaceUpdates mirrors Rust
// `TopLevelToolsState::prepare_direct_tool_namespace_updates`: it enables the
// feature for this captured step and scans the history once, newest item
// first, to find whether each withdrawn namespace still retains its complete
// direct declaration. baselineKnown is false for a fresh window or while an
// async compaction is pending, so the step sends full definitions.
func PrepareDirectToolNamespaceUpdates(previous TopLevelToolsSnapshot, previousKnown bool, definitions []any, history []any) DirectToolNamespaceUpdates {
	state := DirectToolNamespaceUpdates{Enabled: true}
	if !previousKnown || len(previous.Withdrawn) == 0 {
		return state
	}
	pending := map[string]int{}
	for index, definition := range definitions {
		name := topLevelDefinitionName(definition)
		if _, withdrawn := previous.Withdrawn[name]; withdrawn {
			pending[name] = index
		}
	}
	if len(pending) == 0 {
		return state
	}
	state.Retained = make([]bool, len(definitions))
	for i := len(history) - 1; i >= 0 && len(pending) > 0; i-- {
		item, ok := history[i].(map[string]any)
		if !ok {
			continue
		}
		itemType, _ := item["type"].(string)
		var declarations []any
		isAdditional := false
		switch itemType {
		case "additional_tools":
			declarations, _ = item["tools"].([]any)
			isAdditional = true
		case "tool_search_output":
			declarations, _ = item["tools"].([]any)
		default:
			continue
		}
		for j := len(declarations) - 1; j >= 0; j-- {
			declaration, ok := declarations[j].(map[string]any)
			if !ok {
				continue
			}
			name, _ := declaration["name"].(string)
			index, ok := pending[name]
			if !ok {
				continue
			}
			delete(pending, name)
			state.Retained[index] = isAdditional && sameJSONDefinition(definitions[index], declaration)
		}
	}
	return state
}

// PruneTopLevelToolsWithdrawals mirrors Rust
// `TopLevelToolsState::prune_withdrawals`: after a history rebuild, keep the
// withdrawal checkpoints only for namespaces whose declaration survives in the
// rebuilt history.
func PruneTopLevelToolsWithdrawals(snapshot TopLevelToolsSnapshot, history []any) TopLevelToolsSnapshot {
	if len(snapshot.Withdrawn) == 0 {
		return snapshot
	}
	declared := map[string]struct{}{}
	for _, item := range history {
		object, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if itemType, _ := object["type"].(string); itemType != "additional_tools" {
			continue
		}
		declarations, _ := object["tools"].([]any)
		for _, declaration := range declarations {
			spec, ok := declaration.(map[string]any)
			if !ok {
				continue
			}
			if specType, _ := spec["type"].(string); specType != "namespace" {
				continue
			}
			if name, _ := spec["name"].(string); name != "" {
				declared[name] = struct{}{}
			}
		}
	}
	retained := make(map[string]string, len(declared))
	for name, digest := range snapshot.Withdrawn {
		if _, ok := declared[name]; ok {
			retained[name] = digest
		}
	}
	snapshot.Withdrawn = retained
	return snapshot
}

// topLevelToolsDiff renders added or changed declarations, direct namespace
// notices (#69224), namespace instruction updates, and removal notices for one
// captured step. It returns the current hashes, the ordered updates, and the
// withdrawal checkpoints to persist.
func topLevelToolsDiff(definitions []any, previous TopLevelToolsSnapshot, previousKnown bool, messages ResolvedIncrementalToolMessages, direct DirectToolNamespaceUpdates) (map[string]string, []WorldStateUpdate, map[string]string, error) {
	hashes, err := TopLevelToolsHashes(definitions)
	if err != nil {
		return nil, nil, nil, err
	}
	previousHashes := previous.Tools
	changed := func(name string) bool {
		prior, hadPrior := previousHashes[name]
		current, hasCurrent := hashes[name]
		if hadPrior != hasCurrent {
			return true
		}
		return prior != current
	}
	withdrawn := map[string]string{}
	if direct.Enabled && previousKnown {
		for name, digest := range previous.Withdrawn {
			withdrawn[name] = digest
		}
	}

	namespaceUpdates := []WorldStateUpdate{}
	addedNamespaces := []string{}
	tools := []any{}
	for index, definition := range definitions {
		name := topLevelDefinitionName(definition)
		digest, hadDigest := withdrawn[name]
		delete(withdrawn, name)
		members, isNamespace := topLevelDefinitionMembers(definition)
		if !isNamespace {
			if changed(name) {
				tools = append(tools, definition)
			}
			continue
		}
		byName := index < len(direct.Retained) && direct.Retained[index] && hadDigest && digest == topLevelNamespaceHash(name, hashes)
		changedMembers := make([]any, 0, len(members))
		for _, member := range members {
			if changed(name+"."+topLevelDefinitionName(member)) && !byName {
				changedMembers = append(changedMembers, member)
			}
		}
		if byName {
			addedNamespaces = append(addedNamespaces, name)
			continue
		}
		if len(changedMembers) > 0 {
			namespace, err := cloneJSONWithoutKey(definition, "tools")
			if err != nil {
				return nil, nil, nil, err
			}
			namespace["tools"] = changedMembers
			tools = append(tools, namespace)
			continue
		}
		if changed(name) {
			// A namespace declaration requires a member, so a metadata-only
			// change travels as developer text instead.
			instructions := topLevelDefinitionDescription(definition)
			text := strings.ReplaceAll(messages.NamespaceInstructionsCleared, "{name}", name)
			if instructions != "" {
				text = strings.ReplaceAll(messages.NamespaceInstructionsPrefix, "{name}", name) + instructions
			}
			if text != "" {
				namespaceUpdates = append(namespaceUpdates, WorldStateUpdate{
					Placement: WorldStateMergeable,
					Role:      "developer",
					Text:      text,
					Kind:      ToolCatalogDeveloperInstructionsKind,
				})
			}
		}
	}

	updates := []WorldStateUpdate{}
	if len(tools) > 0 {
		if previousKnown && (toolsContainNamespace(tools) || toolsContainExecDeclaration(tools)) && messages.ToolUpdateHint != "" {
			updates = append(updates, WorldStateUpdate{
				Placement: WorldStatePrefix,
				Role:      "developer",
				Text:      messages.ToolUpdateHint,
				Kind:      ToolCatalogUpdateHintKind,
			})
		}
		updates = append(updates, WorldStateUpdate{
			Placement: WorldStatePrefix,
			Item: map[string]any{
				"type":  "additional_tools",
				"role":  "developer",
				"tools": tools,
			},
		})
	}
	if len(addedNamespaces) > 0 {
		updates = append(updates, WorldStateUpdate{
			Placement: WorldStatePrefix,
			Item:      directToolNamespaceNotice(messages.AddedDirectToolNamespacesHeader, addedNamespaces, DirectNamespacesRestoredKind),
		})
	}
	updates = append(updates, namespaceUpdates...)
	if previousKnown {
		namespaces, removedTools := removedTopLevelDeclarations(previousHashes, hashes)
		if direct.Enabled {
			removed := make([]string, 0, len(namespaces))
			kept := make([]string, 0, len(namespaces))
			for _, name := range namespaces {
				if name == directFunctionNamespace {
					kept = append(kept, name)
					continue
				}
				withdrawn[name] = topLevelNamespaceHash(name, previousHashes)
				removed = append(removed, name)
			}
			namespaces = kept
			if len(removed) > 0 {
				updates = append(updates, WorldStateUpdate{
					Placement: WorldStateStandalone,
					Item:      directToolNamespaceNotice(messages.RemovedDirectToolNamespacesHeader, removed, DirectNamespacesRemovedKind),
				})
			}
		}
		if len(namespaces) > 0 || len(removedTools) > 0 {
			updates = append(updates, WorldStateUpdate{
				Placement: WorldStateStandalone,
				Role:      "developer",
				Text:      RemovedToolsNoticeWithMessages(namespaces, removedTools, messages),
				Kind:      ToolCatalogRemovedDefinitionKind,
			})
		}
	}
	return hashes, updates, withdrawn, nil
}

// directToolNamespaceNotice renders the developer message Rust builds with
// `namespace_notice` (#69224): the wrapped names list annotated with its own
// content item kind.
func directToolNamespaceNotice(header string, names []string, kind string) map[string]any {
	text := "<tools>\n" + header + "\n- " + strings.Join(names, "\n- ") + "\n</tools>"
	return map[string]any{
		"type": "message",
		"role": "developer",
		"content": []any{
			map[string]any{"type": "input_text", "text": text},
		},
		"internal_chat_message_metadata_passthrough": map[string]any{
			"content_item_kinds": []any{kind},
		},
	}
}

// topLevelNamespaceHash mirrors Rust's `namespace_hash`: the header and every
// current member of a direct namespace, even if the last update published only
// a subset.
func topLevelNamespaceHash(name string, hashes map[string]string) string {
	prefix := name + "."
	members := map[string]string{}
	for key, digest := range hashes {
		if strings.HasPrefix(key, prefix) {
			members[key] = digest
		}
	}
	var header any
	if digest, ok := hashes[name]; ok {
		header = digest
	}
	return worldStateJSONHash([]any{header, members})
}

func sameJSONDefinition(left any, right any) bool {
	leftEncoded, leftErr := json.Marshal(left)
	rightEncoded, rightErr := json.Marshal(right)
	if leftErr != nil || rightErr != nil {
		return false
	}
	return bytes.Equal(leftEncoded, rightEncoded)
}

// TopLevelToolsUpdatesForTurn renders the incremental catalog diff for one
// captured step with the direct namespace update state and optional granular
// exec definitions (Rust TopLevelToolsState::render_diff, #69224).
func TopLevelToolsUpdatesForTurn(definitions []any, previous TopLevelToolsSnapshot, previousKnown bool, messages ResolvedIncrementalToolMessages, direct DirectToolNamespaceUpdates, execDefinitions *codemode.ExecDefinitions) (TopLevelToolsSnapshot, []WorldStateUpdate, error) {
	hashes, updates, withdrawn, err := topLevelToolsDiff(definitions, previous, previousKnown, messages, direct)
	if err != nil {
		return TopLevelToolsSnapshot{}, nil, err
	}
	if execDefinitions == nil {
		return TopLevelToolsSnapshot{Tools: hashes, Withdrawn: withdrawn}, updates, nil
	}
	if !execDefinitions.Advertised {
		return TopLevelToolsSnapshot{
			Tools:     hashes,
			Withdrawn: withdrawn,
			Exec:      previous.Exec,
			WithExec:  true,
		}, updates, nil
	}

	if previousKnown {
		updates = withoutExecDeclarationUpdates(updates)
	}
	execHashes := make(map[string]string, len(execDefinitions.Entries))
	for _, entry := range execDefinitions.Entries {
		execHashes[entry.Key] = worldStateJSONHash(entry.Description)
	}
	helperHash := worldStateJSONHash(execDefinitions.HelperSignatures)
	helperUnchanged := previous.ExecHelpers != nil && *previous.ExecHelpers == helperHash

	if previous.WithExec && helperUnchanged {
		changed := make([]codemode.ExecDefinition, 0, len(execDefinitions.Entries))
		for _, entry := range execDefinitions.Entries {
			if previous.Exec[entry.Key] != execHashes[entry.Key] {
				changed = append(changed, entry)
			}
		}
		if len(changed) > 0 {
			updates = append(updates, WorldStateUpdate{
				Placement: WorldStateStandalone,
				Role:      "developer",
				Text:      renderExecDefinitionsUpdate(changed, messages.ExecToolsUpdateHint),
				Kind:      ToolCatalogUpdateHintKind,
			})
		}
	} else if previousKnown {
		reuseExisting := !previous.WithExec && previous.Tools["functions.exec"] != "" && previous.Tools["functions.exec"] == hashes["functions.exec"]
		if !reuseExisting {
			if declaration := execOnlyAdditionalTools(definitions); declaration != nil {
				if messages.ToolUpdateHint != "" && !hasToolCatalogUpdateHint(updates) {
					updates = append(updates, WorldStateUpdate{
						Placement: WorldStatePrefix,
						Role:      "developer",
						Text:      messages.ToolUpdateHint,
						Kind:      ToolCatalogUpdateHintKind,
					})
				}
				updates = append(updates, WorldStateUpdate{
					Placement: WorldStatePrefix,
					Item: map[string]any{
						"type":  "additional_tools",
						"role":  "developer",
						"tools": []any{declaration},
					},
				})
			}
		}
	}

	if previous.WithExec {
		removed := make([]string, 0)
		for key := range previous.Exec {
			if _, ok := execHashes[key]; !ok {
				removed = append(removed, key)
			}
		}
		if len(removed) > 0 {
			sort.Strings(removed)
			text := messages.ExecToolsRemovedHeader
			if text != "" {
				text += "\n"
			}
			text += "- " + strings.Join(removed, "\n- ")
			updates = append(updates, WorldStateUpdate{
				Placement: WorldStateStandalone,
				Role:      "developer",
				Text:      text,
				Kind:      ToolCatalogRemovedDefinitionKind,
			})
		}
	}

	return TopLevelToolsSnapshot{
		Tools:       hashes,
		Withdrawn:   withdrawn,
		Exec:        execHashes,
		ExecHelpers: &helperHash,
		WithExec:    true,
	}, updates, nil
}

// TopLevelToolsUpdatesWithExec applies Rust's granular functions.exec catalog
// state without the direct namespace feature.
func TopLevelToolsUpdatesWithExec(definitions []any, previous TopLevelToolsSnapshot, previousKnown bool, messages ResolvedIncrementalToolMessages, execDefinitions *codemode.ExecDefinitions) (TopLevelToolsSnapshot, []WorldStateUpdate, error) {
	return TopLevelToolsUpdatesForTurn(definitions, previous, previousKnown, messages, DirectToolNamespaceUpdates{}, execDefinitions)
}

func renderExecDefinitionsUpdate(definitions []codemode.ExecDefinition, hint string) string {
	parts := make([]string, 0, len(definitions)+1)
	if hint != "" {
		parts = append(parts, hint)
	}
	parts = append(parts, "## Namespace: functions")
	for _, definition := range definitions {
		parts = append(parts, definition.Description)
	}
	return strings.Join(parts, "\n\n")
}

func hasToolCatalogUpdateHint(updates []WorldStateUpdate) bool {
	for _, update := range updates {
		if update.Kind == ToolCatalogUpdateHintKind {
			return true
		}
	}
	return false
}

func execOnlyAdditionalTools(definitions []any) map[string]any {
	for _, definition := range definitions {
		name := topLevelDefinitionName(definition)
		members, ok := topLevelDefinitionMembers(definition)
		if !ok || name != "functions" {
			continue
		}
		for _, member := range members {
			if topLevelDefinitionName(member) != codeModeExecToolName {
				continue
			}
			namespace, err := cloneJSONWithoutKey(definition, "tools")
			if err != nil {
				return nil
			}
			namespace["tools"] = []any{member}
			return namespace
		}
	}
	return nil
}

func withoutExecDeclarationUpdates(updates []WorldStateUpdate) []WorldStateUpdate {
	out := make([]WorldStateUpdate, 0, len(updates))
	for _, update := range updates {
		if update.Item == nil || update.Item["type"] != "additional_tools" {
			out = append(out, update)
			continue
		}
		tools, ok := update.Item["tools"].([]any)
		if !ok {
			out = append(out, update)
			continue
		}
		filtered := make([]any, 0, len(tools))
		for _, definition := range tools {
			members, namespace := topLevelDefinitionMembers(definition)
			if !namespace || topLevelDefinitionName(definition) != "functions" {
				filtered = append(filtered, definition)
				continue
			}
			kept := make([]any, 0, len(members))
			for _, member := range members {
				if topLevelDefinitionName(member) != codeModeExecToolName {
					kept = append(kept, member)
				}
			}
			if len(kept) > 0 {
				copyNamespace, err := cloneJSONWithoutKey(definition, "tools")
				if err == nil {
					copyNamespace["tools"] = kept
					filtered = append(filtered, copyNamespace)
				}
			}
		}
		if len(filtered) == 0 {
			continue
		}
		item := make(map[string]any, len(update.Item))
		for key, value := range update.Item {
			item[key] = value
		}
		item["tools"] = filtered
		update.Item = item
		out = append(out, update)
	}
	if len(out) > 0 && out[0].Kind == ToolCatalogUpdateHintKind {
		hasAdditional := false
		for _, update := range out {
			if update.Item != nil && update.Item["type"] == "additional_tools" {
				hasAdditional = true
				break
			}
		}
		if !hasAdditional {
			out = out[1:]
		}
	}
	return out
}

// toolsContainExecDeclaration reports whether an incremental batch redeclares
// the Code Mode exec tool. Its declaration embeds the global helper text, so a
// helper signature change must travel with the incremental tools hint even when
// no namespace is declared (Rust #63046).
func toolsContainExecDeclaration(tools []any) bool {
	for _, tool := range tools {
		if _, isNamespace := topLevelDefinitionMembers(tool); isNamespace {
			continue
		}
		if topLevelDefinitionName(tool) == codeModeExecToolName {
			return true
		}
	}
	return false
}

func toolsContainNamespace(tools []any) bool {
	for _, tool := range tools {
		if _, ok := topLevelDefinitionMembers(tool); ok {
			return true
		}
	}
	return false
}

// Per-tool incremental catalog metrics (Rust #54133 `Record per-tool incremental
// update and description size metrics`,
// codex-rs/core/src/context/world_state/top_level_tools.rs
// `record_changed_tool_metrics`, plus the removal counter inside
// `TopLevelToolsState::render_diff`). They sit next to the render step they
// measure - the same structural position `record_changed_tool_metrics` occupies
// relative to `render_diff` - so the emitted catalog and its metrics come from
// one diff and cannot drift apart. The counters and the description-size
// histogram carry the qualified tool name, so a namespace member is identified as
// `namespace.member` exactly like the catalog hashes. The metric names, tags and
// boundaries stay in `codex_go/metrics`, which remains the low-level recorder.
const (
	toolMetricActionTag = "action"
	toolMetricToolTag   = "tool"

	toolMetricActionAdded         = "added"
	toolMetricActionRemoved       = "removed"
	toolMetricActionSchemaChanged = "schema_changed"
)

// RecordChangedToolMetrics records the per-tool metrics of one rendered catalog
// diff (Rust `record_changed_tool_metrics`).
//
// Every added or replaced declaration counts once under its qualified name; a
// replacement also observes its UTF-8 description bytes, and a declaration
// without a description contributes no histogram sample. Every removed
// declaration counts under its qualified name as well, including the members of a
// namespace whose removal notice collapses them, while the removed namespace
// header itself is not counted. The initial catalog of a window and a window
// replacement have no previous state to diff against, so they record nothing
// (Rust records only for `PreviousSectionState::Known`).
//
// Callers pass the same (definitions, previous, hashes) triple they rendered with
// TopLevelToolsUpdates, so the recorded table cannot drift from the emitted
// updates. The recorder is nil-safe.
func RecordChangedToolMetrics(definitions []any, previous map[string]string, previousKnown bool, hashes map[string]string) {
	if !previousKnown {
		return
	}
	changed := func(name string) bool {
		prior, hadPrior := previous[name]
		current, hasCurrent := hashes[name]
		return hadPrior != hasCurrent || prior != current
	}
	for _, definition := range definitions {
		name := topLevelDefinitionName(definition)
		if members, ok := topLevelDefinitionMembers(definition); ok {
			for _, member := range members {
				memberName := name + "." + topLevelDefinitionName(member)
				if changed(memberName) {
					recordChangedToolMetric(memberName, member, previous)
				}
			}
			continue
		}
		if changed(name) {
			recordChangedToolMetric(name, definition, previous)
		}
	}
	for name := range previous {
		if _, stillDeclared := hashes[name]; stillDeclared {
			continue
		}
		if toolMetricNamespaceHeaderRemoved(name, previous) {
			// A removed namespace header travels in the notice's namespace
			// section; only its members are counted.
			continue
		}
		metrics.Counter(metrics.ToolIncrementalUpdatesMetric, 1, map[string]string{
			toolMetricActionTag: toolMetricActionRemoved,
			toolMetricToolTag:   name,
		})
	}
}

// recordChangedToolMetric records one added or replaced declaration.
func recordChangedToolMetric(name string, definition any, previous map[string]string) {
	action := toolMetricActionAdded
	if _, declared := previous[name]; declared {
		action = toolMetricActionSchemaChanged
	}
	metrics.Counter(metrics.ToolIncrementalUpdatesMetric, 1, map[string]string{
		toolMetricActionTag: action,
		toolMetricToolTag:   name,
	})
	if action != toolMetricActionSchemaChanged {
		return
	}
	object, ok := definition.(map[string]any)
	if !ok {
		return
	}
	description, ok := object["description"].(string)
	if !ok {
		return
	}
	metrics.HistogramWithBounds(metrics.ToolSpecDescriptionBytesMetric, len(description), metrics.ToolSpecDescriptionBytesBoundaries, map[string]string{
		toolMetricToolTag: name,
	})
}

// toolMetricNamespaceHeaderRemoved reports whether name is a namespace header
// the current catalog dropped: a previous declaration that still owns qualified
// members but is itself gone.
func toolMetricNamespaceHeaderRemoved(name string, previous map[string]string) bool {
	if _, declared := previous[name]; !declared {
		return false
	}
	prefix := name + "."
	for key := range previous {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// BaseInstructionsUpdate returns the ordered updates for the fixed base
// instructions recorded at the start of an incremental tool window (Rust
// `BaseInstructionsState::render_diff`, #51188): the fragment is emitted only
// when the window has no previous snapshot and the text is non-empty, so later
// turns never repeat it. The returned hash is the snapshot to persist.
func BaseInstructionsUpdate(text string, previousKnown bool) (string, []WorldStateUpdate) {
	hash := BaseInstructionsHash(text)
	if previousKnown || strings.TrimSpace(text) == "" {
		return hash, nil
	}
	return hash, []WorldStateUpdate{{
		Placement: WorldStatePrefix,
		Role:      "developer",
		Text:      text,
		Kind:      BaseInstructionsContentKind,
	}}
}

// ModelInstructionsUpdate returns the update for an incremental-tool window's
// independently tracked model identity and base instructions (#53872). A new
// window records the base instructions as a prefix; an existing window appends
// a model-instructions notice only when the model or instruction hash changed.
// suppressModelChangeAnnouncements omits the model ID while still sending
// changed instructions (Rust #58405). advance reports that the caller must
// persist the returned hash/model snapshot even when no update was emitted, so
// a suppressed model switch is still recognized on later turns.
func ModelInstructionsUpdate(modelID string, text string, previousModel string, previousHash string, previousKnown bool, previousHasInstructions bool, suppressModelChangeAnnouncements bool) (string, []WorldStateUpdate, bool) {
	hash := BaseInstructionsHash(text)
	if !previousKnown {
		if strings.TrimSpace(text) == "" {
			return hash, nil, true
		}
		return hash, []WorldStateUpdate{{
			Placement: WorldStatePrefix,
			Role:      "developer",
			Text:      text,
			Kind:      BaseInstructionsContentKind,
		}}, true
	}
	modelID = strings.TrimSpace(modelID)
	previousModel = strings.TrimSpace(previousModel)
	modelChanged := previousModel != "" && modelID != "" && previousModel != modelID
	// Rust's legacy ModelOnly snapshot refreshes instructions only when the
	// model changes; a WithInstructions snapshot compares the fragment hash.
	instructionsChanged := modelChanged
	if previousHasInstructions {
		instructionsChanged = hash != previousHash
	}
	announceModel := modelChanged && !suppressModelChangeAnnouncements
	if !announceModel && !instructionsChanged {
		return hash, nil, modelChanged
	}
	fragment := contextfrag.ModelInstructionsFragment{}
	if announceModel {
		fragment.Model = modelID
	}
	if instructionsChanged {
		instructions := text
		fragment.Instructions = &instructions
	}
	rendered := contextfrag.Render(fragment)
	if rendered == nil {
		return hash, nil, true
	}
	return hash, []WorldStateUpdate{{
		Placement: WorldStateStandalone,
		Role:      rendered.Role,
		Text:      rendered.Content,
		Kind:      rendered.ContentKind,
	}}, true
}

// BaseInstructionsHash hashes a base-instruction fragment the way Rust's
// `WorldStateHash::from_fragment` does (version tag + length-prefixed role and
// rendered content, SHA-1 in lowercase hex).
func BaseInstructionsHash(text string) string {
	return textWorldStateFragmentHash("developer", text)
}

// TextWorldStateFragmentHash is the exported form of Rust's
// `WorldStateHash::from_fragment` for a single InputText body. Callers pass the
// rendered text (markers included, Rust renders them in the fragment).
func TextWorldStateFragmentHash(role string, text string) string {
	return textWorldStateFragmentHash(role, text)
}

// textWorldStateFragmentHash is the Rust v1 branch of
// `WorldStateHash::from_fragment`: a single InputText body keeps the existing
// text digest so persisted snapshots stay valid.
func textWorldStateFragmentHash(role string, text string) string {
	hasher := sha1.New()
	hasher.Write([]byte("codex-world-state-fragment-v1\x00"))
	hashComponent(hasher, role)
	hashComponent(hasher, text)
	return hex.EncodeToString(hasher.Sum(nil))
}

// TypedWorldStateFragmentHash mirrors Rust's `WorldStateHash::from_fragment`
// for typed world-state content (Rust #54776): a single InputText fragment keeps
// the v1 text hash, while any other content hashes under the v2 domain over the
// role and the serialized content. Rust fragments render exactly one item; Go's
// carrier may emit several, which hash as their serialized array.
func TypedWorldStateFragmentHash(role string, items []eventmap.ContentItem) string {
	if len(items) == 1 && items[0].Kind == eventmap.ContentInputText {
		return textWorldStateFragmentHash(role, items[0].Text)
	}
	hasher := sha1.New()
	hasher.Write([]byte("codex-world-state-fragment-v2\x00"))
	hashComponent(hasher, role)
	content := eventmap.ContentItemsRustJSON(items)
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(content)))
	hasher.Write(length[:])
	hasher.Write(content)
	return hex.EncodeToString(hasher.Sum(nil))
}

// RemovedToolsNotice renders the single removal notice that lists whole
// namespace removals and individual tool removals in separate sections
// (Rust `RemovedTools::body`).
func RemovedToolsNotice(namespaces []string, tools []string) string {
	return RemovedToolsNoticeWithMessages(namespaces, tools, ResolveIncrementalToolMessages(nil))
}

// RemovedToolsNoticeWithMessages renders the removal notice with resolved
// catalog wording.
func RemovedToolsNoticeWithMessages(namespaces []string, tools []string, messages ResolvedIncrementalToolMessages) string {
	sections := []struct {
		header string
		names  []string
	}{
		{messages.RemovedNamespacesHeader, namespaces},
		{messages.RemovedToolsHeader, tools},
	}
	var body strings.Builder
	for _, section := range sections {
		if len(section.names) == 0 {
			continue
		}
		if body.Len() > 0 {
			body.WriteString("\n\n")
		}
		body.WriteString(section.header)
		for _, name := range section.names {
			body.WriteString("\n- ")
			body.WriteString(name)
		}
	}
	return strings.TrimSpace(body.String())
}

// MergeWorldStateUpdates flattens ordered world-state updates into request
// items, mirroring Rust `merge_world_state_updates`: response items keep their
// position, mergeable fragments of one role collapse into a single developer
// message, and standalone fragments keep their own message.
func MergeWorldStateUpdates(updates []WorldStateUpdate) []any {
	items := []any{}
	pending := []WorldStateUpdate{}
	flush := func() {
		if len(pending) == 0 {
			return
		}
		items = append(items, renderedWorldStateMessage(pending))
		pending = nil
	}
	for _, update := range updates {
		if update.Item != nil {
			flush()
			items = append(items, cloneAnyMapDeep(update.Item))
			continue
		}
		if update.Placement != WorldStateMergeable || worldStateUpdateEmpty(update) {
			flush()
			if worldStateUpdateEmpty(update) {
				continue
			}
			items = append(items, renderedWorldStateMessage([]WorldStateUpdate{update}))
			continue
		}
		if len(pending) > 0 && worldStateUpdateRole(pending[0]) != worldStateUpdateRole(update) {
			flush()
		}
		pending = append(pending, update)
	}
	flush()
	return items
}

// worldStateUpdateEmpty reports whether a fragment contribution carries no
// model-visible content at all (Rust skips an empty extension section).
func worldStateUpdateEmpty(update WorldStateUpdate) bool {
	return len(update.ContentItems) == 0 && strings.TrimSpace(update.Text) == ""
}

// worldStateUpdateItems returns the typed items a contribution renders to. A
// plain text contribution keeps the existing single InputText item.
func worldStateUpdateItems(update WorldStateUpdate) []eventmap.ContentItem {
	if len(update.ContentItems) > 0 {
		out := make([]eventmap.ContentItem, 0, len(update.ContentItems))
		for _, item := range update.ContentItems {
			if item.Kind == eventmap.ContentInputText {
				item.Text = strings.Trim(item.Text, "\n")
			}
			out = append(out, item)
		}
		return out
	}
	return []eventmap.ContentItem{{Kind: eventmap.ContentInputText, Text: strings.Trim(update.Text, "\n")}}
}

func worldStateUpdateRole(update WorldStateUpdate) string {
	role := strings.TrimSpace(update.Role)
	if role == "" {
		return "developer"
	}
	return role
}

func renderedWorldStateMessage(updates []WorldStateUpdate) map[string]any {
	content := make([]map[string]any, 0, len(updates))
	kinds := []string{}
	for _, update := range updates {
		items := worldStateUpdateItems(update)
		for _, item := range items {
			content = append(content, item.Wire())
		}
		if kind := strings.TrimSpace(update.Kind); kind != "" {
			for range items {
				kinds = append(kinds, kind)
			}
		}
	}
	item := map[string]any{
		"type":    "message",
		"role":    worldStateUpdateRole(updates[0]),
		"content": content,
	}
	if len(kinds) > 0 {
		item["internal_chat_message_metadata_passthrough"] = map[string]any{
			"content_item_kinds": kinds,
		}
	}
	return item
}

// removedTopLevelDeclarations splits the previous declarations that are gone
// into whole namespaces and individual tools (Rust `render_diff` removal
// computation, #51202). A removed namespace subsumes its members, so the tool
// list carries qualified `namespace.member` names only for members whose
// namespace survives.
func removedTopLevelDeclarations(previous map[string]string, current map[string]string) ([]string, []string) {
	namespaceSet := map[string]struct{}{}
	for key := range previous {
		namespace, _, ok := strings.Cut(key, ".")
		if !ok {
			continue
		}
		if _, declared := previous[namespace]; !declared {
			continue
		}
		if _, stillDeclared := current[namespace]; stillDeclared {
			continue
		}
		namespaceSet[namespace] = struct{}{}
	}
	namespaces := make([]string, 0, len(namespaceSet))
	for namespace := range namespaceSet {
		namespaces = append(namespaces, namespace)
	}
	sort.Strings(namespaces)

	tools := []string{}
	for key := range previous {
		if _, stillDeclared := current[key]; stillDeclared {
			continue
		}
		if _, removed := namespaceSet[key]; removed {
			continue
		}
		if namespace, _, ok := strings.Cut(key, "."); ok {
			if _, removed := namespaceSet[namespace]; removed {
				continue
			}
		}
		tools = append(tools, key)
	}
	sort.Strings(tools)
	return namespaces, tools
}

func topLevelDefinitionName(definition any) string {
	object, ok := definition.(map[string]any)
	if !ok {
		return ""
	}
	if name, ok := object["name"].(string); ok && strings.TrimSpace(name) != "" {
		return name
	}
	if kind, ok := object["type"].(string); ok {
		return kind
	}
	return ""
}

func topLevelDefinitionDescription(definition any) string {
	object, ok := definition.(map[string]any)
	if !ok {
		return ""
	}
	description, _ := object["description"].(string)
	return description
}

func topLevelDefinitionMembers(definition any) ([]any, bool) {
	object, ok := definition.(map[string]any)
	if !ok {
		return nil, false
	}
	members, ok := object["tools"].([]any)
	return members, ok
}

func cloneJSONWithoutKey(definition any, key string) (map[string]any, error) {
	normalized, err := normalizeJSONValue(definition)
	if err != nil {
		return nil, err
	}
	object, ok := normalized.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("responses lite tool declaration is not an object")
	}
	delete(object, key)
	return object, nil
}

func cloneAnyMapDeep(value map[string]any) map[string]any {
	normalized, err := normalizeJSONValue(value)
	if err != nil {
		return value
	}
	object, ok := normalized.(map[string]any)
	if !ok {
		return value
	}
	return object
}

func normalizeJSONValue(value any) (any, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// worldStateJSONHash returns the stable fingerprint Rust computes with
// `WorldStateHash::from_json`: the JSON serialization with every object's keys
// sorted, SHA-1 in lowercase hex. Go's encoding/json already emits object keys
// in sorted order, and HTML escaping is disabled so the bytes match the plain
// JSON Rust hashes.
func worldStateJSONHash(value any) string {
	normalized, err := normalizeJSONValue(value)
	if err != nil {
		normalized = value
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(normalized); err != nil {
		return ""
	}
	encoded := bytes.TrimRight(buffer.Bytes(), "\n")
	sum := sha1.Sum(encoded)
	return hex.EncodeToString(sum[:])
}

// WorldStateJSONHash is the exported form of Rust's `WorldStateHash::from_json`.
func WorldStateJSONHash(value any) string {
	return worldStateJSONHash(value)
}

func hashComponent(hasher interface{ Write([]byte) (int, error) }, value string) {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	var length [8]byte
	size := uint64(len(value))
	for i := 7; i >= 0; i-- {
		length[i] = byte(size)
		size >>= 8
	}
	_, _ = hasher.Write(length[:])
	_, _ = hasher.Write([]byte(value))
}
