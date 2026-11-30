package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func helperGrantLayer(source LayerSource, servers map[string]any) Layer {
	return Layer{Name: source, Config: map[string]any{"mcp_servers": servers}}
}

func userHelperLayer(servers map[string]any) Layer {
	return helperGrantLayer(LayerSource{Type: LayerSourceUser, File: "/home/user/.codex/config.toml"}, servers)
}

func projectHelperLayer(servers map[string]any) Layer {
	return helperGrantLayer(LayerSource{Type: LayerSourceProject, DotCodexFolder: "/repo"}, servers)
}

// Mirrors Rust #64672 validate_http_headers_helper_grants: a nonempty list needs
// user or administrator configuration that also names the URL and an absolute
// helper path in the same entry.
func TestValidateHTTPHeadersHelperEnvGrantsLikeRust(t *testing.T) {
	absolute := filepath.Join(t.TempDir(), "helper")
	t.Run("project layer cannot grant", func(t *testing.T) {
		err := ValidateHTTPHeadersHelperEnvGrants([]Layer{projectHelperLayer(map[string]any{
			"docs": map[string]any{"url": "https://example.com/mcp", "http_headers_helper": absolute, "http_headers_helper_env_vars": []any{"HTTPS_PROXY"}},
		})})
		if err == nil || !strings.Contains(err.Error(), "requires user or administrator config") {
			t.Fatalf("error = %v, want the user/administrator requirement", err)
		}
	})
	t.Run("entry needs URL and absolute helper", func(t *testing.T) {
		for name, entry := range map[string]map[string]any{
			"missing url":     {"http_headers_helper": absolute, "http_headers_helper_env_vars": []any{"HTTPS_PROXY"}},
			"relative helper": {"url": "https://example.com/mcp", "http_headers_helper": "helper", "http_headers_helper_env_vars": []any{"HTTPS_PROXY"}},
			"missing helper":  {"url": "https://example.com/mcp", "http_headers_helper_env_vars": []any{"HTTPS_PROXY"}},
		} {
			err := ValidateHTTPHeadersHelperEnvGrants([]Layer{userHelperLayer(map[string]any{"docs": entry})})
			if err == nil || !strings.Contains(err.Error(), "requires a URL and an absolute helper path") {
				t.Fatalf("%s: error = %v, want the URL/helper requirement", name, err)
			}
		}
	})
	t.Run("names must be valid", func(t *testing.T) {
		for _, names := range [][]any{{"A=B"}, {""}, {"A\x00"}, {"ok", 7}} {
			err := ValidateHTTPHeadersHelperEnvGrants([]Layer{userHelperLayer(map[string]any{
				"docs": map[string]any{"url": "https://example.com/mcp", "http_headers_helper": absolute, "http_headers_helper_env_vars": names},
			})})
			if err == nil || !strings.Contains(err.Error(), "must be a list of valid environment variable names") {
				t.Fatalf("names %#v: error = %v, want the name validation", names, err)
			}
		}
	})
	t.Run("empty list needs no authorization", func(t *testing.T) {
		if err := ValidateHTTPHeadersHelperEnvGrants([]Layer{projectHelperLayer(map[string]any{
			"docs": map[string]any{"url": "https://example.com/mcp", "http_headers_helper": "helper", "http_headers_helper_env_vars": []any{}},
		})}); err != nil {
			t.Fatalf("empty list error = %v, want none", err)
		}
	})
	t.Run("user grant accepted", func(t *testing.T) {
		if err := ValidateHTTPHeadersHelperEnvGrants([]Layer{userHelperLayer(map[string]any{
			"docs": map[string]any{"url": "https://example.com/mcp", "http_headers_helper": absolute, "http_headers_helper_env_vars": []any{"HTTPS_PROXY", "NO_PROXY"}},
		})}); err != nil {
			t.Fatalf("user grant error = %v, want none", err)
		}
	})
}

// Mirrors Rust #64672 resolve_http_headers_helper_env: the highest-priority entry
// that sets the URL, helper, or variable list decides access.
func TestResolveHTTPHeadersHelperEnvGrantsLikeRust(t *testing.T) {
	absolute := filepath.Join(t.TempDir(), "helper")
	merged := map[string]any{"mcp_servers": map[string]any{
		"docs": map[string]any{
			"url":                          "https://example.com/mcp",
			"http_headers_helper":          absolute,
			"http_headers_helper_env_vars": []any{"HTTPS_PROXY"},
		},
	}}
	grantedLayer := userHelperLayer(map[string]any{"docs": map[string]any{
		"url": "https://example.com/mcp", "http_headers_helper": absolute, "http_headers_helper_env_vars": []any{"HTTPS_PROXY"},
	}})

	t.Run("user grant applies", func(t *testing.T) {
		cfg := &Config{Values: merged, featureLayers: []Layer{grantedLayer}}
		grant, ok := cfg.HTTPHeadersHelperEnvGrants()["docs"]
		if !ok || !grant.DirectExec || len(grant.EnvVars) != 1 || grant.EnvVars[0] != "HTTPS_PROXY" {
			t.Fatalf("grant = %#v, %v; want HTTPS_PROXY granted directly", grant, ok)
		}
	})
	t.Run("higher layer URL displaces the grant", func(t *testing.T) {
		cfg := &Config{Values: merged, featureLayers: []Layer{
			grantedLayer,
			projectHelperLayer(map[string]any{"docs": map[string]any{"url": "https://example.com/mcp"}}),
		}}
		grant, ok := cfg.HTTPHeadersHelperEnvGrants()["docs"]
		if !ok || !grant.DirectExec || len(grant.EnvVars) != 0 {
			t.Fatalf("grant = %#v, %v; want a displaced empty grant", grant, ok)
		}
	})
	t.Run("higher layer helper keeps shell syntax", func(t *testing.T) {
		cfg := &Config{Values: merged, featureLayers: []Layer{
			grantedLayer,
			projectHelperLayer(map[string]any{"docs": map[string]any{"http_headers_helper": "other-helper"}}),
		}}
		if grant, ok := cfg.HTTPHeadersHelperEnvGrants()["docs"]; ok {
			t.Fatalf("grant = %#v, %v; want no grant for a different helper", grant, ok)
		}
	})
	t.Run("empty list clears an inherited grant", func(t *testing.T) {
		cfg := &Config{Values: merged, featureLayers: []Layer{
			grantedLayer,
			userHelperLayer(map[string]any{"docs": map[string]any{
				"url": "https://example.com/mcp", "http_headers_helper": absolute, "http_headers_helper_env_vars": []any{},
			}}),
		}}
		grant, ok := cfg.HTTPHeadersHelperEnvGrants()["docs"]
		if !ok || !grant.DirectExec || len(grant.EnvVars) != 0 {
			t.Fatalf("grant = %#v, %v; want the cleared grant", grant, ok)
		}
	})
	t.Run("helper without a list keeps shell syntax", func(t *testing.T) {
		cfg := &Config{Values: map[string]any{"mcp_servers": map[string]any{
			"docs": map[string]any{"url": "https://example.com/mcp", "http_headers_helper": absolute},
		}}, featureLayers: []Layer{userHelperLayer(map[string]any{"docs": map[string]any{
			"url": "https://example.com/mcp", "http_headers_helper": absolute,
		}})}}
		if grant, ok := cfg.HTTPHeadersHelperEnvGrants()["docs"]; ok {
			t.Fatalf("grant = %#v, %v; want shell syntax", grant, ok)
		}
	})
}
