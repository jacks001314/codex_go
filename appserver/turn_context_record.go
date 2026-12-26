package appserver

import (
	"encoding/json"
	"strings"
	"time"

	"codex_go/config"
	"codex_go/rollout"
	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/turn"
)

// recordRuntimeTurnContext persists the thread's per-turn context record and
// keeps the recovered previous-turn settings in step.
//
// Rust writes one `TurnContextItem` per real user turn ("so resume/lazy replay
// can recover the latest durable baseline"), carrying the model and the model's
// compaction compatibility hash. Its rollout reconstruction then rebuilds
// `PreviousTurnSettings` from the last record, which is what the previous-model
// compaction decision compares against (#46324). Go previously wrote no such
// record, so a thread had no recorded previous turn at all.
func (r *RuntimeRouter) recordRuntimeTurnContext(threadID string, turnID string, rootTurnID string, runConfig *appTurnRunConfig, record *session.Record) {
	if r == nil || runConfig == nil || strings.TrimSpace(threadID) == "" || strings.TrimSpace(turnID) == "" {
		return
	}
	cwd := ""
	if record != nil {
		cwd = strings.TrimSpace(record.Metadata.CWD)
	}
	turnContext, ok := r.turnContextRecordForRunConfig(turnID, rootTurnID, cwd, runConfig)
	if !ok {
		return
	}
	payload, err := json.Marshal(turnContext)
	if err != nil {
		return
	}
	now := time.Now().UTC()
	_ = r.withRuntimeRollout(threadID, func(recorder *rollout.Recorder) error {
		return recorder.AppendTurnContext(turnContext, now)
	})
	r.setRuntimeTurnContext(threadID, payload)
}

// turnContextRecordForRunConfig builds the durable context baseline for one
// turn. Compaction uses it to persist the replacement model's baseline even
// when a different model produced the summary (Rust #51117).
func (r *RuntimeRouter) turnContextRecordForRunConfig(turnID string, rootTurnID string, cwd string, runConfig *appTurnRunConfig) (rollout.TurnContextRecord, bool) {
	if r == nil || runConfig == nil || strings.TrimSpace(turnID) == "" {
		return rollout.TurnContextRecord{}, false
	}
	turnContext := rollout.TurnContextRecord{
		TurnID: strings.TrimSpace(turnID),
		// Rust #51402: the context record keeps the turn's root lineage so a
		// recovered turn reconstructs its attribution from the model-context
		// record when the `turn_started` wire predates the attribution field.
		RootTurnID:        strings.TrimSpace(rootTurnID),
		CWD:               cwd,
		ApprovalPolicy:    strings.TrimSpace(runConfig.ApprovalPolicy),
		ApprovalsReviewer: strings.TrimSpace(runConfig.ApprovalsReviewer),
		SandboxPolicy:     turnContextSandboxPolicyValue(runConfig, cwd),
		Effort:            strings.TrimSpace(runConfig.ReasoningEffort),
		Model:             strings.TrimSpace(runConfig.Model),
		CompHash:          strings.TrimSpace(r.modelCompHash(runConfig.Model)),
		CollaborationMode: turnContextCollaborationMode(runConfig.CollaborationMode),
		MultiAgentVersion: strings.TrimSpace(runConfig.MultiAgentVersion),
		RealtimeActive:    boolPtrValue(false),
		DisabledPluginIDs: cloneStringSlicePointer(runConfig.DisabledPluginIDs),
		// The selected program is persisted with the model so resume/fork replay
		// rebuilds the model/program pair the turn used (Rust #48224).
		CyberAccessProgram:       strings.TrimSpace(runConfig.CyberAccessProgram),
		DirectOnlyToolNamespaces: cloneStringSlicePointer(runConfig.DirectOnlyToolNamespaces),
		// The active reasoning-summary setting is no longer recorded; the legacy
		// placeholder keeps older readers working (Rust #51492).
		Summary: rollout.TurnContextSummaryPlaceholder,
	}
	if len(runConfig.SandboxPolicyJSON) > 0 && json.Valid(runConfig.SandboxPolicyJSON) {
		var policy any
		if json.Unmarshal(runConfig.SandboxPolicyJSON, &policy) == nil {
			turnContext.SandboxPolicy = policy
		}
	}
	if raw := strings.TrimSpace(runConfig.PermissionProfileJSON); raw != "" && json.Valid([]byte(raw)) {
		turnContext.PermissionProfile = json.RawMessage(raw)
	}
	if strings.TrimSpace(turnContext.Model) == "" {
		return rollout.TurnContextRecord{}, false
	}
	return turnContext, true
}

