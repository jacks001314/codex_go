package appserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"codex_go/agent"
	"codex_go/config"
	"codex_go/model"
	"codex_go/prompt"
	"codex_go/session"
	"codex_go/turn"
	"codex_go/utils"
)

// This file ports the multi-agent world-state sections of
// codex-rs/core/src/context/world_state/multi_agent_mode.rs,
// .../multi_agent_usage_hint.rs and core/src/session/multi_agents.rs.
//
// `multi_agent_usage_hint` persists Rust's `WorldStateHash` of the resolved
// `MultiAgentRoleInstructions` fragment, and `multi_agent_mode` persists
// `MultiAgentModeState` (`{mode, usage_hint_hash?}`). Configured role text is
// emitted verbatim; catalog/bundled text is composed with the shared runtime
// guidance and only catalog text carries `<multi_agent_role>` markers.

const (
	multiAgentModeSectionID        = "multi_agent_mode"
	multiAgentUsageHintSectionID   = "multi_agent_usage_hint"
	multiAgentModeOpenMarker       = "<multi_agent_mode>"
	multiAgentModeCloseMarker      = "</multi_agent_mode>"
	multiAgentRoleOpenMarker       = "<multi_agent_role>"
	multiAgentRoleCloseMarker      = "</multi_agent_role>"
	multiAgentRoleInstructionsKind = "multi_agent.role_instructions"
	multiAgentUsageHintKind        = "multi_agent.usage_hint"
	multiAgentModeInstructionsKind = "multi_agent.mode_instructions"
	multiAgentModeMaxTokens        = 400
	// hostedMultiAgentSkillGuidance is Rust's HOSTED_MULTI_AGENT_SKILL_GUIDANCE
	// (core/src/session/multi_agents.rs), used when native collaboration tools
	// are disabled.
	hostedMultiAgentSkillGuidance = "Before calling any multi-agent tool, read the full multi-agent skill using its listed package locator. Skip the read only if the full skill text is already in your current context. If the read fails, make note of the blocker."
)

// multiAgentRoleInstructions is Rust's MultiAgentRoleInstructions.
type multiAgentRoleInstructions struct {
	Text       string
	Configured bool
}

// render applies the fragment markers Rust's `ContextualUserFragment::render`
// adds. Rust #62842 renders bundled, catalog and configured role guidance with
// the same markers and keeps configured text that is already tagged.
func (role multiAgentRoleInstructions) render() string {
	if role.Configured && multiAgentRoleMatchesText(role.Text) {
		return role.Text
	}
	return multiAgentRoleOpenMarker + role.Text + multiAgentRoleCloseMarker
}

// multiAgentRoleMatchesText mirrors ContextualUserFragment::matches_text: the
// text starts and ends with the fragment's markers, ignoring surrounding
// whitespace and ASCII case.
func multiAgentRoleMatchesText(text string) bool {
	trimmed := strings.TrimLeft(text, " \t\r\n")
	if len(trimmed) < len(multiAgentRoleOpenMarker) || !strings.EqualFold(trimmed[:len(multiAgentRoleOpenMarker)], multiAgentRoleOpenMarker) {
		return false
	}
	trimmed = strings.TrimRight(trimmed, " \t\r\n")
	if len(trimmed) < len(multiAgentRoleCloseMarker) {
		return false
	}
	return strings.EqualFold(trimmed[len(trimmed)-len(multiAgentRoleCloseMarker):], multiAgentRoleCloseMarker)
}

func (role multiAgentRoleInstructions) fingerprint() string {
	return session.TextWorldStateFragmentHash("developer", role.render())
}

