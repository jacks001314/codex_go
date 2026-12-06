package appserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/plugin"
)

// Rust #65316: a plugin manifest may inline its hook documents. Discovery parses
// them like a hooks.json file, keeps the plugin fingerprint and environment, and
// keys each inline bundle separately from the others.
func TestHookDiscoveryLoadsInlinePluginHooksLikeRust(t *testing.T) {
	pluginRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(pluginRoot, "data"), 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginRoot, "README.md"), []byte("bundle"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	manifestPath := filepath.Join(pluginRoot, "plugin.json")
	if err := os.WriteFile(manifestPath, []byte(`{"name":"sample"}`), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	inline := []byte(`{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"echo inline","timeout":2}]}]}}`)

	service := NewHookDiscoveryService("")
	service.PluginHookSources = []plugin.HookSource{{
		PluginID:           "sample@local",
		PluginRoot:         pluginRoot,
		PluginDataRoot:     filepath.Join(pluginRoot, "data"),
		SourcePath:         manifestPath,
		SourceRelativePath: "plugin.json",
		InlineHooks:        [][]byte{inline, inline},
	}}
	response := service.Discover(&HookListParams{CWDs: []string{t.TempDir()}}, "")
	if len(response.Data) != 1 || len(response.Data[0].Hooks) != 2 {
		t.Fatalf("Discover() = %+v, want both inline bundles", response.Data)
	}
	absManifest, err := filepath.Abs(manifestPath)
	if err != nil {
		t.Fatalf("Abs() error = %v", err)
	}
	for index, hook := range response.Data[0].Hooks {
		if hook.EventName != HookEventPreToolUse || hook.HandlerType != HookHandlerCommand {
			t.Fatalf("hook[%d] = %+v", index, hook)
		}
		if hook.Command == nil || *hook.Command != "echo inline" || hook.TimeoutSec != 2 {
			t.Fatalf("hook[%d] command/timeout = %+v", index, hook)
		}
		if hook.Source != HookSourcePlugin || hook.SourcePath != absManifest {
			t.Fatalf("hook[%d] source = %+v", index, hook)
		}
		wantKeyPrefix := "sample@local:plugin.json#" + string(rune('0'+index))
		if !strings.HasPrefix(hook.Key, wantKeyPrefix) {
			t.Fatalf("hook[%d] key = %q, want prefix %q", index, hook.Key, wantKeyPrefix)
		}
		if hook.PluginID == nil || *hook.PluginID != "sample@local" {
			t.Fatalf("hook[%d] plugin id = %+v", index, hook.PluginID)
		}
	}
	if response.Data[0].Hooks[0].Key == response.Data[0].Hooks[1].Key {
		t.Fatal("inline bundles share one key")
	}
}

// A malformed inline bundle reports a warning instead of failing discovery, the
// same contract file-backed bundles have.
func TestHookDiscoveryWarnsOnMalformedInlinePluginHooksLikeRust(t *testing.T) {
	pluginRoot := t.TempDir()
	manifestPath := filepath.Join(pluginRoot, "plugin.json")
	if err := os.WriteFile(manifestPath, []byte(`{"name":"sample"}`), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	service := NewHookDiscoveryService("")
	service.PluginHookSources = []plugin.HookSource{{
		PluginID:           "sample@local",
		PluginRoot:         pluginRoot,
		SourcePath:         manifestPath,
		SourceRelativePath: "plugin.json",
		InlineHooks:        [][]byte{[]byte("not json")},
	}}
	response := service.Discover(&HookListParams{CWDs: []string{t.TempDir()}}, "")
	if len(response.Data) != 1 {
		t.Fatalf("Discover() = %+v", response.Data)
	}
	entry := response.Data[0]
	if len(entry.Hooks) != 0 {
		t.Fatalf("hooks = %+v, want none", entry.Hooks)
	}
	joined := strings.Join(entry.Warnings, "\n")
	if !strings.Contains(joined, "failed to parse plugin hooks config") || !strings.Contains(joined, filepath.Base(manifestPath)) {
		t.Fatalf("warnings = %q", joined)
	}
}
