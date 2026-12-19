package agent

import (
	"fmt"
	"strings"

	"codex_go/prompt"
)

// Multi-agent V2 usage hints. The text mirrors Rust's
// DEFAULT_MULTI_AGENT_V2_ROOT_AGENT_USAGE_HINT_TEXT /
// DEFAULT_MULTI_AGENT_V2_SUBAGENT_USAGE_HINT_TEXT and the shared/wait/model
// fragments composed by `default_multi_agent_v2_usage_hint_text`
// (codex-rs/core/src/config/mod.rs). Both the exec runner and the app-server
// world state render these so V2 sessions see the same collaboration contract.
const (
	MultiAgentV2RootUsageHint = "You are `/root`, the primary agent in a team of agents collaborating to fulfill the user's goals.\n\n" +
		"At the start of your turn, you are the active agent.\n" +
		"You can spawn sub-agents to handle subtasks, and those sub-agents can spawn their own sub-agents.\n" +
		"All agents in the team, including the agents that you can assign tasks to, are equally intelligent and capable, and have access to the same set of tools.\n\n" +
		"You can use `spawn_agent` to create a new agent, `followup_task` to give an existing agent a new task and trigger a turn, and `send_message` to pass a message to a running agent without triggering a turn.\n" +
		"Child agents can also spawn their own sub-agents.\n" +
		"You can decide how much context you want to propagate to your sub-agents with the `fork_turns` parameter.\n\n" +
		"You will receive messages in the analysis channel in the form:\n" +
		"```\nMessage Type: MESSAGE | FINAL_ANSWER\nTask name: <recipient>\nSender: <author>\nPayload:\n<payload text>\n```\n" +
		"They may be addressed as to=/root"

	MultiAgentV2SubagentUsageHint = "You are an agent in a team of agents collaborating to complete a task.\n\n" +
		"You can spawn sub-agents to handle subtasks, and those sub-agents can spawn their own sub-agents. All agents in the team, including the agents that you can assign tasks to, are equally intelligent and capable, and have access to the same set of tools.\n\n" +
		"You can use `spawn_agent` to create a new agent, `followup_task` to give an existing agent a new task and trigger a turn, and `send_message` to pass a message to a running agent.\n" +
		"Child agents can also spawn their own sub-agents.\n\n" +
		"When you provide a response in the final channel, that content is immediately delivered back to your parent agent.\n\n" +
		"You will receive messages in the analysis channel in the form:\n" +
		"```\nMessage Type: NEW_TASK | MESSAGE | FINAL_ANSWER\nTask name: <recipient>\nSender: <author>\nPayload:\n<payload text>\n```\n" +
		"You may also see them addressed as to=/root/..., which indicates your identity is /root/..."

	// MultiAgentDirectOnlyUsageHint is Rust's DIRECT_ONLY_USAGE_HINT (#69316):
	// V2 collaboration tools are absent from the functions.exec tools.*
	// namespace, so the model must call them directly. The hint is composed
	// only when the selected model cannot use collaboration tools in code mode.
	MultiAgentDirectOnlyUsageHint = "Note that collaboration tools cannot be called from inside `functions.exec`. Call `spawn_agent`, `send_message`, `followup_task`, `wait_agent`, `interrupt_agent`, and `list_agents` only as direct tool calls using the recipient shown in their tool definitions, such as `to=functions.collaboration.spawn_agent`, since they are intentionally absent from the `functions.exec` `tools.*` namespace. Available tools in `functions.exec` are explicitly described with a `tools` namespace in the developer message.\n\n"

	MultiAgentV2SharedUsageHint = "All agents share the same directory. In detail:\n" +
		"- All agents have access to the same container and filesystem as you.\n" +
		"- All agents use the same current working directory.\n" +
		"- As a result, edits made by one agent are immediately visible to all other agents."

	MultiAgentV2WaitAgentUsageHint = "When calling `wait_agent`, prefer longer waits (minutes) to avoid busy polling."

	// MultiAgentV2HostedToolsUsageHint is the guidance rendered when native
	// tools are disabled (Rust #60011). It replaces the bundled role text rather
	// than sitting next to it: the identity paragraphs describe native
	// collaboration calls that this session cannot make.
	MultiAgentV2HostedToolsUsageHint = "Native tool calls are disabled for this session, so the multi-agent collaboration tools are not available as native functions. " +
		"Do not call `spawn_agent`, `followup_task`, `send_message`, `wait_agent`, `interrupt_agent`, or `list_agents` directly. " +
		"Use the hosted tools this session exposes instead: they are listed with the session's tool definitions, they carry the same task names and message payloads described in the messages you receive, and they are the only supported way to delegate, message, wait on, or inspect another agent here."

	MultiAgentV2ModelOverrideUsageHint = "Full-history forks (`fork_turns` omitted or `\"all\"`) inherit the parent model and reasoning effort and do not accept overrides. Only set `model` or `reasoning_effort` when explicitly requested by the user, applicable `AGENTS.md` instructions, or skill instructions; when doing so, set `fork_turns` to `\"none\"`."

	MultiAgentV2ExplicitRequestOnlyModeHint = "Any earlier instruction enabling proactive multi-agent delegation no longer applies. Do not spawn sub-agents unless the user or applicable AGENTS.md/skill instructions explicitly ask for sub-agents, delegation, or parallel agent work."

	// MultiAgentV3RootUsageHint and MultiAgentV3SubagentUsageHint are Rust
	// #64750's V3 role bases (`ResolvedMultiAgentMessages::for_roles`): the V3
	// tree has no followup_task, so the identity text names send_message as the
	// way to give a worker more input.
	// Rust #65076: V3 workers report results explicitly, so the parent never
	// receives a worker's final answer unless the worker sends it.
	MultiAgentV3RootUsageHint     = "You are `/root`. Use `spawn_agent` to delegate work. Use `send_message` to give a worker more input, including after it stops. Workers report results through messages. Use `stop_agent` to stop a worker when its work is no longer needed."
	MultiAgentV3SubagentUsageHint = "You are a worker. Use `send_message` to communicate with your parent or other workers. Your parent does not automatically receive your final answer. Send your result to your parent with `send_message`. Call `stop_agent` with your own canonical path when done to release your slot. A later message resumes your conversation."

	// MultiAgentV3SharedUsageHint replaces the V2 functions.exec guidance for a
	// V3 tree (Rust #64750 keeps the shared-directory contract in one line).
	MultiAgentV3SharedUsageHint = "Agents share the working directory and can see each other's edits."

	MultiAgentV2ProactiveModeHint = "Proactive multi-agent delegation is active. Any earlier developer instruction requiring an explicit user request before spawning sub-agents no longer applies. This mode remains active until a later multi-agent mode developer message changes it. User requests override this hint.\n\nIf at any point you can parallelize work by delegating tasks to another agent (no matter if you are root or subagent), you should do so using collaboration tools if it could save time or improve quality."
)