// composeMultiAgentRoleBody mirrors the `Composed` branch of Rust's
// MultiAgentRoleInstructions::body. Rust's V2 bundled role strings end with a
// newline while the V3 bases do not, and Rust #64750 selects a shorter shared
// hint for V3, so the separator between the base and the shared text follows the
// agent tree's version.
func composeMultiAgentRoleBody(base string, version agent.MultiAgentVersion, omitUpdatePlan bool, maxConcurrency int, waitEnabled, exposeOverrides, toolsInCodeMode bool) string {
	if omitUpdatePlan {
		base = prompt.WithoutUpdatePlanInstructions(base)
	}
	_, shared := agent.MultiAgentRoleHints(version, false)
	var body strings.Builder
	body.WriteString(base)
	body.WriteString("\n")
	// Rust #69316: only V2 trees without code-mode collaboration tools get the
	// direct-call warning ahead of the shared directory guidance.
	if version != agent.VersionV3 && !toolsInCodeMode {
		body.WriteString(agent.MultiAgentDirectOnlyUsageHint)
	}
	body.WriteString(shared)
	body.WriteString("\n")
	body.WriteString("\n")
	if waitEnabled {
		body.WriteString(agent.MultiAgentV2WaitAgentUsageHint)
		body.WriteString("\n\n")
	}
	body.WriteString(multiAgentConcurrencyGuidance(maxConcurrency))
	if exposeOverrides {
		body.WriteString("\n\n")
		body.WriteString(agent.MultiAgentV2ModelOverrideUsageHint)
	}
	return body.String()
}

// multiAgentConcurrencyGuidance is Rust's concurrency_guidance text, shared by
// the composed role body and the concurrency-only role used when native
// collaboration tools are disabled (Rust #62864).
func multiAgentConcurrencyGuidance(maxConcurrency int) string {
	if maxConcurrency < 1 {
		maxConcurrency = 1
	}
	return fmt.Sprintf("There are %d available concurrency slots, meaning that up to %d agents can be active at once, including you.", maxConcurrency, maxConcurrency)
}

// rustBundledMultiAgentRole restores the trailing newline of Rust's raw-string
// bundled role constants.
func rustBundledMultiAgentRole(base string) string {
	if base == agent.MultiAgentV2RootUsageHint || base == agent.MultiAgentV2SubagentUsageHint {
		return base + "\n"
	}
	return base
}

// resolveMultiAgentRoleInstructions ports `resolve_usage_hints` for one role:
// configured text wins and is verbatim; otherwise catalog text (or the bundled
// default) is composed, and disabled native tools suppress the bundled hint.
func resolveMultiAgentRoleInstructions(configured *string, catalog *string, bundled string, version agent.MultiAgentVersion, v2 *config.MultiAgentV2Config, omitUpdatePlan bool, toolsInCodeMode bool) (multiAgentRoleInstructions, bool) {
	if configured != nil {
		if *configured == "" {
			return multiAgentRoleInstructions{}, false
		}
		return multiAgentRoleInstructions{Text: *configured, Configured: true}, true
	}
	base := ""
	if catalog != nil {
		base = *catalog
	} else {
		base = rustBundledMultiAgentRole(bundled)
	}
	if base == "" {
		return multiAgentRoleInstructions{}, false
	}
	maxConcurrency, waitEnabled, exposeOverrides := 1, true, false
	if v2 != nil {
		maxConcurrency = v2.MaxConcurrentThreadsPerSession
		waitEnabled = v2.WaitAgentEnabled
		exposeOverrides = v2.ExposeSpawnAgentModelOverrides
	}
	if v2 != nil && v2.DisableNativeTools {
		// Rust #62864: with the native collaboration tools hidden, the default
		// role guidance keeps only the concurrency slot count so hosted roles
		// still describe their admission limit. An explicit role override still
		// wins, and empty role text still suppresses the guidance.
		return multiAgentRoleInstructions{
			Text: multiAgentConcurrencyGuidance(maxConcurrency),
		}, true
	}
	return multiAgentRoleInstructions{
		Text: composeMultiAgentRoleBody(base, version, omitUpdatePlan, maxConcurrency, waitEnabled, exposeOverrides, toolsInCodeMode),
	}, true
}

// multiAgentModeValue is the wire form of Rust's MultiAgentMode.
type multiAgentModeValue struct {
	Kind string // "none", "explicitRequestOnly", "proactive", "custom"
	Text string
}

func (mode multiAgentModeValue) rawMessage() json.RawMessage {
	switch mode.Kind {
	case "explicitRequestOnly", "proactive":
		encoded, _ := json.Marshal(mode.Kind)
		return encoded
	case "custom":
		encoded, _ := json.Marshal(map[string]string{"custom": mode.Text})
		return encoded
	default:
		return json.RawMessage("null")
	}
}

func (mode multiAgentModeValue) instructionsBody() string {
	switch mode.Kind {
	case "custom":
		return mode.Text
	case "proactive":
		return proactiveMultiAgentModeText
	case "explicitRequestOnly":
		return explicitRequestOnlyMultiAgentModeText
	default:
		return ""
	}
}

