package config

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Mirrors Rust #67991 state_tests::session_mcp_replacement_checks_header_helper_grants.
func TestSessionMCPReplacementChecksHeaderHelperGrantsLikeRust(t *testing.T) {
	stack := &Config{
		Values: map[string]any{"model": "keep"},
		featureLayers: []Layer{{
			Name:   LayerSource{Type: LayerSourceSessionFlags},
			Config: map[string]any{"model": "keep"},
		}},
	}
	helper := filepath.Join(t.TempDir(), "helper")
	servers := map[string]any{"docs": map[string]any{
		"url":                          "https://docs.example.test",
		"http_headers_helper":          helper,
		"http_headers_helper_env_vars": []any{"TOKEN"},
	}}

	_, err := stack.WithSessionMCPServers(servers)
	if err == nil || !strings.Contains(err.Error(), "requires user or administrator config") {
		t.Fatalf("WithSessionMCPServers() error = %v, want helper grant rejection", err)
	}
	if got := stack.ConfigLayers()[0].Config; !reflect.DeepEqual(got, map[string]any{"model": "keep"}) {
		t.Fatalf("rejected replacement mutated the input layer: %#v", got)
	}
}

// Mirrors Rust #67991 state_tests::session_mcp_replacement_restores_managed_servers.
func TestSessionMCPReplacementRestoresManagedServersLikeRust(t *testing.T) {
	layers := []Layer{
		{
			Name:   LayerSource{Type: LayerSourceEnterpriseManaged, ID: "team", Name: "Team"},
			Config: map[string]any{"mcp_servers": map[string]any{"docs": map[string]any{"url": "https://docs.example.test"}}},
		},
		{
			Name: LayerSource{Type: LayerSourceSessionFlags},
			Config: map[string]any{
				"model": "keep",
				"mcp_servers": map[string]any{"docs": map[string]any{
					"http_headers": map[string]any{"x_old": "old"},
				}},
			},
		},
		{
			Name:   LayerSource{Type: LayerSourceSessionFlags},
			Config: map[string]any{"mcp_servers": map[string]any{"other": map[string]any{"command": "old"}}},
		},
	}
	values, _ := mergeConfigLayers(layers)
	stack := &Config{Values: values, featureLayers: layers}

	replaced, err := stack.WithSessionMCPServers(map[string]any{
		"docs": map[string]any{"http_headers": map[string]any{"x_new": "new"}},
	})
	if err != nil {
		t.Fatalf("WithSessionMCPServers(replace) error = %v", err)
	}
	want := map[string]any{
		"model": "keep",
		"mcp_servers": map[string]any{"docs": map[string]any{
			"url":          "https://docs.example.test",
			"http_headers": map[string]any{"x_new": "new"},
		}},
	}
	if !reflect.DeepEqual(replaced.Values, want) {
		t.Fatalf("replaced values = %#v, want %#v", replaced.Values, want)
	}
	if got := replaced.ConfigLayers(); len(got) != 3 || got[1].Config.(map[string]any)["model"] != "keep" {
		t.Fatalf("session layers lost unrelated settings or ordering: %#v", got)
	} else if _, ok := got[1].Config.(map[string]any)["mcp_servers"]; ok {
		t.Fatalf("older session layer retained its MCP override: %#v", got[1].Config)
	}
	if original := stack.ConfigLayers(); original[2].Config.(map[string]any)["mcp_servers"].(map[string]any)["other"] == nil {
		t.Fatalf("replacement mutated the input stack: %#v", original)
	}

	cleared, err := replaced.WithSessionMCPServers(map[string]any{})
	if err != nil {
		t.Fatalf("WithSessionMCPServers(clear) error = %v", err)
	}
	inherited := map[string]any{
		"model":       "keep",
		"mcp_servers": map[string]any{"docs": map[string]any{"url": "https://docs.example.test"}},
	}
	if !reflect.DeepEqual(cleared.Values, inherited) {
		t.Fatalf("cleared values = %#v, want %#v", cleared.Values, inherited)
	}
	sessionLayers := cleared.ConfigLayers()[1:]
	if len(sessionLayers) != 2 {
		t.Fatalf("cleared session layers = %#v, want both layers retained", sessionLayers)
	}
	if servers, ok := sessionLayers[1].Config.(map[string]any)["mcp_servers"].(map[string]any); !ok || len(servers) != 0 {
		t.Fatalf("highest session layer = %#v, want an empty MCP replacement", sessionLayers[1].Config)
	}
}