func directOnlyToolNamespacesForTurn(cfg *config.Config, params *turn.TurnStartParams) []string {
	if params != nil && params.DirectOnlyToolNamespaces != nil {
		return append([]string{}, (*params.DirectOnlyToolNamespaces)...)
	}
	if cfg != nil {
		return cfg.CodeModeDirectOnlyToolNamespaces()
	}
	return nil
}

func cloneStringSlicePointer(values *[]string) *[]string {
	if values == nil {
		return nil
	}
	cloned := append([]string{}, (*values)...)
	return &cloned
}

// modelCompHash returns the model's compaction compatibility hash (Rust
// `ModelInfo::comp_hash`).
func (r *RuntimeRouter) modelCompHash(modelID string) string {
	if r == nil {
		return ""
	}
	info := r.modelInfoForRuntime(strings.TrimSpace(modelID))
	if info == nil {
		return ""
	}
	return strings.TrimSpace(info.CompHash)
}

// setRuntimeTurnContext records the thread's latest turn-context payload.
func (r *RuntimeRouter) setRuntimeTurnContext(threadID string, payload json.RawMessage) {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" || len(payload) == 0 {
		return
	}
	r.turnContextMu.Lock()
	defer r.turnContextMu.Unlock()
	if r.turnContexts == nil {
		r.turnContexts = map[string]json.RawMessage{}
	}
	r.turnContexts[threadID] = append(json.RawMessage(nil), payload...)
}

// runtimePreviousTurnSettings returns the model, compaction compatibility hash
// and cyber access program recorded by the thread's previous turn (Rust
// `sess.previous_turn_settings()`).
//
// A live thread answers from the payload recorded when its last turn started; a
// thread that has not run yet in this process is seeded from the
// rollout-reconstructed record, so a resumed thread compares against the model
// its rollout was recorded with. ok is false when no turn context is known,
// which matches Rust returning `None` for a brand-new thread.
func (r *RuntimeRouter) runtimePreviousTurnSettings(threadID string, record *session.Record) (string, string, string, bool) {
	turnContext, ok := r.runtimePreviousTurnContext(threadID, record)
	if !ok {
		return "", "", "", false
	}
	return strings.TrimSpace(turnContext.Model), strings.TrimSpace(turnContext.CompHash), strings.TrimSpace(turnContext.CyberAccessProgram), true
}

// runtimePreviousTurnContext returns the decoded context of the thread's last
// turn, seeding it from the persisted record when this process has not started
// a turn yet.
func (r *RuntimeRouter) runtimePreviousTurnContext(threadID string, record *session.Record) (rollout.TurnContextRecord, bool) {
	threadID = strings.TrimSpace(threadID)
	if r == nil || threadID == "" {
		return rollout.TurnContextRecord{}, false
	}
	r.turnContextMu.Lock()
	raw := r.turnContexts[threadID]
	if len(raw) == 0 && record != nil && len(record.Metadata.TurnContext) > 0 {
		raw = append(json.RawMessage(nil), record.Metadata.TurnContext...)
		if r.turnContexts == nil {
			r.turnContexts = map[string]json.RawMessage{}
		}
		r.turnContexts[threadID] = raw
	}
	r.turnContextMu.Unlock()
	if len(raw) == 0 {
		return rollout.TurnContextRecord{}, false
	}
	var turnContext rollout.TurnContextRecord
	if err := json.Unmarshal(raw, &turnContext); err != nil || strings.TrimSpace(turnContext.Model) == "" {
		return rollout.TurnContextRecord{}, false
	}
	return turnContext, true
}

// threadRecordReasoningEffort returns the effort recorded by the thread's most
// recent turn context. Rust #51884 reports the forked thread's effective
// reasoning effort from the inherited configuration snapshot.
func threadRecordReasoningEffort(record *session.Record) string {
	if record == nil || len(record.Metadata.TurnContext) == 0 {
		return ""
	}
	var turnContext rollout.TurnContextRecord
	if err := json.Unmarshal(record.Metadata.TurnContext, &turnContext); err != nil {
		return ""
	}
	return strings.TrimSpace(turnContext.Effort)
}