// multiAgentModeSnapshot is Rust's MultiAgentModeState serde shape. `mode` is
// always present (null when multi-agent is inactive) and `usage_hint_hash` is
// omitted when no usage hint exists.
type multiAgentModeSnapshot struct {
	Mode          json.RawMessage `json:"mode"`
	UsageHintHash string          `json:"usage_hint_hash,omitempty"`
}

type decodedMultiAgentMode struct {
	Kind          string
	Text          string
	UsageHintHash string
	State         worldStatePrevious
}

type worldStatePrevious int

const (
	worldStateAbsent worldStatePrevious = iota
	worldStateUnknown
	worldStateKnown
)

// decodeMultiAgentModeSnapshot reads the Rust shape and the retired Go
// `{mode:"custom", text:"…"}` shape.
func decodeMultiAgentModeSnapshot(raw json.RawMessage) decodedMultiAgentMode {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return decodedMultiAgentMode{State: worldStateAbsent}
	}
	var bare string
	if err := json.Unmarshal(trimmed, &bare); err == nil {
		return decodedMultiAgentMode{Kind: strings.TrimSpace(bare), State: worldStateKnown}
	}
	var legacy struct {
		Mode          json.RawMessage `json:"mode"`
		Text          string          `json:"text"`
		UsageHintHash string          `json:"usage_hint_hash"`
	}
	if err := json.Unmarshal(trimmed, &legacy); err != nil {
		return decodedMultiAgentMode{State: worldStateUnknown}
	}
	decoded := decodedMultiAgentMode{UsageHintHash: strings.TrimSpace(legacy.UsageHintHash), State: worldStateKnown}
	mode := bytes.TrimSpace(legacy.Mode)
	if len(mode) == 0 || bytes.Equal(mode, []byte("null")) {
		decoded.Kind = "none"
		return decoded
	}
	var modeID string
	if err := json.Unmarshal(mode, &modeID); err == nil {
		decoded.Kind = strings.TrimSpace(modeID)
		// The retired Go snapshot stored custom mode text in a sibling field.
		if decoded.Kind == "custom" {
			decoded.Text = legacy.Text
		}
		return decoded
	}
	var custom struct {
		Custom *string `json:"custom"`
	}
	if err := json.Unmarshal(mode, &custom); err == nil && custom.Custom != nil {
		decoded.Kind = "custom"
		decoded.Text = *custom.Custom
		return decoded
	}
	decoded.Kind = "none"
	return decoded
}

// decodeMultiAgentUsageHintSnapshot reads Rust's `WorldStateHash` snapshot. The
// retired Go section stored the rendered hint text, which simply never matches
// the new fingerprint and is rewritten on the next step.
func decodeMultiAgentUsageHintSnapshot(raw json.RawMessage) (string, worldStatePrevious) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", worldStateAbsent
	}
	var fingerprint string
	if err := json.Unmarshal(trimmed, &fingerprint); err != nil {
		return "", worldStateUnknown
	}
	return strings.TrimSpace(fingerprint), worldStateKnown
}

// multiAgentUsageHintForStep resolves the role instructions for the sampling
// step (Rust `session::multi_agents::usage_hint_text` + `resolve_usage_hints`).
func (r *RuntimeRouter) multiAgentUsageHintForStep(record *session.Record, cfg *config.Config, info *model.ModelInfo, v2 *config.MultiAgentV2Config, version agent.MultiAgentVersion) (multiAgentRoleInstructions, bool) {
	if r == nil || record == nil || cfg == nil || v2 == nil {
		return multiAgentRoleInstructions{}, false
	}
	isSubagent := strings.TrimSpace(record.Metadata.AgentPath) != "" || record.Metadata.AgentDepth > 0
	// Rust #64750 resolves the role text for the tree's version, so a V3 tree
	// never inherits V2 catalog roles and its bundled bases name the V3 tools.
	rootCatalogHintText, subagentCatalogHintText := r.multiAgentCatalogRoleInstructionsForVersion(cfg, info, version)
	omitUpdatePlan := !cfg.UpdatePlanEnabled() && rootCatalogHintText == nil && subagentCatalogHintText == nil
	// Rust #69316: the V2 direct-only warning follows the step's model setting
	// and falls back to the session's non_code_mode_only configuration.
	toolsInCodeMode := turn.MultiAgentToolsInCodeMode(info, v2.NonCodeModeOnly)
	bundled, _ := agent.MultiAgentRoleHints(version, isSubagent)
	if isSubagent {
		return resolveMultiAgentRoleInstructions(v2.SubagentUsageHintText, subagentCatalogHintText, bundled, version, v2, omitUpdatePlan, toolsInCodeMode)
	}
	return resolveMultiAgentRoleInstructions(v2.RootAgentUsageHintText, rootCatalogHintText, bundled, version, v2, omitUpdatePlan, toolsInCodeMode)
}

