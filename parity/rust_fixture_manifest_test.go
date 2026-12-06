package parity

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

type rustFixtureRoot struct {
	Path     string
	Files    int
	Owner    string
	Focus    string
	Required []string
}

func TestRustGoldenFixtureRootsSnapshot(t *testing.T) {
	root := rustSnapshotRoot(t)
	for _, entry := range rustGoldenFixtureRootsSnapshot() {
		if entry.Path == "" || entry.Owner == "" || entry.Focus == "" || entry.Files <= 0 {
			t.Fatalf("incomplete Rust fixture root manifest entry: %#v", entry)
		}
		abs := filepath.Join(root, filepath.FromSlash(entry.Path))
		info, err := os.Stat(abs)
		if err != nil {
			t.Fatalf("Rust fixture root %s missing: %v", entry.Path, err)
		}
		if !info.IsDir() {
			t.Fatalf("Rust fixture root %s is not a directory", entry.Path)
		}
		files := countFilesRecursive(t, abs)
		if files != entry.Files {
			t.Fatalf("Rust fixture root %s file-count drift: got %d want %d", entry.Path, files, entry.Files)
		}
		for _, required := range entry.Required {
			path := filepath.Join(root, filepath.FromSlash(required))
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("required Rust fixture %s missing for root %s: %v", required, entry.Path, err)
			}
		}
	}
}

