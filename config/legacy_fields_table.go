package config

// frozenLegacyFields is the frozen set of configuration field names accepted by
// `-c`/`--config`, including serde aliases, flattened maps, and accepted fields
// omitted from the schema (Rust utils/cli/src/legacy_fields.rs). `*` matches one
// map key and `**` marks an opaque user payload. Do not regenerate with new
// config fields: the table is a compatibility contract, not a schema.
func frozenLegacyFields(path string) string {
	switch path {
	case "":
		return "agents allow_login_shell allow_symlinked_codex_home analytics approval_policy approvals_reviewer apps apps_mcp_product_sku audio auto_review background_terminal_max_timeout browser_use chatgpt_base_url check_for_update_on_startup cli_auth_credentials_store cloud code_mode compact_prompt computer_use daybreak default_permissions desktop developer_instructions disable_paste_burst experimental_compact_prompt_file experimental_realtime_start_instructions experimental_realtime_webrtc_call_base_url experimental_realtime_ws_backend_prompt experimental_realtime_ws_base_url experimental_realtime_ws_model experimental_realtime_ws_startup_context experimental_thread_store experimental_thread_store_endpoint experimental_use_unified_exec_tool features feedback file_opener forced_chatgpt_workspace_id forced_login_method ghost_snapshot goals hide_agent_reasoning history hooks include_apps_instructions include_collaboration_mode_instructions include_environment_context include_environment_context_time include_permissions_instructions instructions js_repl_node_module_dirs js_repl_node_path log_dir marketplaces mcp_enterprise_managed_auth mcp_oauth_callback_port mcp_oauth_callback_url mcp_oauth_credentials_store mcp_optional_startup_grace_ms mcp_servers memories model model_auto_compact_token_limit model_auto_compact_token_limit_scope model_catalog_json model_context_window model_instructions_file model_post_turn_compact_threshold_percent model_provider model_providers model_reasoning_effort model_reasoning_summary model_verbosity notice notify openai_base_url orchestrator oss_provider otel permissions personality plan_mode_reasoning_effort plugins profile profiles project_doc_fallback_filenames project_doc_max_bytes project_root_markers projects realtime responses responses_api_metadata review_model rollout_trace sandbox_mode sandbox_workspace_write service_tier shell_environment_policy show_raw_agent_reasoning skills sqlite_home suppress_unstable_features_warning thread_unload_delay_secs tool_output_token_limit tool_suggest tools tui web_search windows"
	case "agents":
		return "* default_subagent_model default_subagent_reasoning_effort enabled interrupt_message job_max_runtime_seconds max_concurrent_threads_per_session max_depth max_threads"
	case "agents.*":
		return "config_file description nickname_candidates"
	case "analytics":
		return "enabled"
	case "approval_policy":
		return "granular"
	case "approval_policy.granular":
		return "mcp_elicitations request_permissions rules sandbox_approval skill_approval"
	case "apps":
		return "* _default"
	case "apps.*":
		return "approvals_reviewer default_tools_approval_mode default_tools_enabled destructive_enabled enabled links omit_tools_from open_world_enabled tools"
	case "apps.*.links":
		return "*"
	case "apps.*.links.*":
		return "approvals_reviewer default_tools_approval_mode"
	case "apps.*.tools":
		return "*"
	case "apps.*.tools.*":
		return "approval_mode approvals_reviewer enabled"
	case "apps._default":
		return "approvals_reviewer default_tools_approval_mode destructive_enabled enabled open_world_enabled"
	case "audio":
		return "microphone microphone_channel speaker"
	case "auto_review":
		return "circuit_break_action conversation_history_max_output_tokens experimental_conversation_history_prompt policy timeout_ms"
	case "browser_use":
		return "allow_history_access default_origin_policy origins"
	case "browser_use.default_origin_policy":
		return "access downloads full_cdp_access uploads"
	case "browser_use.origins":
		return "*"
	case "browser_use.origins.*":
		return "access downloads full_cdp_access uploads"
	case "cloud":
		return "skills"
	case "cloud.skills":
		return "enabled"
	case "code_mode":
		return "heartbeat_interval_s"
	case "computer_use":
		return "default_app_access macos windows"
	case "computer_use.macos":
		return "bundle_ids"
	case "computer_use.macos.bundle_ids":
		return "*"
	case "computer_use.windows":
		return "aumids exes"
	case "computer_use.windows.aumids":
		return "*"
	case "computer_use.windows.exes":
		return "access binary_name product_name publisher_name"
	case "desktop":
		return "**"
	case "experimental_thread_store":
		return "id type"
	case "features":
		return "agent_message_board agent_message_board_mcp analytics_plan_history api_key_cyber_access_programs api_key_model_discovery app_server_websocket_compression apply_patch_freeform apply_patch_preserve_line_endings apply_patch_streaming_events apps apps_early_resource_discovery apps_mcp_path_override apps_resource_links artifact async_compaction async_compaction_root_only auth_elicitation background_paginated_rollout_migration bedrock_setup_wizard browser_annotation_api browser_use browser_use_external browser_use_full_cdp_access catalog_apps_instructions chronicle cli_daybreak cli_resume_account_check code_mode code_mode_buffered_exec code_mode_host code_mode_host_grpc code_mode_host_output_truncation code_mode_interrupt code_mode_mcp_result_dedup code_mode_only code_mode_only_strict_3p_tools code_mode_prewarm code_mode_tool_description_first code_mode_tool_search codex_apps_mcp_2026_07_28 codex_git_commit codex_hooks collab collaboration_modes command_sessions_world_state compact_filesystem_context compaction_image_budget,proactive_audio_history_trimming computer_use concurrent_reasoning_summaries connector_tool_result_passthrough connectors content_item_kinds context_management credential_masking critical_path_timing current_time_reminder cwd_relative_turn_diffs daemon_auto_start daemon_updates daybreak_program_propagation default_mode_request_user_input defer_image_generation defer_mailbox_preemption deferred_executor deferred_tool_world_state elevated_windows_sandbox enable_experimental_windows_sandbox enable_fanout enable_mcp_apps enable_request_compression exec_permission_approvals executed_tool_call_metadata executor_capability_discovery executor_capability_discovery_v2 experimental_use_unified_exec_tool experimental_windows_sandbox external_agent_memory_import external_migration fast_mode file_backed_tool_audio gateway_setup_wizard gcp_setup_wizard goals guardian_approval guardian_conversation_history_tools guardian_denial_reconsideration guardian_enhanced_node_repl_transcripts guardian_ext guardian_include_additional_context guardian_native_action_framing guardian_native_multi_agent_history guardian_nested_approval_context guardian_node_repl_transcript_images guardian_recorded_items guardian_reuse_parent_compaction guardian_root_handoff_context guardian_trust_orchestrator_connectors guardianv2 guardianv2.thread_context guardianv2_decisions_comparison guardianv3 guardianv3.shadow_enabled hooks image_detail_original image_generation image_generation_animation image_resize_notice imagegenext in_app_browser in_app_chat in_app_dictation in_app_local_automation in_app_updates in_app_voice incremental_exec_tools incremental_tools incremental_tools_legacy incremental_tools_legacy_gcp instant_interrupt interrupt_on_cancel item_ids js_repl js_repl_tools_only local_thread_store_compression local_thread_store_shared_compression login_shell_package_path mcp_2026_07_28 mcp_connection_sharing mcp_lazy_stdio_startup mcp_oauth_refresh_coordination mcp_shared_repl_cwd mcp_tool_list_changed memories memory_tool mentions_v2 model_catalog_in_context multi_agent multi_agent_mode multi_agent_v2 multi_agent_v2_dynamic_tools multi_env_copy_file multi_environment_mcp network_proxy non_prefixed_mcp_tool_names nonfatal_clock_read_errors omit_app_server_notification_media omit_skill_descriptions output_token_replay per_environment_context personality plugin_discovery_prefetch plugin_hooks plugin_sharing plugins powershell_shell_version prediction_preserve_parent_tools prefer_mxc prefer_search_mcp prevent_idle_sleep psp realtime_conversation realtime_frames_local reasoning_effort_override recommended_plugins remote_compaction_v2 remote_control remote_models remote_plugin request_permissions request_permissions_tool request_rule resize_all_images respect_system_proxy responses_websockets responses_websockets_v2 restored_history_prewarm retain_client_developer_messages retain_client_tool_outputs rollout_budget runtime_agent_instances runtime_metrics safe_image_decoder search_tool secret_auth_storage send_async_message send_message_to_user_async shell_snapshot shell_snapshot_v2 shell_tool shell_zsh_fork simplified_selection_hints skill_catalog_deltas skill_env_var_dependency_prompt skill_mcp_dependency_install skill_search skip_host_skill_discovery sleep_tool sqlite stable_environment_tools standalone_web_search statsig_gates steer step_model_switching subagent_default_context_limits subagent_thread_environments suppress_model_change_announcements system_proxy_fallback telepathy terminal_resize_reflow terminal_visualization_instructions token_budget tool_call_mcp_elicitation tool_registry tool_search tool_search_always_defer_mcp_tools tool_suggest transcript_v2 truthful_environment_status tui_app_server tui_extensions_statusline tui_multi_backend tui_workspace ultrafast_mode unavailable_dummy_tools unbounded_connection_retries undo unified_exec unified_exec_tty unified_exec_zsh_fork unified_image_budget untrusted_as_tool_output use_agent_identity use_legacy_landlock use_linux_sandbox_bwrap use_xaa utc_environment_date view_image wake_on_agent_messages web_search web_search_cached web_search_indexed_default web_search_request windows_sandbox_service workspace_dependencies workspace_owner_usage_nudge worktrees write_stdin_approval"
	case "features.apps_mcp_path_override":
		return "enabled path"
	case "features.async_compaction":
		return "enabled model_async_compact_threshold_percent"
	case "features.code_mode":
		return "default_exec_yield_time_ms direct_only_tool_namespaces enabled excluded_tool_namespaces experimental_show_cell_overhead tool_input_schema_max_bytes"
	case "features.code_mode_host":
		return "disable_in_process_fallback enabled"
	case "features.context_management":
		return "experimental_mode"
	case "features.current_time_reminder":
		return "clock_source delivery_mode enabled reminder_interval_seconds sleep_tool"
	case "features.guardianv2":
		return "async_classifier_conversation_token_limit async_classifier_mode async_elastic_budgeting async_elastic_sections classifier_instructions enabled free_guardian max_action_tokens max_classifier_instruction_tokens max_parent_compaction_tokens max_tool_call_lag persist_scores reasoning_effort reuse_parent_compaction review_scope review_threshold sync_elastic_budgeting sync_elastic_sections thread_context transcript transcript_mode"
	case "features.guardianv2.async_elastic_sections":
		return "*"
	case "features.guardianv2.async_elastic_sections.*":
		return "max_section_entry_tokens max_total_section_tokens min_total_section_tokens nested_tool_names"
	case "features.guardianv2.review_scope":
		return "computer_use_only sandboxed_exec_commands"
	case "features.guardianv2.sync_elastic_sections":
		return "*"
	case "features.guardianv2.sync_elastic_sections.*":
		return "max_section_entry_tokens max_total_section_tokens min_total_section_tokens nested_tool_names"
	case "features.guardianv2.transcript":
		return "include_images max_message_entry_tokens max_message_transcript_tokens max_recent_non_user_entries max_tool_entry_tokens max_tool_transcript_tokens sources"
	case "features.guardianv3":
		return "shadow_board_limit_mib message_board_in_memory enabled shadow_enabled housekeeper reviewer max_instruction_tokens"
	case "features.guardianv3.housekeeper":
		return "routing_instructions batch_timeout_ms"
	case "features.guardianv3.reviewer":
		return "retrieval_instructions"
	case "features.multi_agent_v2":
		return "default_wait_timeout_ms disable_direct_message disable_native_tools enabled expose_spawn_agent_model_overrides expose_spawn_agent_service_tier hide_spawn_agent_metadata interrupt_at_item_boundary max_concurrent_threads_per_session max_wait_timeout_ms message_board_in_memory message_board_remote min_wait_timeout_ms multi_agent_mode_hint_text non_code_mode_only preserve_fork_prefix root_agent_usage_hint_text subagent_developer_instructions subagent_usage_hint_text tool_namespace usage_hint_enabled usage_hint_text wait_agent_enabled"
	case "features.multi_agent_v2.message_board_remote":
		return "bearer_token bearer_token_env_var url"
	case "features.network_proxy":
		return "allow_local_binding allow_upstream_proxy credential_broker credentials dangerously_allow_all_unix_sockets dangerously_allow_non_loopback_proxy domains enable_socks5 enable_socks5_udp enabled mode proxy_url socks_url transparent_tcp unix_sockets"
	case "features.network_proxy.credentials":
		return "*"
	case "features.network_proxy.credentials.*":
		return "auth env header patterns prefix url_prefix_from_env url_prefixes"
	case "features.network_proxy.domains":
		return "*"
	case "features.network_proxy.unix_sockets":
		return "*"
	case "features.non_prefixed_mcp_tool_names":
		return "enabled server_names"
	case "features.rollout_budget":
		return "enabled enforce_limit limit_budget limit_tokens prefill_token_weight reminder_at_context_start reminder_at_remaining_tokens sampling_token_weight"
	case "features.runtime_agent_instances":
		return "enabled mode"
	case "features.send_message_to_user_async":
		return "direct_only root_agent subagents"
	case "features.sleep_tool":
		return "enabled mode"
	case "features.token_budget":
		return "auto_compact_fallback_buffer_tokens auto_compact_fallback_prompt context_window_as_tool_output enabled guidance_message reminder_message_template reminder_threshold_tokens use_history_notes_extension"
	case "features.tool_registry":
		return "error_on_tool_collisions turn_metadata_includes_tool_info"
	case "feedback":
		return "enabled"
	case "ghost_snapshot":
		return "disable_warnings ignore_large_untracked_dirs ignore_large_untracked_files ignore_untracked_files_over_bytes large_untracked_dir_warning_threshold"
	case "goals":
		return "max_goal_token_budget"
	case "history":
		return "max_bytes persistence"
	case "hooks":
		return "Interrupt PermissionRequest PostCompact PostModelRequest PostToolUse PreCompact PreModelRequest PreToolUse SessionEnd SessionStart Stop SubagentStart SubagentStop UserPromptSubmit state"
	case "hooks.Interrupt":
		return "hooks matcher"
	case "hooks.Interrupt.hooks":
		return "additionalContextLimit async command commandWindows command_windows input onFailure server statusMessage timeout tool type"
	case "hooks.Interrupt.hooks.input":
		return "**"
	case "hooks.PermissionRequest":
		return "hooks matcher"
	case "hooks.PermissionRequest.hooks":
		return "additionalContextLimit async command commandWindows command_windows input onFailure server statusMessage timeout tool type"
	case "hooks.PermissionRequest.hooks.input":
		return "**"
	case "hooks.PostCompact":
		return "hooks matcher"
	case "hooks.PostCompact.hooks":
		return "additionalContextLimit async command commandWindows command_windows input onFailure server statusMessage timeout tool type"
	case "hooks.PostCompact.hooks.input":
		return "**"
	case "hooks.PostModelRequest":
		return "hooks matcher"
	case "hooks.PostModelRequest.hooks":
		return "additionalContextLimit async command commandWindows command_windows input onFailure server statusMessage timeout tool type"
	case "hooks.PostModelRequest.hooks.input":
		return "**"
	case "hooks.PostToolUse":
		return "hooks matcher"
	case "hooks.PostToolUse.hooks":
		return "additionalContextLimit async command commandWindows command_windows input onFailure server statusMessage timeout tool type"
	case "hooks.PostToolUse.hooks.input":
		return "**"
	case "hooks.PreCompact":
		return "hooks matcher"
	case "hooks.PreCompact.hooks":
		return "additionalContextLimit async command commandWindows command_windows input onFailure server statusMessage timeout tool type"
	case "hooks.PreCompact.hooks.input":
		return "**"
	case "hooks.PreModelRequest":
		return "hooks matcher"
	case "hooks.PreModelRequest.hooks":
		return "additionalContextLimit async command commandWindows command_windows input onFailure server statusMessage timeout tool type"
	case "hooks.PreModelRequest.hooks.input":
		return "**"
	case "hooks.PreToolUse":
		return "hooks matcher"
	case "hooks.PreToolUse.hooks":
		return "additionalContextLimit async command commandWindows command_windows input onFailure server statusMessage timeout tool type"
	case "hooks.PreToolUse.hooks.input":
		return "**"
	case "hooks.SessionEnd":
		return "hooks matcher"
	case "hooks.SessionEnd.hooks":
		return "additionalContextLimit async command commandWindows command_windows input onFailure server statusMessage timeout tool type"
	case "hooks.SessionEnd.hooks.input":
		return "**"
	case "hooks.SessionStart":
		return "hooks matcher"
	case "hooks.SessionStart.hooks":
		return "additionalContextLimit async command commandWindows command_windows input onFailure server statusMessage timeout tool type"
	case "hooks.SessionStart.hooks.input":
		return "**"
	case "hooks.Stop":
		return "hooks matcher"
	case "hooks.Stop.hooks":
		return "additionalContextLimit async command commandWindows command_windows input onFailure server statusMessage timeout tool type"
	case "hooks.Stop.hooks.input":
		return "**"
	case "hooks.SubagentStart":
		return "hooks matcher"
	case "hooks.SubagentStart.hooks":
		return "additionalContextLimit async command commandWindows command_windows input onFailure server statusMessage timeout tool type"
	case "hooks.SubagentStart.hooks.input":
		return "**"
	case "hooks.SubagentStop":
		return "hooks matcher"
	case "hooks.SubagentStop.hooks":
		return "additionalContextLimit async command commandWindows command_windows input onFailure server statusMessage timeout tool type"
	case "hooks.SubagentStop.hooks.input":
		return "**"
	case "hooks.UserPromptSubmit":
		return "hooks matcher"
	case "hooks.UserPromptSubmit.hooks":
		return "additionalContextLimit async command commandWindows command_windows input onFailure server statusMessage timeout tool type"
	case "hooks.UserPromptSubmit.hooks.input":
		return "**"
	case "hooks.state":
		return "*"
	case "hooks.state.*":
		return "enabled trusted_content_hash trusted_hash"
	case "marketplaces":
		return "*"
	case "marketplaces.*":
		return "auto_update last_revision last_updated ref source source_type sparse_paths"
	case "mcp_enterprise_managed_auth":
		return "idp"
	case "mcp_enterprise_managed_auth.idp":
		return "client_id client_secret issuer token_endpoint_auth_method"
	case "mcp_servers":
		return "*"
	case "mcp_servers.*":
		return "args auth bearer_token bearer_token_env_var command cwd default_tools_approval_mode disabled_tools enabled enabled_tools env env_http_headers env_vars environment_id http_headers http_headers_helper http_headers_helper_env_vars name oauth oauth_resource omit_tools_from required scopes startup_readiness startup_timeout_ms startup_timeout_sec supports_parallel_tool_calls tool_input_schema_max_bytes tool_timeout_sec tools url"
	case "mcp_servers.*.env":
		return "*"
	case "mcp_servers.*.env_http_headers":
		return "*"
	case "mcp_servers.*.env_vars":
		return "name source"
	case "mcp_servers.*.http_headers":
		return "*"
	case "mcp_servers.*.oauth":
		return "authorization_server_issuer callback_port callback_url client_id client_secret token_endpoint_auth_method"
	case "mcp_servers.*.tools":
		return "*"
	case "mcp_servers.*.tools.*":
		return "approval_mode output_token_limit"
	case "memories":
		return "consolidation_model consolidation_service_tier dedicated_tools disable_on_external_context dual_write extract_model generate_memories max_raw_memories_for_consolidation max_rollout_age_days max_rollouts_per_startup max_unused_days min_rate_limit_remaining_percent min_rollout_idle_hours no_memories_if_mcp_or_web_search use_memories version"
	case "model_providers":
		return "*"
	case "model_providers.*":
		return "auth aws base_url capabilities credential_file env_http_headers env_key env_key_instructions experimental_bearer_token gateway_oauth http_headers location model_catalog_url usage_url name project_id query_params request_max_retries requires_openai_auth stream_idle_timeout_ms stream_max_retries supports_standalone_web_search supports_websockets websocket_connect_timeout_ms wire_api"
	case "model_providers.*.auth":
		return "args command cwd refresh_interval_ms timeout_ms"
	case "model_providers.*.aws":
		return "auth_refresh credential_export profile region"
	case "model_providers.*.aws.auth_refresh":
		return "args command timeout_ms"
	case "model_providers.*.aws.credential_export":
		return "args command timeout_ms"
	case "model_providers.*.capabilities":
		return "cyber_access_programs external_web_access remote_compaction"
	case "model_providers.*.env_http_headers":
		return "*"
	case "model_providers.*.gateway_oauth":
		return "authorization_url client_id credential_export credentials_store delivery device_authorization_url openai_delivery redirect_port resource scopes token_url"
	case "model_providers.*.gateway_oauth.credential_export":
		return "args command timeout_ms"
	case "model_providers.*.gateway_oauth.delivery":
		return "kind name scheme"
	case "model_providers.*.http_headers":
		return "*"
	case "model_providers.*.query_params":
		return "*"
	case "notice":
		return "external_config_migration_prompts fast_default_opt_out hide_full_access_warning hide_gov_cloud_guidance hide_gpt-5.1-codex-max_migration_prompt hide_gpt5_1_migration_prompt hide_rate_limit_model_nudge hide_world_writable_warning model_migrations"
	case "notice.external_config_migration_prompts":
		return "home home_last_prompted_at project_last_prompted_at projects"
	case "notice.external_config_migration_prompts.project_last_prompted_at":
		return "*"
	case "notice.external_config_migration_prompts.projects":
		return "*"
	case "notice.model_migrations":
		return "*"
	case "orchestrator":
		return "mcp skills"
	case "orchestrator.mcp":
		return "enabled"
	case "orchestrator.skills":
		return "enabled"
	case "otel":
		return "environment exporter headers_helper headers_helper_refresh_interval_ms log_agent_responses log_guardian_assessments log_sse_deltas log_user_prompt metrics_exporter resource_attributes span_attributes tool_result trace_exporter tracestate"
	case "otel.exporter":
		return "otlp-grpc otlp-http"
	case "otel.exporter.otlp-grpc":
		return "endpoint headers tls"
	case "otel.exporter.otlp-grpc.headers":
		return "*"
	case "otel.exporter.otlp-grpc.tls":
		return "ca-certificate client-certificate client-private-key"
	case "otel.exporter.otlp-http":
		return "endpoint headers protocol tls"
	case "otel.exporter.otlp-http.headers":
		return "*"
	case "otel.exporter.otlp-http.tls":
		return "ca-certificate client-certificate client-private-key"
	case "otel.metrics_exporter":
		return "otlp-grpc otlp-http"
	case "otel.metrics_exporter.otlp-grpc":
		return "endpoint headers tls"
	case "otel.metrics_exporter.otlp-grpc.headers":
		return "*"
	case "otel.metrics_exporter.otlp-grpc.tls":
		return "ca-certificate client-certificate client-private-key"
	case "otel.metrics_exporter.otlp-http":
		return "endpoint headers protocol tls"
	case "otel.metrics_exporter.otlp-http.headers":
		return "*"
	case "otel.metrics_exporter.otlp-http.tls":
		return "ca-certificate client-certificate client-private-key"
	case "otel.resource_attributes", "otel.span_attributes":
		return "*"
	case "otel.tool_result":
		return "max_bytes"
	case "otel.trace_exporter":
		return "otlp-grpc otlp-http"
	case "otel.trace_exporter.otlp-grpc":
		return "endpoint headers tls"
	case "otel.trace_exporter.otlp-grpc.headers":
		return "*"
	case "otel.trace_exporter.otlp-grpc.tls":
		return "ca-certificate client-certificate client-private-key"
	case "otel.trace_exporter.otlp-http":
		return "endpoint headers protocol tls"
	case "otel.trace_exporter.otlp-http.headers":
		return "*"
	case "otel.trace_exporter.otlp-http.tls":
		return "ca-certificate client-certificate client-private-key"
	case "otel.tracestate":
		return "*"
	case "otel.tracestate.*":
		return "*"
	case "permissions":
		return "*"
	case "permissions.*":
		return "credentials description extends filesystem network workspace_roots"
	case "permissions.*.filesystem":
		return "* glob_scan_max_depth"
	case "permissions.*.filesystem.*":
		return "*"
	case "permissions.*.network":
		return "allow_local_binding allow_upstream_proxy dangerously_allow_all_unix_sockets dangerously_allow_non_loopback_proxy domains enable_socks5 enable_socks5_udp enabled mitm mode proxy_url socks_url transparent_tcp unix_sockets"
	case "permissions.*.network.domains":
		return "*"
	case "permissions.*.network.mitm":
		return "actions hooks version"
	case "permissions.*.network.mitm.actions":
		return "*"
	case "permissions.*.network.mitm.actions.*":
		return "aws_sigv4 body_secret_substitution inject_request_headers strip_request_headers"
	case "permissions.*.network.mitm.actions.*.aws_sigv4":
		return "access_key_id max_body_bytes placeholder_access_key_id port region secret_access_key service session_token"
	case "permissions.*.network.mitm.actions.*.aws_sigv4.access_key_id":
		return "env_var file"
	case "permissions.*.network.mitm.actions.*.aws_sigv4.secret_access_key":
		return "env_var file"
	case "permissions.*.network.mitm.actions.*.aws_sigv4.session_token":
		return "env_var file"
	case "permissions.*.network.mitm.actions.*.body_secret_substitution":
		return "max_body_bytes port replacements"
	case "permissions.*.network.mitm.actions.*.body_secret_substitution.replacements":
		return "placeholder secret"
	case "permissions.*.network.mitm.actions.*.body_secret_substitution.replacements.secret":
		return "env_var file"
	case "permissions.*.network.mitm.actions.*.inject_request_headers":
		return "name placeholder prefix secret_env_var secret_file"
	case "permissions.*.network.mitm.hooks":
		return "*"
	case "permissions.*.network.mitm.hooks.*":
		return "action body headers host methods path_prefixes ports query schemes"
	case "permissions.*.network.mitm.hooks.*.headers":
		return "*"
	case "permissions.*.network.mitm.hooks.*.query":
		return "*"
	case "permissions.*.network.unix_sockets":
		return "*"
	case "permissions.*.workspace_roots":
		return "*"
	case "plugins":
		return "* _default"
	case "plugins.*":
		return "apps auto_provision enabled mcp_servers release_id remote_plugin_id"
	case "plugins.*.apps":
		return "*"
	case "plugins.*.apps.*":
		return "approvals_reviewer default_tools_approval_mode default_tools_enabled destructive_enabled enabled links omit_tools_from open_world_enabled tools"
	case "plugins.*.apps.*.links":
		return "*"
	case "plugins.*.apps.*.links.*":
		return "approvals_reviewer default_tools_approval_mode"
	case "plugins.*.apps.*.tools":
		return "*"
	case "plugins.*.apps.*.tools.*":
		return "approval_mode approvals_reviewer enabled"
	case "plugins.*.mcp_servers":
		return "*"
	case "plugins.*.mcp_servers.*":
		return "default_tools_approval_mode disabled_tools ema_auth enabled enabled_tools tools"
	case "plugins.*.mcp_servers.*.ema_auth":
		return "**"
	case "plugins.*.mcp_servers.*.tools":
		return "*"
	case "plugins.*.mcp_servers.*.tools.*":
		return "approval_mode output_token_limit"
	case "plugins._default":
		return "enabled"
	case "profiles":
		return "*"
	case "profiles.*":
		return "analytics approval_policy approvals_reviewer chatgpt_base_url experimental_compact_prompt_file experimental_use_unified_exec_tool features include_apps_instructions include_collaboration_mode_instructions include_environment_context include_environment_context_time include_permissions_instructions js_repl_node_module_dirs js_repl_node_path model model_catalog_json model_instructions_file model_provider model_reasoning_effort model_reasoning_summary model_verbosity oss_provider personality plan_mode_reasoning_effort sandbox_mode service_tier tools tui web_search windows"
	case "profiles.*.analytics":
		return "enabled"
	case "profiles.*.approval_policy":
		return "granular"
	case "profiles.*.approval_policy.granular":
		return "mcp_elicitations request_permissions rules sandbox_approval skill_approval"
	case "profiles.*.features":
		return "agent_message_board agent_message_board_mcp analytics_plan_history api_key_cyber_access_programs api_key_model_discovery app_server_websocket_compression apply_patch_freeform apply_patch_preserve_line_endings apply_patch_streaming_events apps apps_early_resource_discovery apps_mcp_path_override apps_resource_links artifact async_compaction async_compaction_root_only auth_elicitation background_paginated_rollout_migration bedrock_setup_wizard browser_annotation_api browser_use browser_use_external browser_use_full_cdp_access catalog_apps_instructions chronicle cli_daybreak cli_resume_account_check code_mode code_mode_buffered_exec code_mode_host code_mode_host_grpc code_mode_host_output_truncation code_mode_interrupt code_mode_mcp_result_dedup code_mode_only code_mode_only_strict_3p_tools code_mode_prewarm code_mode_tool_description_first code_mode_tool_search codex_apps_mcp_2026_07_28 codex_git_commit codex_hooks collab collaboration_modes command_sessions_world_state compact_filesystem_context compaction_image_budget,proactive_audio_history_trimming computer_use concurrent_reasoning_summaries connector_tool_result_passthrough connectors content_item_kinds context_management credential_masking critical_path_timing current_time_reminder cwd_relative_turn_diffs daemon_auto_start daemon_updates daybreak_program_propagation default_mode_request_user_input defer_image_generation defer_mailbox_preemption deferred_executor deferred_tool_world_state elevated_windows_sandbox enable_experimental_windows_sandbox enable_fanout enable_mcp_apps enable_request_compression exec_permission_approvals executed_tool_call_metadata executor_capability_discovery executor_capability_discovery_v2 experimental_use_unified_exec_tool experimental_windows_sandbox external_agent_memory_import external_migration fast_mode file_backed_tool_audio gateway_setup_wizard gcp_setup_wizard goals guardian_approval guardian_conversation_history_tools guardian_denial_reconsideration guardian_enhanced_node_repl_transcripts guardian_ext guardian_include_additional_context guardian_native_action_framing guardian_native_multi_agent_history guardian_nested_approval_context guardian_node_repl_transcript_images guardian_recorded_items guardian_reuse_parent_compaction guardian_root_handoff_context guardian_trust_orchestrator_connectors guardianv2 guardianv2.thread_context guardianv2_decisions_comparison guardianv3 guardianv3.shadow_enabled hooks image_detail_original image_generation image_generation_animation image_resize_notice imagegenext in_app_browser in_app_chat in_app_dictation in_app_local_automation in_app_updates in_app_voice incremental_exec_tools incremental_tools incremental_tools_legacy incremental_tools_legacy_gcp instant_interrupt interrupt_on_cancel item_ids js_repl js_repl_tools_only local_thread_store_compression local_thread_store_shared_compression login_shell_package_path mcp_2026_07_28 mcp_connection_sharing mcp_lazy_stdio_startup mcp_oauth_refresh_coordination mcp_shared_repl_cwd mcp_tool_list_changed memories memory_tool mentions_v2 model_catalog_in_context multi_agent multi_agent_mode multi_agent_v2 multi_agent_v2_dynamic_tools multi_env_copy_file multi_environment_mcp network_proxy non_prefixed_mcp_tool_names nonfatal_clock_read_errors omit_app_server_notification_media omit_skill_descriptions output_token_replay per_environment_context personality plugin_discovery_prefetch plugin_hooks plugin_sharing plugins powershell_shell_version prediction_preserve_parent_tools prefer_mxc prefer_search_mcp prevent_idle_sleep psp realtime_conversation realtime_frames_local reasoning_effort_override recommended_plugins remote_compaction_v2 remote_control remote_models remote_plugin request_permissions request_permissions_tool request_rule resize_all_images respect_system_proxy responses_websockets responses_websockets_v2 restored_history_prewarm retain_client_developer_messages retain_client_tool_outputs rollout_budget runtime_agent_instances runtime_metrics safe_image_decoder search_tool secret_auth_storage send_async_message send_message_to_user_async shell_snapshot shell_snapshot_v2 shell_tool shell_zsh_fork simplified_selection_hints skill_catalog_deltas skill_env_var_dependency_prompt skill_mcp_dependency_install skill_search skip_host_skill_discovery sleep_tool sqlite stable_environment_tools standalone_web_search statsig_gates steer step_model_switching subagent_default_context_limits subagent_thread_environments suppress_model_change_announcements system_proxy_fallback telepathy terminal_resize_reflow terminal_visualization_instructions token_budget tool_call_mcp_elicitation tool_registry tool_search tool_search_always_defer_mcp_tools tool_suggest transcript_v2 truthful_environment_status tui_app_server tui_extensions_statusline tui_multi_backend tui_workspace ultrafast_mode unavailable_dummy_tools unbounded_connection_retries undo unified_exec unified_exec_tty unified_exec_zsh_fork unified_image_budget untrusted_as_tool_output use_agent_identity use_legacy_landlock use_linux_sandbox_bwrap use_xaa utc_environment_date view_image wake_on_agent_messages web_search web_search_cached web_search_indexed_default web_search_request windows_sandbox_service workspace_dependencies workspace_owner_usage_nudge worktrees write_stdin_approval"
	case "profiles.*.features.apps_mcp_path_override":
		return "enabled path"
	case "profiles.*.features.async_compaction":
		return "enabled model_async_compact_threshold_percent"
	case "profiles.*.features.code_mode":
		return "default_exec_yield_time_ms direct_only_tool_namespaces enabled excluded_tool_namespaces experimental_show_cell_overhead tool_input_schema_max_bytes"
	case "profiles.*.features.code_mode_host":
		return "disable_in_process_fallback enabled"
	case "profiles.*.features.context_management":
		return "experimental_mode"
	case "profiles.*.features.current_time_reminder":
		return "clock_source delivery_mode enabled reminder_interval_seconds sleep_tool"
	case "profiles.*.features.guardianv2":
		return "async_classifier_conversation_token_limit async_classifier_mode async_elastic_budgeting async_elastic_sections classifier_instructions enabled free_guardian max_action_tokens max_classifier_instruction_tokens max_parent_compaction_tokens max_tool_call_lag persist_scores reasoning_effort reuse_parent_compaction review_scope review_threshold sync_elastic_budgeting sync_elastic_sections thread_context transcript transcript_mode"
	case "profiles.*.features.guardianv2.async_elastic_sections":
		return "*"
	case "profiles.*.features.guardianv2.async_elastic_sections.*":
		return "max_section_entry_tokens max_total_section_tokens min_total_section_tokens nested_tool_names"
	case "profiles.*.features.guardianv2.review_scope":
		return "computer_use_only sandboxed_exec_commands"
	case "profiles.*.features.guardianv2.sync_elastic_sections":
		return "*"
	case "profiles.*.features.guardianv2.sync_elastic_sections.*":
		return "max_section_entry_tokens max_total_section_tokens min_total_section_tokens nested_tool_names"
	case "profiles.*.features.guardianv2.transcript":
		return "include_images max_message_entry_tokens max_message_transcript_tokens max_recent_non_user_entries max_tool_entry_tokens max_tool_transcript_tokens sources"
	case "profiles.*.features.guardianv3":
		return "shadow_board_limit_mib message_board_in_memory enabled shadow_enabled housekeeper reviewer max_instruction_tokens"
	case "profiles.*.features.guardianv3.housekeeper":
		return "routing_instructions batch_timeout_ms"
	case "profiles.*.features.guardianv3.reviewer":
		return "retrieval_instructions"
	case "profiles.*.features.multi_agent_v2":
		return "default_wait_timeout_ms disable_direct_message disable_native_tools enabled expose_spawn_agent_model_overrides expose_spawn_agent_service_tier hide_spawn_agent_metadata interrupt_at_item_boundary max_concurrent_threads_per_session max_wait_timeout_ms message_board_in_memory message_board_remote min_wait_timeout_ms multi_agent_mode_hint_text non_code_mode_only preserve_fork_prefix root_agent_usage_hint_text subagent_developer_instructions subagent_usage_hint_text tool_namespace usage_hint_enabled usage_hint_text wait_agent_enabled"
	case "profiles.*.features.multi_agent_v2.message_board_remote":
		return "bearer_token bearer_token_env_var url"
	case "profiles.*.features.network_proxy":
		return "allow_local_binding allow_upstream_proxy credential_broker credentials dangerously_allow_all_unix_sockets dangerously_allow_non_loopback_proxy domains enable_socks5 enable_socks5_udp enabled mode proxy_url socks_url transparent_tcp unix_sockets"
	case "profiles.*.features.network_proxy.credentials":
		return "*"
	case "profiles.*.features.network_proxy.credentials.*":
		return "auth env header patterns prefix url_prefix_from_env url_prefixes"
	case "profiles.*.features.network_proxy.domains":
		return "*"
	case "profiles.*.features.network_proxy.unix_sockets":
		return "*"
	case "profiles.*.features.non_prefixed_mcp_tool_names":
		return "enabled server_names"
	case "profiles.*.features.rollout_budget":
		return "enabled enforce_limit limit_budget limit_tokens prefill_token_weight reminder_at_context_start reminder_at_remaining_tokens sampling_token_weight"
	case "profiles.*.features.runtime_agent_instances":
		return "enabled mode"
	case "profiles.*.features.send_message_to_user_async":
		return "direct_only root_agent subagents"
	case "profiles.*.features.sleep_tool":
		return "enabled mode"
	case "profiles.*.features.token_budget":
		return "auto_compact_fallback_buffer_tokens auto_compact_fallback_prompt context_window_as_tool_output enabled guidance_message reminder_message_template reminder_threshold_tokens use_history_notes_extension"
	case "profiles.*.features.tool_registry":
		return "error_on_tool_collisions turn_metadata_includes_tool_info"
	case "profiles.*.tools":
		return "experimental_request_user_input update_plan web_search"
	case "profiles.*.tools.experimental_request_user_input":
		return "enabled"
	case "profiles.*.tools.update_plan":
		return "enabled"
	case "profiles.*.tools.web_search":
		return "allowed_domains context_size location"
	case "profiles.*.tools.web_search.location":
		return "city country region timezone"
	case "profiles.*.tui":
		return "session_picker_view whimsy"
	case "profiles.*.windows":
		return "allow_mxc sandbox"
	case "projects":
		return "*"
	case "projects.*":
		return "trust_level"
	case "realtime":
		return "transport type version voice"
	case "responses":
		return "process_mode"
	case "responses_api_metadata":
		return "*"
	case "rollout_trace":
		return "max_bytes max_payload_bytes"
	case "sandbox_workspace_write":
		return "exclude_slash_tmp exclude_tmpdir_env_var network_access writable_roots"
	case "shell_environment_policy":
		return "exclude experimental_use_profile filters ignore_default_excludes include_only inherit set"
	case "shell_environment_policy.filters":
		return "*"
	case "shell_environment_policy.set":
		return "*"
	case "skills":
		return "bundled config include_instructions max_context_tokens"
	case "skills.bundled":
		return "enabled"
	case "skills.config":
		return "enabled name path"
	case "tool_suggest":
		return "disabled_tools discoverables"
	case "tool_suggest.disabled_tools":
		return "id type"
	case "tool_suggest.discoverables":
		return "id type"
	case "tools":
		return "experimental_request_user_input update_plan web_search"
	case "tools.experimental_request_user_input":
		return "enabled"
	case "tools.update_plan":
		return "enabled"
	case "tools.web_search":
		return "allowed_domains context_size location"
	case "tools.web_search.location":
		return "city country region timezone"
	case "tui":
		return "agents_overview_grouping alternate_screen animations auto_recap close_command_center_on_chat_switch collapse_turn_details copy_on_select copy_on_select_clear_selection default_hosts disable_paste_burst effects fullscreen_transcript keymap max_conversation_width model_availability_nux mouse_scroll_speed notification_condition notification_method notifications pet pet_anchor presets question_esc_back raw_output_mode rendering resume_cwd right_click_paste screen_reader_detection_done session_picker_view show_server_version_notice show_tooltips sidebar_width_percent status_line status_line_provider status_line_use_colors terminal_resize_reflow_max_rows terminal_title theme vim_mode_default whimsy"
	case "tui.default_hosts":
		return "*"
	case "tui.default_hosts.*":
		return "*"
	case "tui.effects":
		return "effort progress shimmer starfield title welcome"
	case "tui.keymap":
		return "agents approval chat composer editor global list pager vim_normal vim_operator vim_search vim_text_object"
	case "tui.keymap.agents":
		return "archive delete fork hide new_task new_worktree next_group previous_group rename resume search stop toggle_grouping toggle_pin"
	case "tui.keymap.approval":
		return "approve approve_for_prefix approve_for_session cancel decline deny open_fullscreen open_thread"
	case "tui.keymap.chat":
		return "decrease_reasoning_effort edit_queued_message increase_reasoning_effort interrupt_turn next_permission_mode open_presets previous_permission_mode prompt_stack_back scroll_down scroll_up skip_question toggle_voice toggle_voice_mute"
	case "tui.keymap.composer":
		return "history_search_next history_search_previous queue redo submit toggle_shortcuts undo"
	case "tui.keymap.editor":
		return "delete_backward delete_backward_word delete_forward delete_forward_word insert_newline kill_line_end kill_line_start kill_whole_line move_down move_left move_line_end move_line_start move_right move_up move_word_left move_word_right yank"
	case "tui.keymap.global":
		return "change_host choose_cloud_environment clear_terminal close_sidebar_tab copy equalize_pane_widths find_transcript focus_activity focus_main_composer focus_pane_left focus_pane_right focus_sidebar_content focus_sidebar_tabs hide_pane leader maximize_pane_width minimize_pane_width move_divider_left move_divider_right open_agents open_external_editor open_transcript queue resize_panes select_transcript sidebar_down sidebar_up submit toggle_fast_mode toggle_pane_zoom toggle_raw_output toggle_shortcuts toggle_side_conversation toggle_vim_mode"
	case "tui.keymap.list":
		return "accept cancel jump_bottom jump_top move_down move_left move_right move_up page_down page_up"
	case "tui.keymap.pager":
		return "close close_transcript find half_page_down half_page_up jump_bottom jump_top mark_markdown page_down page_up scroll_down scroll_up"
	case "tui.keymap.vim_normal":
		return "append_after_cursor append_line_end cancel_operator change_to_line_end delete_char delete_char_backward delete_to_line_end enter_insert enter_replace_mode find_backward find_forward insert_line_start jump_bottom jump_top move_down move_left move_line_end move_line_start move_right move_up move_word_backward move_word_end move_word_forward open_line_above open_line_below paste_after paste_before redo repeat_last_change replace_char start_change_operator start_delete_operator start_yank_operator substitute_char substitute_line till_backward till_forward toggle_case undo yank_line"
	case "tui.keymap.vim_operator":
		return "cancel delete_line motion_down motion_find_backward motion_find_forward motion_jump_bottom motion_jump_top motion_left motion_line_end motion_line_start motion_right motion_till_backward motion_till_forward motion_up motion_word_backward motion_word_end motion_word_forward select_around_text_object select_inner_text_object yank_line"
	case "tui.keymap.vim_search":
		return "backward forward next previous"
	case "tui.keymap.vim_text_object":
		return "backtick big_word braces brackets cancel double_quote parentheses single_quote word"
	case "tui.model_availability_nux":
		return "*"
	case "tui.presets":
		return "*"
	case "tui.presets.*":
		return "input label"
	case "tui.rendering":
		return "lists math mermaid tables"
	case "tui.status_line_provider":
		return "server tool"
	case "windows":
		return "allow_mxc sandbox"
	}
	return ""
}