// MultiAgentV2UsageHintOptions controls the rendered multi-agent V2 usage hint.
type MultiAgentV2UsageHintOptions struct {
	IsSubagent                     bool
	MaxConcurrency                 int
	WaitAgentEnabled               bool
	ExposeSpawnAgentModelOverrides bool
	RootUsageHintText              *string
	SubagentUsageHintText          *string
	// OmitUpdatePlanInstructions removes bundled planning-tool guidance from the
	// resolved role text (Rust #41744). The caller sets it only when update_plan
	// is disabled and no custom model catalog owns the instructions.
	OmitUpdatePlanInstructions bool
	// Catalog role instructions from the model's multi_agent messages
	// (Rust #38619). Configured text takes precedence; catalog text is used
	// only when no configuration override exists and is rendered with
	// <multi_agent_role> markers.
	RootCatalogHintText     *string
	SubagentCatalogHintText *string
	// OmitBundledRole mirrors Rust #59732: when native tools are disabled the
	// bundled and model-catalog role guidance is dropped and no usage hint is
	// rendered, while explicitly configured role text still applies.
	OmitBundledRole bool
	// Version selects the role bases and shared guidance of the agent tree
	// (Rust #64750 `ResolvedMultiAgentMessages::for_roles`). An empty value
	// keeps the V2 text.
	Version MultiAgentVersion
	// ToolsInCodeMode mirrors Rust #69316's tools_in_code_mode: the model's
	// multi_agent_tools_in_code_mode when present, otherwise
	// !multi_agent_v2.non_code_mode_only. V2 role guidance warns that
	// collaboration tools require direct calls only when this is false.
	ToolsInCodeMode bool
}

