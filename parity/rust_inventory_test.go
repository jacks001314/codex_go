package parity

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestRustTopLevelDirectoryInventory(t *testing.T) {
	root := rustSnapshotRoot(t)
	got := rustTopLevelDirectories(t, root)
	want := rustTopLevelDirectoriesSnapshot()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Rust top-level directory inventory drift; missing=%v unexpected=%v gotCount=%d wantCount=%d", missingStrings(want, got), missingStrings(got, want), len(got), len(want))
	}
}

func TestGoTopLevelDirectoryInventory(t *testing.T) {
	got := goTopLevelDirectories(t, filepath.Join(".."))
	want := goTopLevelDirectoriesSnapshot()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Go top-level directory inventory drift; missing=%v unexpected=%v gotCount=%d wantCount=%d", missingStrings(want, got), missingStrings(got, want), len(got), len(want))
	}
}

func rustTopLevelDirectories(t *testing.T, root string) []string {
	t.Helper()
	dirs := collectTopLevelDirectories(t, root)
	out := dirs[:0]
	for _, dir := range dirs {
		if dir != "target" {
			out = append(out, dir)
		}
	}
	return out
}

func goTopLevelDirectories(t *testing.T, root string) []string {
	t.Helper()
	dirs := collectTopLevelDirectories(t, root)
	tracked := gitTrackedTopLevelNames(t, root)
	ignored := map[string]bool{
		"bin":          true,
		"cmd":          true,
		"deliverables": true,
		"docs":         true,
		"dist":         true,
		"npm":          true,
		"scripts":      true,
		"sdktests":     true,
		"tmp":          true,
		"update":       true,
		"vscodetests":  true,
	}
	packages := dirs[:0]
	for _, dir := range dirs {
		if dir[0] == '.' || ignored[dir] {
			continue
		}
		// Untracked scratch directories (local dumps, attachment stores) are
		// not part of the module layout the snapshot pins, so a dirty working
		// tree must not look like layout drift.
		if tracked != nil && !tracked[dir] {
			continue
		}
		packages = append(packages, dir)
	}
	return packages
}

// gitTrackedTopLevelNames returns the top-level path components git tracks
// under root, or nil when git is unavailable or root is not a repository.
func gitTrackedTopLevelNames(t *testing.T, root string) map[string]bool {
	t.Helper()
	out, err := exec.Command("git", "-C", root, "ls-files", "-z").Output()
	if err != nil {
		return nil
	}
	names := make(map[string]bool)
	for _, path := range strings.Split(string(out), "\x00") {
		if path == "" {
			continue
		}
		if idx := strings.IndexByte(path, '/'); idx > 0 {
			names[path[:idx]] = true
			continue
		}
		names[path] = true
	}
	return names
}

func collectTopLevelDirectories(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("ReadDir(%s) error = %v", root, err)
	}
	dirs := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dirs = append(dirs, entry.Name())
	}
	sort.Strings(dirs)
	return dirs
}