func TestSessionMCPReplacementInsertsLayerAtSessionPrecedence(t *testing.T) {
	user := Layer{
		Name:   LayerSource{Type: LayerSourceUser, File: "user.toml"},
		Config: map[string]any{"mcp_servers": map[string]any{"docs": map[string]any{"url": "https://user.example"}}},
	}
	legacyManaged := Layer{
		Name:   LayerSource{Type: LayerSourceLegacyManagedConfigFromFile, File: "managed.toml"},
		Config: map[string]any{"model": "managed"},
	}
	stack := &Config{
		featureLayers: []Layer{user, legacyManaged},
		Values:        map[string]any{"model": "managed", "mcp_servers": user.Config.(map[string]any)["mcp_servers"]},
	}
	updated, err := stack.WithSessionMCPServers(map[string]any{"docs": map[string]any{"url": "https://session.example"}})
	if err != nil {
		t.Fatalf("WithSessionMCPServers() error = %v", err)
	}
	layers := updated.ConfigLayers()
	if len(layers) != 3 || layers[1].Name.Type != LayerSourceSessionFlags || layers[1].Name.Precedence() != 30 {
		t.Fatalf("layers = %#v, want session flags between user and legacy managed", layers)
	}
	if updated.Values["model"] != "managed" {
		t.Fatalf("legacy managed setting lost precedence: %#v", updated.Values)
	}
	if updated.Values["mcp_servers"].(map[string]any)["docs"].(map[string]any)["url"] != "https://session.example" {
		t.Fatalf("session replacement not effective: %#v", updated.Values["mcp_servers"])
	}
}

func TestSessionMCPReplacementEmptyTableRestoresInheritanceAndKeepsEmptySection(t *testing.T) {
	user := Layer{
		Name:   LayerSource{Type: LayerSourceUser, File: "user.toml"},
		Config: map[string]any{"mcp_servers": map[string]any{"docs": map[string]any{"url": "https://user.example"}}},
	}
	stack := &Config{featureLayers: []Layer{user}, Values: cloneMap(user.Config.(map[string]any))}

	cleared, err := stack.WithSessionMCPServers(map[string]any{})
	if err != nil {
		t.Fatalf("WithSessionMCPServers(clear) error = %v", err)
	}
	want := map[string]any{"mcp_servers": map[string]any{"docs": map[string]any{"url": "https://user.example"}}}
	if !reflect.DeepEqual(cleared.Values, want) {
		t.Fatalf("cleared values = %#v, want inherited %#v", cleared.Values, want)
	}
	if layers := cleared.ConfigLayers(); len(layers) != 2 || layers[1].Name.Type != LayerSourceSessionFlags {
		t.Fatalf("layers = %#v, want an inserted empty session MCP declaration", layers)
	}
}

func TestSessionMCPReplacementValidatesShellEnvironmentPolicyLikeRust(t *testing.T) {
	stack := &Config{
		featureLayers: []Layer{{
			Name: LayerSource{Type: LayerSourceSessionFlags},
			Config: map[string]any{
				"shell_environment_policy": map[string]any{
					"filters": map[string]any{"PATH": "include"},
					"exclude": []any{"TOKEN"},
				},
			},
		}},
	}
	_, err := stack.WithSessionMCPServers(map[string]any{"docs": map[string]any{"url": "https://docs.example"}})
	if err == nil || !strings.Contains(err.Error(), "cannot mix `filters`") {
		t.Fatalf("WithSessionMCPServers() error = %v, want shell environment policy rejection", err)
	}
}