// MultiAgentRoleHints returns the bundled role base and the shared guidance that
// belong to a multi-agent version (Rust `ResolvedMultiAgentMessages::for_roles`
// plus the version-selected shared text in `MultiAgentRoleInstructions::body`).
func MultiAgentRoleHints(version MultiAgentVersion, isSubagent bool) (base string, shared string) {
	if version == VersionV3 {
		if isSubagent {
			return MultiAgentV3SubagentUsageHint, MultiAgentV3SharedUsageHint
		}
		return MultiAgentV3RootUsageHint, MultiAgentV3SharedUsageHint
	}
	if isSubagent {
		return MultiAgentV2SubagentUsageHint, MultiAgentV2SharedUsageHint
	}
	return MultiAgentV2RootUsageHint, MultiAgentV2SharedUsageHint
}

// MultiAgentV2UsageHint composes the developer-instruction fragment shown to a
// V2 root or subagent. Configured root/subagent hint text replaces the built-in
// identity (Rust's resolve_optional_prompt_text); the shared, wait_agent, and
// concurrency fragments are appended to the defaults only.
func MultiAgentV2UsageHint(options MultiAgentV2UsageHintOptions) string {
	identity, shared := MultiAgentRoleHints(options.Version, options.IsSubagent)
	configured := false
	if options.IsSubagent {
		if options.SubagentUsageHintText != nil {
			identity = strings.TrimSpace(*options.SubagentUsageHintText)
			configured = true
		} else if options.SubagentCatalogHintText != nil {
			identity = strings.TrimSpace(*options.SubagentCatalogHintText)
			identity = markMultiAgentRoleInstruction(identity)
		}
	} else if options.RootUsageHintText != nil {
		identity = strings.TrimSpace(*options.RootUsageHintText)
		configured = true
	} else if options.RootCatalogHintText != nil {
		identity = strings.TrimSpace(*options.RootCatalogHintText)
		identity = markMultiAgentRoleInstruction(identity)
	}
	if options.OmitBundledRole && !configured {
		// Rust #60011: with native tools disabled the collaboration tools are not
		// exposed as native functions, so the guidance points at the hosted tools
		// instead of disappearing and leaving the model to guess.
		return MultiAgentV2HostedToolsUsageHint
	}
	// Rust #41744 returns configured role text before applying the bundled
	// update_plan filter; only catalog/bundled instructions are Codex-owned.
	if options.OmitUpdatePlanInstructions && !configured {
		identity = prompt.WithoutUpdatePlanInstructions(identity)
	}
	// Rust composes `{base}\n{shared}\n{wait}{concurrency}` and the V2 bundled
	// bases already end with a newline, so a V2 body separates the identity from
	// the shared text with a blank line while V3 uses a single newline.
	separator := "\n\n"
	sharedText := shared
	if options.Version == VersionV3 {
		separator = "\n"
	} else if !options.ToolsInCodeMode {
		// Rust #69316: only V2 trees without code-mode collaboration tools get
		// the direct-call warning ahead of the shared directory guidance.
		sharedText = MultiAgentDirectOnlyUsageHint + sharedText
	}
	parts := []string{identity + separator + sharedText}
	// Rust 92b83e226d (#37189): present wait_agent polling guidance in the
	// developer instructions only when the tool is enabled.
	if options.WaitAgentEnabled {
		parts = append(parts, MultiAgentV2WaitAgentUsageHint)
	}
	maxConcurrency := options.MaxConcurrency
	if maxConcurrency < 1 {
		maxConcurrency = 1
	}
	parts = append(parts, fmt.Sprintf("There are %d available concurrency slots, meaning that up to %d agents can be active at once, including you.", maxConcurrency, maxConcurrency))
	if options.ExposeSpawnAgentModelOverrides {
		parts = append(parts, MultiAgentV2ModelOverrideUsageHint)
	}
	return strings.Join(nonEmptyStrings(parts), "\n\n")
}

func markMultiAgentRoleInstruction(text string) string {
	if text == "" {
		return ""
	}
	return "<multi_agent_role>\n" + text + "\n</multi_agent_role>"
}

func nonEmptyStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			out = append(out, value)
		}
	}
	return out
}