// turnContextCollaborationMode persists the effective collaboration mode for the
// turn. Rust passes None for standalone compaction turns, so an empty/unknown
// kind omits the field rather than fabricating a mode.
func turnContextCollaborationMode(kind string) json.RawMessage {
	kind = strings.TrimSpace(kind)
	if kind == "" || strings.EqualFold(kind, "none") {
		return nil
	}
	return nil
}

// canonicalSandboxPolicyValue converts a Go sandbox policy into the
// kebab-case/snake_case wire shape Rust's SandboxPolicy uses on rollout
// turn_context and other internal persistence records.
func canonicalSandboxPolicyValue(policy *sandbox.SandboxPolicy) any {
	if policy == nil {
		return map[string]any{"type": "read-only"}
	}
	switch policy.Kind {
	case sandbox.SandboxDangerFullAccess:
		return map[string]any{"type": "danger-full-access"}
	case sandbox.SandboxReadOnly:
		out := map[string]any{"type": "read-only"}
		if policy.NetworkAccess {
			out["network_access"] = true
		}
		return out
	case sandbox.SandboxModeExternalSandbox:
		network := policy.ExternalNetwork
		if network == "" {
			network = sandbox.NetworkRestricted
		}
		return map[string]any{"type": "external-sandbox", "network_access": string(network)}
	default:
		out := map[string]any{
			"type":                   "workspace-write",
			"network_access":         policy.NetworkAccess,
			"exclude_tmpdir_env_var": policy.ExcludeTmpdirEnvVar,
			"exclude_slash_tmp":      policy.ExcludeSlashTmp,
		}
		if len(policy.WritableRoots) > 0 {
			out["writable_roots"] = append([]string(nil), policy.WritableRoots...)
		}
		return out
	}
}

// turnContextSandboxPolicyValue returns the canonical legacy sandbox policy
// object Rust persists on TurnContextItem. The telemetry string on
// runConfig.SandboxPolicy uses underscores and is not a valid wire policy.
func turnContextSandboxPolicyValue(runConfig *appTurnRunConfig, cwd string) any {
	if runConfig == nil {
		return map[string]any{"type": "read-only"}
	}
	if len(runConfig.SandboxPolicyJSON) > 0 {
		var policy any
		if err := json.Unmarshal(runConfig.SandboxPolicyJSON, &policy); err == nil && policy != nil {
			return policy
		}
	}
	policy := sandbox.NewReadOnlyPolicy()
	switch strings.TrimSpace(runConfig.SandboxPolicy) {
	case "full_access", "danger-full-access":
		policy = sandbox.NewDangerFullAccessPolicy()
	case "external_sandbox", "external-sandbox":
		network := sandbox.NetworkRestricted
		if runConfig.SandboxNetworkAccess {
			network = sandbox.NetworkEnabled
		}
		policy = sandbox.NewExternalSandboxPolicy(network)
	case "workspace_write", "workspace-write":
		policy = sandbox.NewWorkspaceWritePolicy()
		policy.NetworkAccess = runConfig.SandboxNetworkAccess
	default:
		policy.NetworkAccess = runConfig.SandboxNetworkAccess
	}
	_ = cwd
	return canonicalSandboxPolicyValue(policy)
}

// turnContextSandboxPolicyJSON returns the canonical JSON object for a turn
// permission profile, or nil when no profile was resolved.
func turnContextSandboxPolicyJSON(resolution *config.SandboxPermissionProfileResolution) json.RawMessage {
	if resolution == nil || resolution.Profile == nil {
		return nil
	}
	policy := resolution.Profile.LegacySandboxPolicy()
	if policy == nil {
		return nil
	}
	raw, err := json.Marshal(canonicalSandboxPolicyValue(policy))
	if err != nil || !json.Valid(raw) {
		return nil
	}
	return raw
}

// disabledPluginIDsPointer preserves an observed empty plugin selection.
func disabledPluginIDsPointer(values []string) *[]string {
	copied := append([]string{}, values...)
	return &copied
}

// boolPtrValue returns a pointer to value.
func boolPtrValue(value bool) *bool {
	return &value
}
