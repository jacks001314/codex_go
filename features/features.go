package features

import (
	"fmt"
	"runtime"
	"sort"
	"strings"
)

type Stage string

const (
	StageUnderDevelopment Stage = "under development"
	StageExperimental     Stage = "experimental"
	StageStable           Stage = "stable"
	StageDeprecated       Stage = "deprecated"
	StageRemoved          Stage = "removed"
)

// UseXAAKey is the feature key that enables enterprise refresh-token
// authorization for configured MCP resources (Rust #44832).
const UseXAAKey = "use_xaa"

// remoteCompactionV2Key is the retired remote-compaction toggle that stays in
// the model-client beta features header (Rust
// `Session::build_model_client_beta_features_header`).
const remoteCompactionV2Key = "remote_compaction_v2"

type Spec struct {
	Key                         string
	Stage                       Stage
	DefaultEnabled              bool
	ExperimentalName            string
	ExperimentalMenuDescription string
	ExperimentalAnnouncement    string
}

var Registry = []Spec{
	{Key: "catalog_apps_instructions", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Removed compatibility flag (Rust #68950): consumer plan history is always
	// available in Analytics. The key remains parse-compatible and is ignored.
	{Key: "analytics_plan_history", Stage: StageRemoved, DefaultEnabled: true},
	// Rust #63780/#64001: fetching Statsig decisions is an opt-in,
	// under-development capability. Release builds may bundle the public client
	// SDK key; empty-key local builds remain inert even when this is enabled.
	{Key: "statsig_gates", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #59447 restores the flag to stable/default-on: eligible interactive
	// launches auto-start the shared daemon unless this setting or --no-daemon
	// disables it.
	{Key: "daemon_auto_start", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs #56097): the TUI may discover and
	// select among multiple conversation backends. Under development and off
	// by default; Go launches a single backend session, so the key only keeps
	// configuration parity.
	{Key: "tui_multi_backend", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #54949: negotiated zstd app-server WebSocket/UDS compression is
	// opt-in while the transport feature is under development.
	{Key: "app_server_websocket_compression", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "undo", Stage: StageRemoved},
	{Key: "shell_tool", Stage: StageStable, DefaultEnabled: true},
	{Key: "secret_auth_storage", Stage: StageStable, DefaultEnabled: runtime.GOOS == "windows"},
	// Rust #67029: allow managing multiple saved ChatGPT logins. Under
	// development and off by default; the app-server binds the credential-store
	// policy to this key.
	{Key: "chatgpt_account_switching", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs d8d7ca73f8 #38625): unified exec is
	// enabled by default on every platform, including Windows.
	{Key: "unified_exec", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs #42718): gate unified-exec TTY
	// support behind a feature flag.
	{Key: "unified_exec_tty", Stage: StageStable, DefaultEnabled: true},
	{Key: "shell_zsh_fork", Stage: StageRemoved},
	{Key: "sleep_tool", Stage: StageStable, DefaultEnabled: true},
	{Key: "unified_exec_zsh_fork", Stage: StageRemoved, DefaultEnabled: false},
	{Key: "shell_snapshot", Stage: StageStable, DefaultEnabled: true},
	{Key: "shell_snapshot_v2", Stage: StageUnderDevelopment},
	{Key: "deferred_executor", Stage: StageUnderDevelopment},
	// Rust #70444: report live environment readiness on demand, keeping the prompt stable. Under development and off by default.
	{Key: "truthful_environment_status", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #64164: summarize repeated generated metadata read rules across
	// workspace-write paths. Under development and off by default.
	{Key: "compact_filesystem_context", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #61494): describe each selected
	// environment's filesystem and permissions separately. Under development
	// and off by default.
	{Key: "per_environment_context", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "js_repl", Stage: StageRemoved},
	{Key: "executed_tool_call_metadata", Stage: StageUnderDevelopment},
	// Rust #62392: capture eligible direct ChatGPT Apps result bodies and pass
	// them through to the ChatGPT Responses endpoint for the originating turn.
	// Off by default; enabling it alone scopes executed-tool metadata to calls
	// with a captured result body.
	{Key: "connector_tool_result_passthrough", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs) defines code_mode with
	// default_enabled: false. An unset model tool_mode therefore resolves to
	// direct mode unless code_mode is explicitly enabled; models that require
	// code mode declare tool_mode in the catalog instead.
	{Key: "code_mode", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "code_mode_buffered_exec", Stage: StageRemoved},
	{Key: "code_mode_host", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs 509565820f): terminate active code-mode
	// cells when their turn is interrupted.
	{Key: "code_mode_interrupt", Stage: StageStable, DefaultEnabled: true},
	// Removed compatibility flag (Rust #57462): Code Mode always places each
	// tool description before its namespace description.
	{Key: "code_mode_tool_description_first", Stage: StageRemoved, DefaultEnabled: false},
	// Rust #64939: expose each nested tool's TypeScript signature as a separate
	// ALL_TOOLS field instead of only inside its description. Under development
	// and off by default; model metadata may override it (Rust #65564).
	{Key: "code_mode_all_tools_schema", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #65597: preserve sibling constraints when rendering composed JSON
	// Schemas in Code Mode signatures. Under development and off by default, so
	// the legacy rendering stays active unless this is enabled.
	{Key: "code_mode_schema_composition", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "code_mode_only", Stage: StageUnderDevelopment},
	{Key: "js_repl_tools_only", Stage: StageRemoved},
	{Key: "terminal_resize_reflow", Stage: StageRemoved, DefaultEnabled: true},
	{Key: "web_search_request", Stage: StageDeprecated},
	{Key: "web_search_cached", Stage: StageDeprecated},
	{Key: "standalone_web_search", Stage: StageUnderDevelopment},
	// Rust #66907: prefer Search MCP for eligible local CLI thread launches.
	// Under development and disabled by default; the client sends the choice per
	// thread instead of forwarding it as a daemon feature.
	{Key: "prefer_search_mcp", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #62894: an opt-in default switches the native search mode to
	// indexed. Stable and off by default.
	{Key: "web_search_indexed_default", Stage: StageStable, DefaultEnabled: false},
	{Key: "search_tool", Stage: StageRemoved},
	{Key: "codex_git_commit", Stage: StageRemoved},
	{Key: "runtime_metrics", Stage: StageUnderDevelopment},
	// Rust (codex-rs/features/src/lib.rs #65120): record why an MCP runtime
	// refreshed. Under development and off by default.
	{Key: "mcp_refresh_reason_telemetry", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #57201): capture internal direct-tool
	// dependency paths for turn attribution. Under development and off by
	// default.
	{Key: "critical_path_timing", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "sqlite", Stage: StageRemoved, DefaultEnabled: true},
	{Key: "memories", Stage: StageStable},
	{Key: "external_agent_memory_import", Stage: StageUnderDevelopment},
	{Key: "local_thread_store_compression", Stage: StageUnderDevelopment},
	{Key: "local_thread_store_shared_compression", Stage: StageRemoved},
	{Key: "background_paginated_rollout_migration", Stage: StageUnderDevelopment},
	{Key: "chronicle", Stage: StageUnderDevelopment},
	{Key: "apply_patch_freeform", Stage: StageRemoved},
	{Key: "apply_patch_streaming_events", Stage: StageUnderDevelopment},
	// Rust (codex-rs/features/src/lib.rs #51203): removed compatibility flag.
	// Patches always preserve existing line endings.
	{Key: "apply_patch_preserve_line_endings", Stage: StageRemoved, DefaultEnabled: false},
	{Key: "exec_permission_approvals", Stage: StageUnderDevelopment},
	{Key: "hooks", Stage: StageStable, DefaultEnabled: true},
	{Key: "request_permissions_tool", Stage: StageUnderDevelopment},
	{Key: "use_linux_sandbox_bwrap", Stage: StageRemoved},
	{Key: "use_legacy_landlock", Stage: StageDeprecated},
	{Key: "request_rule", Stage: StageRemoved},
	{Key: "experimental_windows_sandbox", Stage: StageRemoved},
	// Rust (codex-rs/features/src/lib.rs #42353): managed Windows sandbox
	// service provisioning.
	{Key: "windows_sandbox_service", Stage: StageUnderDevelopment},
	{Key: "elevated_windows_sandbox", Stage: StageRemoved},
	{Key: "remote_models", Stage: StageRemoved},
	// Rust (codex-rs/features/src/lib.rs #44392, promoted by 7d4c7a0767
	// #49807): API-key model discovery is stable and enabled by default while
	// explicit user opt-outs and provider catalog requirements still apply.
	{Key: "api_key_model_discovery", Stage: StageStable, DefaultEnabled: true},
	{Key: "enable_request_compression", Stage: StageStable, DefaultEnabled: true},
	{
		Key:                         "network_proxy",
		Stage:                       StageExperimental,
		ExperimentalName:            "Network proxy",
		ExperimentalMenuDescription: "Apply network proxy restrictions to sandboxed sessions that already have network access.",
		ExperimentalAnnouncement:    "NEW: Network proxy can now be enabled from /experimental. Restart Codex after enabling it.",
	},
	{
		Key:                         "respect_system_proxy",
		Stage:                       StageExperimental,
		ExperimentalName:            "System proxy",
		ExperimentalMenuDescription: "Use macOS or Windows system proxy settings for Codex requests.",
	},
	// Rust (codex-rs/features/src/lib.rs #46562): retry eligible bootstrap
	// requests through the system proxy after normal routing fails.
	{Key: "system_proxy_fallback", Stage: StageStable, DefaultEnabled: true},
	// Rust #59479 deprecates features.multi_agent while keeping its V1 fallback
	// control and default-on behavior; [agents].enabled is the forward setting.
	{Key: "multi_agent", Stage: StageDeprecated, DefaultEnabled: true},
	{Key: "multi_agent_v2", Stage: StageStable},
	{Key: "multi_agent_mode", Stage: StageRemoved},
	// Rust (codex-rs/features/src/lib.rs #50082): inherit client-defined
	// dynamic tools in fresh V2 subagents (disabled by default).
	{Key: "multi_agent_v2_dynamic_tools", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #47913): keep sampling through
	// reasoning and commentary boundaries when agent mail arrives; pending mail
	// is delivered at the next normal input boundary instead.
	{Key: "defer_mailbox_preemption", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #54961: queue-only agent messages may start a new turn for a
	// completed root session. Interrupted sessions, Plan mode, and child agents
	// remain queue-only.
	{Key: "wake_on_agent_messages", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #48135): yield foreground code-mode
	// observations when new user input arrives, so a queued message is delivered
	// while the cell keeps running.
	{Key: "instant_interrupt", Stage: StageUnderDevelopment, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs #57864): interrupt upstream inference
	// when a Responses Lite turn is cancelled so the socket stays reusable and
	// the completed part of the response keeps its usage accounting.
	{Key: "interrupt_on_cancel", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #47946): shared discussion tools for an
	// agent tree (the in-memory agent message board).
	{Key: "agent_message_board", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #58973): automatically start a
	// temporary tree-scoped HTTP MCP message board instead of requiring plugin
	// or endpoint configuration. It takes precedence over agent_message_board.
	{Key: "agent_message_board_mcp", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #58992, #61352): show the parent
	// conversation beside its side conversation in the TUI when the terminal is
	// wide enough. Stable and enabled by default.
	{Key: "tui_workspace", Stage: StageStable, DefaultEnabled: true},
	{Key: "enable_fanout", Stage: StageRemoved},
	{Key: "apps", Stage: StageStable, DefaultEnabled: true},
	{Key: "enable_mcp_apps", Stage: StageUnderDevelopment},
	{Key: "mcp_2026_07_28", Stage: StageUnderDevelopment},
	// Rust (codex-rs/features/src/lib.rs #57210): try protocol discovery before
	// initializing eligible local stdio servers, and share those connections
	// across chats when they negotiate MCP 2026-07-28 (#57211).
	// Rust #62552: local stdio discovery is stable and on by default, so eligible
	// local helpers are probed with `server/discover` before the legacy handshake.
	{Key: "mcp_connection_sharing", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs #61444, #63821): use the app server's
	// process-local launch directories for shared REPL stdio servers. Stable and
	// enabled by default.
	{Key: "mcp_shared_repl_cwd", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs #60039): defer optional stdio server
	// startup in regular chats when a warm tool catalog already covers them.
	{Key: "mcp_lazy_stdio_startup", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs eb680c0558 #44318): hosted Codex Apps
	// get an independent MCP protocol opt-in.
	{Key: "codex_apps_mcp_2026_07_28", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #58352): let host-owned Apps catalog
	// reads overlap the initial tool inventory. The Go resource path never waits
	// for the inventory, so only the registry entry is required here.
	{Key: "apps_early_resource_discovery", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #70172): annotate eligible codex_apps
	// resource_link blocks with origin_call_id and route read_mcp_resource
	// through the returning app account.
	{Key: "apps_resource_links", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #54656): honor ordinary MCP server
	// tools/list_changed notifications within a turn.
	{Key: "mcp_tool_list_changed", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #42413): coordinated MCP OAuth
	// refresh across servers sharing an account. Promoted to stable and enabled
	// by default (#55701).
	{Key: "mcp_oauth_refresh_coordination", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs #44832): enterprise refresh-token
	// authorization for configured MCP resources; opt-in must come from a
	// non-project config layer or a managed requirement.
	{Key: UseXAAKey, Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "apps_mcp_path_override", Stage: StageRemoved},
	{Key: "tool_search", Stage: StageRemoved},
	{Key: "tool_search_always_defer_mcp_tools", Stage: StageRemoved, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs #58410): deferred tools keep their
	// world-state entries by default; promoted to stable and enabled by
	// default.
	{Key: "deferred_tool_world_state", Stage: StageStable, DefaultEnabled: true},
	// Rust #65680: list only namespace names in the deferred tools hint, inside
	// a 1 KiB budget instead of the 4 KiB descriptions hint.
	{Key: "omit_tool_namespace_descriptions", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #65746: retained command sessions are published by default, but the
	// world-state updates can be disabled independently of unified exec.
	{Key: "command_sessions_world_state", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs #50464): track top-level tool
	// definitions in world state and emit incremental context updates.
	{Key: "incremental_tools", Stage: StageStable, DefaultEnabled: true},
	// Rust #69224: withdraw and restore unchanged direct tool namespaces by
	// name instead of repeating their full declarations.
	{Key: "direct_tool_namespace_updates", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #59832/#61426: publish incremental tool declarations on regular Amazon
	// Bedrock Responses requests by default, independently of the Responses Lite
	// flag; `incremental_tools_legacy = false` still opts out.
	{Key: "incremental_tools_legacy", Stage: StageStable, DefaultEnabled: true},
	// Rust #60848: the same declarations on regular Google Cloud Vertex AI
	// Responses requests ship enabled by default and toggle separately from
	// the Bedrock flag.
	{Key: "incremental_tools_legacy_gcp", Stage: StageStable, DefaultEnabled: true},
	// Rust #60749/#60773: capture the saved Daybreak choice for native helpers
	// and their turns. Under development and off by default.
	{Key: "daybreak_program_propagation", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #60905: keep same-named HTTP MCP servers discovered on different
	// executors separate. Under development and off by default.
	{Key: "multi_environment_mcp", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #58405): omit the model ID
	// announcement from incremental context after a model switch while still
	// sending changed base instructions and tool definitions.
	{Key: "suppress_model_change_announcements", Stage: StageStable, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #58122): diff CodeModeOnly exec
	// definitions within the incremental tool catalog.
	{Key: "incremental_exec_tools", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "prediction_preserve_parent_tools", Stage: StageStable, DefaultEnabled: true},
	{Key: "subagent_thread_environments", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "non_prefixed_mcp_tool_names", Stage: StageUnderDevelopment},
	{Key: "omit_app_server_notification_media", Stage: StageUnderDevelopment},
	{Key: "unavailable_dummy_tools", Stage: StageRemoved},
	{Key: "tool_suggest", Stage: StageStable, DefaultEnabled: true},
	{Key: "recommended_plugins", Stage: StageStable, DefaultEnabled: false},
	{Key: "plugins", Stage: StageStable, DefaultEnabled: true},
	// Rust #65371: clients use `pets` to decide whether to offer pets at all;
	// custom pet creation additionally requires `pets_creation`.
	{Key: "pets", Stage: StageStable, DefaultEnabled: true},
	{Key: "pets_creation", Stage: StageStable, DefaultEnabled: true},
	{Key: "simplified_selection_hints", Stage: StageUnderDevelopment},
	{Key: "powershell_shell_version", Stage: StageUnderDevelopment},
	{Key: "executor_capability_discovery", Stage: StageUnderDevelopment},
	{Key: "plugin_hooks", Stage: StageRemoved},
	{Key: "in_app_browser", Stage: StageStable, DefaultEnabled: true},
	{Key: "in_app_chat", Stage: StageStable, DefaultEnabled: true},
	{Key: "in_app_dictation", Stage: StageStable, DefaultEnabled: true},
	{Key: "in_app_updates", Stage: StageStable, DefaultEnabled: true},
	// Rust #62690: allow automatic and explicit daemon updates. A managed
	// requirements-only gate; user config cannot set it.
	{Key: "daemon_updates", Stage: StageStable, DefaultEnabled: true},
	{Key: "browser_use", Stage: StageStable, DefaultEnabled: true},
	{Key: "browser_use_full_cdp_access", Stage: StageStable, DefaultEnabled: true},
	{Key: "browser_use_external", Stage: StageStable, DefaultEnabled: true},
	{Key: "computer_use", Stage: StageStable, DefaultEnabled: true},
	{Key: "remote_plugin", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs #57249): app-server startup plugin
	// discovery prefetch (directory, featured, recommendations). Stable and
	// enabled by default; inventory-only hosts can turn it off.
	// Rust #59768 retires startup plugin discovery prefetching; the key stays a
	// parse-compatible removed feature so existing configs keep loading.
	{Key: "plugin_discovery_prefetch", Stage: StageRemoved, DefaultEnabled: false},
	{Key: "plugin_sharing", Stage: StageStable, DefaultEnabled: true},
	{Key: "external_migration", Stage: StageRemoved},
	{Key: "image_generation", Stage: StageStable, DefaultEnabled: true},
	// Rust #59073: optional animated GIF output for image generation. Disabled
	// until the Images API accepts GIF requests for every deployment.
	{Key: "image_generation_animation", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #70006: opt-in prompt guidance appended to the deferred image
	// generation tool description, and its minimal-rewrite variant.
	{Key: "image_generation_prompt_guidance", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "image_generation_minimal_rewrite", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "view_image", Stage: StageStable, DefaultEnabled: true},
	{Key: "image_resize_notice", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "safe_image_decoder", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #61394: prepare fresh function and custom tool audio through this
	// host's attachment store before persistence. Disabled by default.
	{Key: "file_backed_tool_audio", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #59282: unified image preparation is stable and enabled by default
	// for models that support original image detail or Responses Lite.
	{Key: "unified_image_budget", Stage: StageStable, DefaultEnabled: true},
	{Key: "resize_all_images", Stage: StageRemoved, DefaultEnabled: true},
	{Key: "item_ids", Stage: StageRemoved, DefaultEnabled: true},
	{Key: "concurrent_reasoning_summaries", Stage: StageStable, DefaultEnabled: true},
	{Key: "skill_mcp_dependency_install", Stage: StageStable, DefaultEnabled: true},
	// Rust #63993 removed the shadow skill-ranking experiment but keeps
	// skill_search as an ignored compatibility key.
	{Key: "skill_search", Stage: StageRemoved, DefaultEnabled: false},
	{Key: "skill_env_var_dependency_prompt", Stage: StageRemoved},
	{Key: "mentions_v2", Stage: StageStable, DefaultEnabled: true},
	{Key: "steer", Stage: StageRemoved, DefaultEnabled: true},
	{Key: "default_mode_request_user_input", Stage: StageUnderDevelopment},
	// Rust (codex-rs/features/src/lib.rs #39625): cwd-relative turn diff paths.
	{Key: "cwd_relative_turn_diffs", Stage: StageUnderDevelopment},
	{Key: "terminal_visualization_instructions", Stage: StageUnderDevelopment},
	// Rust (codex-rs/features/src/lib.rs #39288/#39452): the async user
	// message feature gate was registered then retired; the tool itself is
	// unconditionally available.
	{Key: "send_async_message", Stage: StageRemoved},
	// Rust (codex-rs/features/src/lib.rs #45124): let root agents use the
	// free-form send_message_to_user_async tool without model catalog support.
	{Key: "send_message_to_user_async", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "guardian_approval", Stage: StageStable, DefaultEnabled: true},
	// Rust #66512: capture speech from local recordings for automatic approval
	// reviews. Under development and off by default.
	{Key: "guardian_audio_transcription", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #59238): include standalone
	// additional-context tool outputs in Guardian review history.
	{Key: "guardian_include_additional_context", Stage: StageStable, DefaultEnabled: true},
	// Rust #56124: forward private reviewer items and interruptions to raw-event
	// observers. Under development and off by default. Go's Guardian reviewer is
	// an inline single request with no private session event stream or reviewer
	// thread/turn identity, so the key keeps configuration parity only.
	{Key: "guardian_recorded_items", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "guardian_enhanced_node_repl_transcripts", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "guardian_node_repl_transcript_images", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #46522): reuse encrypted parent
	// compaction when restarting Guardian review sessions. Promoted to stable
	// and enabled by default.
	{Key: "guardian_reuse_parent_compaction", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs e4ce83419b #43104): retain thread
	// context for Guardian reviews; renamed from guardian_thread_context into
	// the guardianv2 configuration namespace.
	// Rust (codex-rs/features/src/lib.rs #47686/#47688/#47689/#47690): the
	// flag was promoted to stable/default-on and then retired - thread-owned
	// Guardian context capture is unconditional, and the key is kept as a
	// removed compatibility no-op.
	{Key: "guardianv2.thread_context", Stage: StageRemoved, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #45679): the extension-owned
	// synchronous Guardian reviewer prototype was retired; the flag is kept as
	// a removed compatibility no-op.
	{Key: "guardian_ext", Stage: StageRemoved, DefaultEnabled: false},
	{Key: "guardianv2", Stage: StageUnderDevelopment},
	// Rust (codex-rs/features/src/lib.rs #56459): enable Guardian V3
	// integrations. Under development and off by default.
	{Key: "guardianv3", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #63949: opt-in shadow intake for Guardian V3. Under development and
	// off by default.
	{Key: "guardianv3.shadow_enabled", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "goals", Stage: StageStable, DefaultEnabled: true},
	{Key: "token_budget", Stage: StageUnderDevelopment},
	{Key: "rollout_budget", Stage: StageUnderDevelopment},
	// Rust (codex-rs/features/src/lib.rs #43795): pin reasoning effort while
	// configuration overrides are active. Promoted to stable and enabled by
	// default (#56163).
	{Key: "reasoning_effort_override", Stage: StageStable, DefaultEnabled: true},
	{Key: "current_time_reminder", Stage: StageUnderDevelopment},
	// Rust (codex-rs/features/src/lib.rs #66580): make the current-time tool
	// discoverable on demand in Code Mode instead of listing it up front.
	{Key: "defer_current_time_tool", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #61897): compute the model-visible
	// environment date in UTC and render it as <current_date_utc>.
	{Key: "utc_environment_date", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #45825): report failed clock reads to
	// the model without failing the turn.
	{Key: "nonfatal_clock_read_errors", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "collaboration_modes", Stage: StageRemoved, DefaultEnabled: true},
	{Key: "tool_call_mcp_elicitation", Stage: StageStable, DefaultEnabled: true},
	{Key: "auth_elicitation", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs #45809): the personality feature flag
	// was retired; friendly/pragmatic no longer select a style and the flag is
	// kept as a removed compatibility no-op.
	{Key: "personality", Stage: StageRemoved, DefaultEnabled: false},
	{Key: "artifact", Stage: StageUnderDevelopment},
	{Key: "fast_mode", Stage: StageStable, DefaultEnabled: true},
	{Key: "realtime_conversation", Stage: StageRemoved, DefaultEnabled: true},
	{Key: "remote_control", Stage: StageRemoved},
	{Key: "image_detail_original", Stage: StageRemoved},
	{Key: "tui_app_server", Stage: StageRemoved, DefaultEnabled: true},
	{
		Key:                         "prevent_idle_sleep",
		Stage:                       preventIdleSleepStage(),
		ExperimentalName:            "Prevent sleep while running",
		ExperimentalMenuDescription: "Keep your computer awake while Codex is running a thread.",
		ExperimentalAnnouncement:    "NEW: Prevent sleep while running is now available in /experimental.",
	},
	{Key: "workspace_owner_usage_nudge", Stage: StageRemoved},
	{Key: "responses_websockets", Stage: StageRemoved},
	{Key: "responses_websockets_v2", Stage: StageRemoved},
	// Rust (codex-rs/features/src/lib.rs): remote compaction v2 is retired as a
	// toggle - Stage::Removed, disabled, and skipped by `apply_map` - while the
	// model-client beta header still advertises it unconditionally.
	{Key: remoteCompactionV2Key, Stage: StageRemoved},
	// Rust (codex-rs/features/src/lib.rs da898490fc #38601): keep active
	// sampling turns alive until a failed network connection recovers.
	{Key: "unbounded_connection_retries", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs 1ad4397821): retain client-authored
	// developer messages across compacted context windows.
	{Key: "retain_client_developer_messages", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "use_agent_identity", Stage: StageUnderDevelopment},
	// Rust (codex-rs/features/src/lib.rs): runtime agent instances are still
	// under development and disabled by default.
	{Key: "runtime_agent_instances", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "workspace_dependencies", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs #42196, #44870): managed Git
	// worktrees; stable and enabled by default since #44870.
	{Key: "worktrees", Stage: StageRemoved, DefaultEnabled: true},
	{Key: "psp", Stage: StageUnderDevelopment},
	// Rust (codex-rs/features/src/lib.rs f5420174da): feature-key surface frozen
	// during the sync26 static re-target.
	// Rust (codex-rs/features/src/lib.rs #46849): the fullscreen transcript
	// control moved into the TUI configuration; the flag is deprecated.
	{Key: "transcript_v2", Stage: StageRemoved, DefaultEnabled: false},
	{Key: "content_item_kinds", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs #57204): render client-supplied
	// untrusted context as standalone named tool outputs.
	// Rust #60487: untrusted additional context (browser information, goal
	// objectives) reaches the model as agent-namespace function_call_output
	// items by default; features.untrusted_as_tool_output = false keeps the
	// user-message format.
	{Key: "untrusted_as_tool_output", Stage: StageStable, DefaultEnabled: true},
	{Key: "code_mode_prewarm", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #61959): warm the persisted history,
	// including its file images, before the first generation on cold resume.
	// Under development and disabled by default.
	{Key: "restored_history_prewarm", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "skip_host_skill_discovery", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #65812: model-visible skill catalogs omit descriptions by default;
	// users can opt back in with features.omit_skill_descriptions = false.
	{Key: "omit_skill_descriptions", Stage: StageStable, DefaultEnabled: true},
	// Rust #65791: shorten reconstructible host skill locators to their root
	// alias. Under development and disabled by default.
	{Key: "compress_skill_paths", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #67977: expose host skills without requiring native paths in the prompt.
	{Key: "host_skills_read", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "pathless_host_skills", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "skill_catalog_deltas", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #65757: native goal tools are discovered through tool_search when
	// the active model and tool policy support it.
	{Key: "defer_goal_tools", Stage: StageStable, DefaultEnabled: true},
	{Key: "in_app_local_automation", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs #56033): the Bedrock setup wizard is
	// stable and enabled by default for eligible onboarding; users can still
	// opt out with features.bedrock_setup_wizard = false.
	{Key: "bedrock_setup_wizard", Stage: StageStable, DefaultEnabled: true},
	// Rust #64795 (codex-rs/features/src/lib.rs): the Google Cloud Vertex AI
	// setup wizard is stable and enabled by default for eligible onboarding;
	// users can still opt out with features.gcp_setup_wizard = false.
	{Key: "gcp_setup_wizard", Stage: StageStable, DefaultEnabled: true},
	// Rust #60027 (codex-rs/features/src/lib.rs): enables experimental MCP
	// status line providers. Configured status lines and their picker previews
	// always stay on the native renderer, so this flag no longer changes them.
	// Rust #62387 exposes it from /experimental as "Custom status line".
	{
		Key:                         "tui_extensions_statusline",
		Stage:                       StageExperimental,
		ExperimentalName:            "Custom status line",
		ExperimentalMenuDescription: "Restart the TUI, then use /statusline.",
		ExperimentalAnnouncement:    "",
	},
	{Key: "step_model_switching", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs 307ce6cda9): write_stdin_approval
	// added; compaction_image_budget promoted to stable/default-on (sync28).
	// Rust #47799 ("Enable terminal input approval by default") then promoted
	// write_stdin_approval to stable and enabled it by default.
	{Key: "write_stdin_approval", Stage: StageStable, DefaultEnabled: true},
	{Key: "compaction_image_budget", Stage: StageStable, DefaultEnabled: true},
	// Rust #70200: proactively trim historical audio before a request would
	// exceed Responses' combined decoded-audio limit.
	{Key: "proactive_audio_history_trimming", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs #47375): opt into the local MXC
	// sandbox as the preferred Windows sandbox backend.
	{Key: "prefer_mxc", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #42385): experimental context
	// management activation.
	{Key: "context_management", Stage: StageUnderDevelopment},
	// Rust (codex-rs/features/src/lib.rs 17a9df60e4 #49403): keep bundled
	// tools such as ripgrep available when login shell startup resets PATH.
	{
		Key:                         "login_shell_package_path",
		Stage:                       StageExperimental,
		ExperimentalName:            "Bundled tools in login shells",
		ExperimentalMenuDescription: "Keep bundled tools such as ripgrep available when login shell startup resets PATH.",
		ExperimentalAnnouncement:    "",
	},
	// Rust (codex-rs/features/src/lib.rs 335c7f8eca #50962): gate stable
	// environment tool exposure behind a feature flag.
	{Key: "stable_environment_tools", Stage: StageRemoved, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #54741 `6d8b4c7479`): opt-in
	// multi-environment file copying, under development and off by default. The
	// Go host installs the tool only when this feature is enabled
	// (appserver/runtime_router.go, exec/exec.go).
	{Key: "multi_env_copy_file", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs 4d15794336 #51209): ranked tool
	// discovery for JavaScript code mode.
	{Key: "code_mode_tool_search", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs 96681d86f0 #63540): omit an MCP
	// text fallback that duplicates structuredContent when Code Mode prints
	// the original result. Under development and off by default.
	{Key: "code_mode_mcp_result_dedup", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs 8e757686c1 #63594): let code mode
	// discover the image generation tool through ALL_TOOLS while the initial
	// model request omits its definition. Under development and off by default.
	{Key: "defer_image_generation", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs 58ae3ba611 #50687): keep third-party
	// tools deferred in strict Code Mode Only.
	{Key: "code_mode_only_strict_3p_tools", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs 5ad6891696 #51207): gate the CLI
	// Daybreak controls and model selection behind an opt-in.
	{Key: "cli_daybreak", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs #58890): restrict CLI resume of
	// attributed local threads to their creator.
	{Key: "cli_resume_account_check", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #70158: paginated history saves oversized MCP tool arguments as null
	// unless this flag is turned off, in which case the full arguments persist.
	{Key: "truncate_mcp_arguments", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs 7c35e1551f #49406): explicit cyber
	// access programs with OpenAI API keys.
	{Key: "api_key_cyber_access_programs", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs 2e5fea64ee #49560): model catalog in
	// multi-agent context. Rust b19ad2ae45 (#66478) made this stable and on by
	// default together with the two keys below.
	{Key: "model_catalog_in_context", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs b19ad2ae45 #66478): let the model call
	// `list_agent_models` instead of reading the catalog from the prompt.
	{Key: "model_catalog_lookup", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs b19ad2ae45 #66478): keep the full
	// catalog out of the prompt world state now that lookup is the default.
	{Key: "hide_model_catalog_in_context", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs 3bbf8ec3a1 #49784): requirements gate
	// for the browser annotation API.
	{Key: "browser_annotation_api", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs 6996cde697 #49683): managed feature
	// gate for in-app voice.
	{Key: "in_app_voice", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs 6288753b46 #49057): handoff-aware root
	// context for Guardian reviews.
	{Key: "guardian_root_handoff_context", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs a5ef02e561 #57441): preserve native
	// MAv2 tool calls in synchronous Guardian history.
	{Key: "guardian_native_multi_agent_history", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #63649: frame pending native agent tool calls as Guardian actions.
	// The Go Guardian carrier already implements the behavior; retain the
	// under-development, default-off configuration key for surface parity.
	{Key: "guardian_native_action_framing", Stage: StageRemoved},
	// Rust (codex-rs/features/src/lib.rs 59ac39addb): pass nested approval
	// context to Guardian reviews.
	{Key: "guardian_nested_approval_context", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs 41ed72c32b #49036): opt-in
	// conversation history retrieval for Guardian reviews.
	{Key: "guardian_conversation_history_tools", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #59107: reconsider a synchronous Guardian denial once before the
	// final decision is published. Under development and off by default.
	{Key: "guardian_denial_reconsideration", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs 59f18e8133 #50099): opt-in Decisions
	// comparison for Guardian V2.
	{Key: "guardianv2_decisions_comparison", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs 7ac954ea24 #51253): enforce the Fast
	// and Ultra Fast service-tier policies independently.
	{Key: "ultrafast_mode", Stage: StageStable, DefaultEnabled: true},
	// Rust (codex-rs/features/src/lib.rs 4eb4a65407): round-90 pin re-anchor.
	// The eight specs below are registered surface-only, all UnderDevelopment
	// and disabled by default in Rust; behaviour work is tracked separately.
	{Key: "async_compaction", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #59598: restrict background compaction to root sessions.
	{Key: "async_compaction_root_only", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #62271 (29cb67623c): local realtime frame history is gated on
	// paginated storage and stays off until that path is enabled.
	{Key: "realtime_frames_local", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #62690 (0f3a4756f9): administrators can turn Codex daemon updates
	// off; the setting is on by default.
	{Key: "daemon_updates", Stage: StageStable, DefaultEnabled: true},
	// Rust #62476 (336dc645fb) removed the legacy framed stdio protocol: every
	// process-owned code-mode host connection now uses gRPC over stdio, and this
	// setting is deprecated and ignored.
	{Key: "code_mode_host_grpc", Stage: StageRemoved, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #58159): let the process-owned
	// code-mode host apply output budgets before sending results to Core.
	// Rust #59973 (247934cfe5): the host applies its own output budget before
	// results cross the transport, also on by default; an explicit opt-out keeps
	// Core's unbounded transfer.
	{Key: "code_mode_host_output_truncation", Stage: StageStable, DefaultEnabled: true},
	{Key: "credential_masking", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "executor_capability_discovery_v2", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #70230: require a 204 acknowledgment from the ChatGPT backend before
	// deleting eligible local threads. Under development and disabled by default.
	{Key: "backend_first_thread_delete", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "guardian_trust_orchestrator_connectors", Stage: StageUnderDevelopment, DefaultEnabled: false},
	{Key: "output_token_replay", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust (codex-rs/features/src/lib.rs #58964): client tool output retention
	// is stable and on by default.
	{Key: "retain_client_tool_outputs", Stage: StageStable, DefaultEnabled: true},
	{Key: "subagent_default_context_limits", Stage: StageUnderDevelopment, DefaultEnabled: false},
	// Rust #64791 (codex-rs/features/src/lib.rs): the TUI sign-in wizard that
	// creates and selects custom gateway providers is stable and enabled by
	// default; users can still opt out with features.gateway_setup_wizard = false.
	{Key: "gateway_setup_wizard", Stage: StageStable, DefaultEnabled: true},
}

func preventIdleSleepStage() Stage {
	switch runtime.GOOS {
	case "darwin", "linux", "windows":
		return StageExperimental
	default:
		return StageUnderDevelopment
	}
}

func Known(key string) bool {
	_, ok := CanonicalKey(key)
	return ok
}

func Validate(key string) error {
	if Known(key) {
		return nil
	}
	return fmt.Errorf("Unknown feature flag: %s", key)
}

// StageFor returns the feature's stage, or StageStable for unknown keys.
// Mirrors Rust's feature registry lookup used by the under-development
// feature warning.
func StageFor(key string) Stage {
	if spec, ok := byKey()[key]; ok {
		return spec.Stage
	}
	return StageStable
}

func Defaults() map[string]bool {
	out := make(map[string]bool, len(Registry))
	for _, spec := range Registry {
		out[spec.Key] = spec.DefaultEnabled
	}
	return out
}

func Enabled(settings map[string]bool, key string) bool {
	defaults := Defaults()
	enabled := defaults[key]
	if value, ok := settings[key]; ok {
		enabled = value
	}
	return enabled
}

// ServiceTierEnabled mirrors Rust Features::service_tier_enabled (#51253):
// flex is never policy-gated, ultrafast follows features.ultrafast_mode, and
// every other routing tier follows features.fast_mode. Both modes are
// default-enabled, so an absent key does not disable them.
func ServiceTierEnabled(settings map[string]bool, serviceTier string) bool {
	switch strings.ToLower(strings.TrimSpace(serviceTier)) {
	case "flex":
		return true
	case "ultrafast":
		return Enabled(settings, "ultrafast_mode")
	default:
		return Enabled(settings, "fast_mode")
	}
}

// PluginRecommendationsEnabled reports whether apps/plugins and either
// plugin-suggestion surface are enabled (Rust
// Features::plugin_recommendations_enabled, #41375).
func PluginRecommendationsEnabled(settings map[string]bool) bool {
	return Enabled(settings, "apps") &&
		Enabled(settings, "plugins") &&
		(Enabled(settings, "tool_suggest") || Enabled(settings, "recommended_plugins"))
}

func ModelClientBetaFeaturesHeader(settings map[string]bool) string {
	effective := Defaults()
	for key, enabled := range settings {
		effective[key] = enabled
	}
	keys := []string{}
	for _, spec := range Registry {
		// Rust build_model_client_beta_features_header: remote compaction stays
		// advertised unconditionally; the other entries are experimental
		// features the user has enabled.
		if spec.Key == remoteCompactionV2Key {
			keys = append(keys, spec.Key)
			continue
		}
		if spec.Stage != StageExperimental || !effective[spec.Key] {
			continue
		}
		keys = append(keys, spec.Key)
	}
	return strings.Join(keys, ",")
}

func Sorted() []Spec {
	out := append([]Spec(nil), Registry...)
	sort.Slice(out, func(i, j int) bool {
		return out[i].Key < out[j].Key
	})
	return out
}

func byKey() map[string]Spec {
	out := make(map[string]Spec, len(Registry))
	for _, spec := range Registry {
		out[spec.Key] = spec
	}
	return out
}