func rustGoldenFixtureRootsSnapshot() []rustFixtureRoot {
	return []rustFixtureRoot{
		{
			Path: "cli/tests",
			// Upstream grew the CLI suite with the daemon package replacement,
			// background-server fixtures (#45558/#45580/#46117), and the remote
			// workspace-root rejection snapshot (#46494), plus the doctor
			// filesystem-path diagnostics snapshots (#46543). This pass adds the
			// exec-server PID-namespace and WebSocket-auth suites (#47989,
			// #47601) and the doctor path-safety config/database snapshots
			// (#47886/#47887), plus the isolated executable fixture helper
			// (#48213).
			// Re-pinned to upstream a6bd19261c (#48491): the restrictive Windows
			// launcher adds the embedded-fallback warning snapshot.
			// Re-anchored to upstream 4d3ed3f3b4: the CLI suite gained the
			// rollout-trace reducer, queued-message and NFS-database migration
			// fixtures plus their support modules.
			// Re-anchored to upstream 68b67f0ff4: `codex doctor --network-only`
			// added the human success and config-failure snapshots (#57606).
			// Re-anchored to upstream 188940258d: the remote-exec suite and its
			// shared helper joined cli/tests (#63462).
			// Re-anchored to upstream afe555b9d3: one more CLI fixture joined the
			// directory in the 3f65e9f131..afe555b9d3 window.
			// Re-anchored to upstream 3ce8141ab3: the CLI test directory lost one
			// fixture across the candidate window.
			Files: 54,
			Owner: "cli, app",
			Focus: "CLI help, hidden commands, feature flags, MCP/plugin/login flows",
			Required: []string{
				"cli/tests/features.rs",
				"cli/tests/mcp_list.rs",
				"cli/tests/plugin_cli.rs",
				"cli/tests/doctor_enterprise_network.rs",
				"cli/tests/exec_server_websocket_auth.rs",
				"cli/tests/exec_server/pid_namespace_tests.rs",
				"cli/tests/snapshots/doctor_path_safety__doctor_config_not_found.snap",
				"cli/tests/snapshots/daemon_startup__restrictive_launcher_warning.snap",
			},
		},
		{
			Path:  "exec/tests",
			Files: 24,
			Owner: "exec, app",
			Focus: "exec JSON output, prompt/stdin, output schema, resume, sandbox, hooks",
			Required: []string{
				"exec/tests/event_processor_with_json_output.rs",
				"exec/tests/suite/output_schema.rs",
				"exec/tests/suite/prompt_stdin.rs",
			},
		},
		{
			Path:  "exec/tests/suite",
			Files: 21,
			Owner: "exec",
			Focus: "codex exec end-to-end suite cases",
			Required: []string{
				"exec/tests/suite/approval_policy.rs",
				"exec/tests/suite/resume.rs",
				"exec/tests/suite/server_error_exit.rs",
			},
		},
		{
			Path: "app-server/tests/suite/v2",
			// #45495/#45812/#46020 added the login-requirement, workspace
			// routing and rollout-compression fixtures; #46562 added the
			// system-proxy bootstrap suite.
			// This pass adds the plugin-metadata, mcp-resource,
			// thread-settings, project, environment and executor
			// bearer-token fixtures (#46917-#48004), plus the negotiated
			// WebSocket compression integration fixture (#54930/#54949).
			// Re-anchored to upstream 4d3ed3f3b4: the v2 suite also gained the
			// account-enterprise, GCP/Bedrock, guardian, critical-path, thread
			// sample/unload and MCP connection-sharing fixtures from the
			// intervening sync windows.
			// Re-anchored to upstream 9018f3a3: #60620 added the compacted-parent
			// pending-tool-call thread/sample snapshot.
			// Re-anchored to upstream afe555b9d3: one v2 fixture joined in the
			// 3f65e9f131..afe555b9d3 window.
			Files: 195,
			Owner: "appserver",
			Focus: "JSON-RPC v2 protocol and runtime fixtures",
			Required: []string{
				"app-server/tests/suite/v2/initialize.rs",
				"app-server/tests/suite/v2/output_schema.rs",
				"app-server/tests/suite/v2/turn_start.rs",
			},
		},
		{
			Path: "core/tests/suite",
			// Upstream added core/tests/suite/step_settings/code_mode_notifications.rs
			// and mcp_ema_config.rs while retiring one earlier fixture (#44865,
			// #44832); #44915 then removed two thread/rollback snapshots. None
			// of them touch the voice surface. #44934 later added
			// scenarios.rs plus two Astra scenario snapshots.
			// #44948 added two more scenarios snapshots (async questions,
			// plugin refresh).
			// #45185 added core/tests/suite/direct_tool_metadata.rs.
			// #45982-#46335 added the app-tool-exposure, managed-thread,
			// subagent-elicitation, multi-agent tool-description,
			// pending-input-persistence, guardian sender/cached-score/
			// checkpoint-migration and canonical-plugin-connector fixtures.
			// #46490 then added core/tests/suite/gateway_auth.rs.
			// #46509/#46508 then added the guardian-persistence and
			// models-cache-auth suites.
			// #46539 then added core/tests/suite/command_lifecycle_tests.rs.
			// #46555/#46556/#46562 added the executor-registration, step-settings
			// and network-approval core suites.
			// This pass adds the network-policy, gateway-auth, guardian
			// authorization, agent-controller, message-board, prewarm,
			// tool-observation-budget, retry-after, mxc and patrol suites
			// (#47017-#47989).
			// #48135 then added core/tests/suite/pending_input.rs.
			// #48141 added the astra_input_interrupts_response scenario snapshot.
			// #48224 added core/tests/suite/compact_program_tests.rs (the
			// model/access-program compaction pairs).
			// #48353 added the cloud-skills-across-executor-readiness snapshot.
			// #51678 then moved windows_sandbox.rs out to core/tests/windows_sandbox.rs
			// (round-89 pin advance to 95ec468619), so the suite loses one file.
			// #54654 then added the dynamic-tool parallel-execution suite and its
			// CodeModeOnly/Direct MCP tool-discovery snapshots (round-91 pin
			// advance to e16b631d08), so the suite grows by three files.
			// #54961 added the parent-completion-wakes-idle-root scenario
			// snapshot.
			// Re-anchored to upstream 4d3ed3f3b4: the core suite absorbed the
			// mailbox, guardian, incremental-tool, MCP-EMA/sharing, skill-catalog
			// dedup, critical-path, GCP/Bedrock, hooks-CWD and remote-environment
			// fixtures landed across the intervening sync windows.
			// Re-anchored to upstream e8e6a922c0: `scenarios_reserved_spawn.rs`
			// (#57586) plus the reserved-child fixtures landed in this window.
			// Round-today re-anchor to a7a9d82f: #60461 added
			// skills_extension/discovery_grants_tests.rs.
			// Re-anchored to upstream 9018f3a3: #60665 added the mixed MCP
			// content Code Mode scenario snapshot.
			// #61017 added core/tests/suite/reasoning_replay_metrics.rs.
			// Re-anchored to upstream a394ff9cf6: #61372/#61480/#61619 added
			// the transparent-TCP, realtime-history and archive-command-center
			// suites and snapshots.
			// Re-anchored to upstream 59ac39addb: five fixtures joined
			// core/tests/suite across the Guardian and subagent windows.
			// Re-anchored to upstream 188940258d: the encrypted-hook and
			// remote-exec suites joined core/tests/suite.
			// Re-anchored to upstream 1985925638: #63533 added the
			// client_websockets_catalog_etag and models_etag_responses suites.
			// Re-anchored to upstream afe555b9d3: the window added two core-suite
			// fixtures.
			Files: 529,
			Owner: "turn, model, tool, session",
			Focus: "core agent loop, model client, session, tools, sandbox, resume",
			Required: []string{
				"core/tests/suite/request_compression.rs",
				"core/tests/suite/review.rs",
				"core/tests/suite/compact_program_tests.rs",
				"core/tests/suite/turn_state.rs",
				"core/tests/suite/unified_exec.rs",
			},
		},
		{
			Path: "tui/src/chatwidget/tests",
			// Upstream grew the chatwidget suite with the async question reply
			// coverage (#46486) and the MCP-startup review plus exploration
			// grouping coverage (#46493/#46487/#46492).
			// #46503/#46504 then added the theme-picker and model-display-name
			// coverage; #46574/#46565 added the question-notification and
			// activity-group ordering coverage; #46709/#46710 then added the
			// exec-flow compact-exploration helpers plus the replay tests, and
			// #46711/#46731/#46732/#46734 added the history-projection,
			// dynamic-activity, transcript-copy and transcript-composer suites.
			// This pass adds the prompt-suggestion, transcript-search,
			// startup-warning, warnings-viewer and effect-toggle coverage.
			// Re-anchored to upstream 4d3ed3f3b4 for the two chatwidget
			// fixtures added by the parallel TUI lane's upstream window.
			Files: 145,
			Owner: "tui",
			Focus: "chat widget behavior and snapshot coverage",
			Required: []string{
				"tui/src/chatwidget/tests/approval_requests.rs",
				"tui/src/chatwidget/tests/composer_submission.rs",
				"tui/src/chatwidget/tests/status_and_layout.rs",
			},
		},
		{
			Path: "tui/src/chatwidget/tests/snapshots",
			// #46574/#46565 added the question-notification and activity-group
			// ordering snapshots; #46711/#46731/#46732/#46734 added the
			// history-projection, dynamic-activity and transcript-copy ones.
			// This pass adds the prompt-suggestion, transcript-search,
			// warnings-viewer and markdown/effect snapshot set.
			// Re-anchored to upstream 4d3ed3f3b4: the chatwidget snapshot root
			// gained one fixture alongside the two new tests.
			Files: 85,
			Owner: "tui",
			Focus: "Rust terminal snapshot goldens",
			Required: []string{
				"tui/src/chatwidget/tests/snapshots/codex_tui__chatwidget__tests__approval_requests__exec_approval_modal_exec.snap",
			},
		},
		{
			// This pass adds the advertised-identity and model-specific
			// description coverage (#47118/#47642/#47670/#47981).
			Path: "tools/src",
			// Re-anchored to upstream 4d3ed3f3b4: the tools crate gained the
			// catalog tool-message and functions-namespace prefix modules.
			Files: 44,
			Owner: "tool, turn",
			Focus: "tool schemas, dynamic tools, MCP tools, tool search",
			Required: []string{
				"tools/src/json_schema_tests.rs",
				"tools/src/tool_search_tests.rs",
				"tools/src/tool_spec_tests.rs",
			},
		},
	}
}

func countFilesRecursive(t *testing.T, root string) int {
	t.Helper()
	count := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			count++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir(%s) error = %v", root, err)
	}
	return count
}