func truncateMultiAgentModeText(text string) string {
	return utils.TruncateText(text, utils.TokensPolicy(multiAgentModeMaxTokens))
}

// withHostedMultiAgentSkillGuidance keeps Rust #65551's hosted multi-agent skill
// instruction when a custom mode hint replaces the built-in policy: with native
// tools disabled the guidance is appended unless the hint already carries it, so
// an empty override still suppresses the delegation policy but keeps the skill
// read. Composed non-empty text separates the guidance with a blank line.
func withHostedMultiAgentSkillGuidance(text string, disableNativeTools bool) string {
	if !disableNativeTools || strings.Contains(text, hostedMultiAgentSkillGuidance) {
		return text
	}
	separator := "\n\n"
	if text == "" {
		separator = "\n"
	}
	return text + separator + hostedMultiAgentSkillGuidance + "\n"
}

// effectiveMultiAgentMode ports Rust `session::multi_agents::effective_multi_agent_mode`.
// The deprecated Go `multiAgentMode` turn parameter still selects the builtin
// policy when present; otherwise Ultra effort enables proactive delegation.
func (r *RuntimeRouter) effectiveMultiAgentMode(record *session.Record, params *turn.TurnStartParams, info *model.ModelInfo, cfg *config.Config, v2 *config.MultiAgentV2Config) multiAgentModeValue {
	if v2 == nil {
		return multiAgentModeValue{Kind: "none"}
	}
	modelMessages := (*model.MultiAgentMessages)(nil)
	if !v2.DisableNativeTools && info != nil && info.ModelMessages != nil {
		modelMessages = info.ModelMessages.MultiAgent
	}
	hint := v2.MultiAgentModeHintText
	if hint == nil && modelMessages != nil && modelMessages.Mode != nil {
		hint = modelMessages.Mode.HintText
	}
	if hint != nil {
		return multiAgentModeValue{Kind: "custom", Text: truncateMultiAgentModeText(withHostedMultiAgentSkillGuidance(*hint, v2.DisableNativeTools))}
	}
	explicitOverride := ""
	if params != nil && params.MultiAgentMode != nil {
		candidate := strings.TrimSpace(*params.MultiAgentMode)
		if candidate == string(MultiAgentModeProactive) || candidate == string(MultiAgentModeExplicitRequestOnly) {
			explicitOverride = candidate
		}
	}
	proactive := explicitOverride == string(MultiAgentModeProactive)
	if explicitOverride == "" && cfg != nil && params != nil && strings.TrimSpace(appReasoningEffortForTurn(cfg, params)) == "ultra" {
		proactive = true
	}
	if v2.DisableNativeTools {
		policy := explicitRequestOnlyMultiAgentModeText
		if proactive {
			policy = proactiveMultiAgentModeText
		}
		policy = strings.ReplaceAll(policy, "collaboration tools", "multi-agent tools")
		return multiAgentModeValue{Kind: "custom", Text: truncateMultiAgentModeText(withHostedMultiAgentSkillGuidance("\n"+policy, true))}
	}
	if modelMessages != nil && modelMessages.Mode != nil {
		if proactive && modelMessages.Mode.Proactive != nil {
			return multiAgentModeValue{Kind: "custom", Text: truncateMultiAgentModeText(withHostedMultiAgentSkillGuidance(*modelMessages.Mode.Proactive, v2.DisableNativeTools))}
		}
		if !proactive && modelMessages.Mode.Explicit != nil {
			return multiAgentModeValue{Kind: "custom", Text: truncateMultiAgentModeText(withHostedMultiAgentSkillGuidance(*modelMessages.Mode.Explicit, v2.DisableNativeTools))}
		}
	}
	if proactive {
		return multiAgentModeValue{Kind: "proactive"}
	}
	return multiAgentModeValue{Kind: "explicitRequestOnly"}
}