func rustTopLevelDirectoriesSnapshot() []string {
	return []string{
		".cargo",
		".config",
		"agent-graph-store",
		"agent-identity",
		"agent-message-board-client",
		"agent-message-board-host",
		"agent-roles",
		"analytics",
		"ansi-escape",
		"app-server",
		"app-server-client",
		"app-server-daemon",
		"app-server-protocol",
		"app-server-protocol-noop-macros",
		"app-server-remote-client",
		"app-server-test-client",
		"app-server-transport",
		"apply-patch",
		"arg0",
		"async-utils",
		"attachment-store",
		"aws-auth",
		"backend-client",
		"build-info",
		"bwrap",
		"chatgpt",
		"cli",
		"cloud-client",
		"cloud-config",
		"cloud-tasks",
		"cloud-tasks-client",
		"cloud-tasks-mock-client",
		"code-mode",
		"code-mode-host",
		"code-mode-protocol",
		"code-mode-runtime",
		"codex-api",
		"codex-backend-openapi-models",
		"codex-client",
		"codex-experimental-api-macros",
		"codex-home",
		"codex-mcp",
		"collaboration-mode-templates",
		"config",
		"config-schema",
		"connectors",
		"context-fragments",
		"core",
		"core-api",
		"core-plugin-common",
		"core-plugins",
		"diagnostics",
		"direct-tool-timing",
		"docs",
		"exec",
		"exec-server",
		"exec-server-cli",
		"exec-server-protocol",
		"execpolicy",
		"execpolicy-rules",
		"ext",
		"external-agent-migration",
		"features",
		"feedback",
		"file-search",
		"file-system",
		"file-watcher",
		"git-utils",
		"guardian-context",
		"history",
		"hooks",
		"http-client",
		"http-headers-helper",
		"install-context",
		"keyring-store",
		"linux-sandbox",
		"lmstudio",
		"login",
		"memories",
		"mermaid",
		"message-board",
		"message-board-mcp",
		"message-history",
		"model-provider",
		"model-provider-info",
		"models-manager",
		"mxc-sandbox",
		"network-policy-types",
		"network-proxy",
		"ollama",
		"otel",
		"otel-trace-websocket",
		"plugin",
		"plugin-archive-verification",
		"plugin-host",
		"process-hardening",
		"prompts",
		"protocol",
		"realtime-webrtc",
		"response-debug-context",
		"responses-api-proxy",
		"rmcp-client",
		"rollout",
		"rollout-trace",
		"runtime-agent-instance",
		"sandboxing",
		"scripts",
		"secrets",
		"shell-command",
		"skills",
		"state",
		"statsig",
		"tcp-tunnel",
		"terminal-detection",
		"test-binary-support",
		"thread-context-ids",
		"thread-manager-sample",
		"thread-store",
		"tool-call-id",
		"tools",
		"tui",
		"uds",
		"user-input",
		"user-verification",
		"utils",
		"v8-poc",
		"vendor",
		"voice-host",
		"websocket-auth",
		"websocket-client",
		"windows-sandbox-rs",
		"windows-sandbox-service",
		"workload-identity",
		"worktree",
	}
}

func goTopLevelDirectoriesSnapshot() []string {
	return []string{
		"agent",
		"agentboard",
		"app",
		"applypatch",
		"apps",
		"appserver",
		"appserverdaemon",
		"attachmentstore",
		"audiofiles",
		"audioutil",
		"auth",
		"chatgptapi",
		"cli",
		"cloudbackend",
		"cloudclient",
		"codemode",
		"codexapi",
		"codexuds",
		"compact",
		"config",
		"context",
		"criticalpath",
		"daemonrecovery",
		"doctor",
		"envutil",
		"eventmap",
		"exec",
		"execpolicy",
		"execserver",
		"features",
		"filesearch",
		"gitutil",
		"gitutils",
		"guardiancontext",
		"headershelper",
		"history",
		"historynotes",
		"install",
		"internal",
		"jsonschema",
		"keymapschema",
		"keyring",
		"mcp",
		"memories",
		"memorylock",
		"mermaid",
		"metrics",
		"model",
		"modelfacingid",
		"network",
		"otelinit",
		"parity",
		"plugin",
		"processgroup",
		"processhardening",
		"prompt",
		"protocol",
		"ptyio",
		"realtime",
		"reasoningoverride",
		"recordreplay",
		"remotecontrol",
		"retainedctx",
		"review",
		"rollout",
		"runtimeauth",
		"runtimeutil",
		"safety",
		"sandbox",
		"session",
		"sessionlock",
		"shell",
		"shellparse",
		"skillprovider",
		"stability",
		"state",
		"statsig",
		"statuslineprovider",
		"systemskills",
		"tcptunnel",
		"telemetry",
		"third_party",
		"tool",
		"tooltiming",
		"tracehook",
		"tui",
		"turn",
		"utils",
		"voicehost",
		"websocketauth",
		"windowsandboxservice",
		"workspace",
		"worktree",
	}
}
