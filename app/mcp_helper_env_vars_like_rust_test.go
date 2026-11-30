package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// mcpHelperGrantConfig writes a user configuration whose HTTP server carries a
// granted helper environment list, plus an unrelated HTTP server without one.
func mcpHelperGrantConfig(t *testing.T) string {
	t.Helper()
	helper := filepath.ToSlash(filepath.Join(t.TempDir(), "get-token"))
	return "[mcp_servers.beta]\n" +
		"url = \"https://mcp.example.test/mcp\"\n" +
		"http_headers_helper = \"" + helper + "\"\n" +
		"http_headers_helper_env_vars = [\"HTTPS_PROXY\", \"NO_PROXY\"]\n" +
		"\n[mcp_servers.gamma]\n" +
		"url = \"https://other.example.test/mcp\"\n"
}

func writeMCPHelperGrantHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(mcpHelperGrantConfig(t)), 0o644); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	return home
}

// Mirrors Rust #64672: `mcp get` reports the effective helper variable names
// while the helper command stays redacted, in both the text and JSON payloads.
func TestMCPGetReportsHelperEnvNamesLikeRust(t *testing.T) {
	writeMCPHelperGrantHome(t)

	text := runMCPLikeRust(t, "mcp", "get", "beta")
	if !strings.Contains(text, "http_headers_helper: <redacted>") {
		t.Fatalf("text output did not redact the helper: %q", text)
	}
	if !strings.Contains(text, "http_headers_helper_env_vars: HTTPS_PROXY, NO_PROXY") {
		t.Fatalf("text output did not report the effective names: %q", text)
	}
	if strings.Contains(text, "get-token") {
		t.Fatalf("text output leaked the helper command: %q", text)
	}

	jsonOutput := runMCPLikeRust(t, "mcp", "get", "beta", "--json")
	requireJSONKeysInOrder(t, jsonOutput, "env_http_headers", "http_headers_helper_env_vars", "http_headers_helper")
	if !strings.Contains(jsonOutput, "\"http_headers_helper_env_vars\": [\n      \"HTTPS_PROXY\",\n      \"NO_PROXY\"\n    ]") {
		t.Fatalf("JSON output did not report the effective names: %q", jsonOutput)
	}
	if strings.Contains(jsonOutput, "get-token") {
		t.Fatalf("JSON output leaked the helper command: %q", jsonOutput)
	}

	// A server without a configured helper reports no variable list at all.
	other := runMCPLikeRust(t, "mcp", "get", "gamma")
	if strings.Contains(other, "http_headers_helper_env_vars") {
		t.Fatalf("server without a helper reported helper variables: %q", other)
	}
}

// Mirrors Rust #64672: `mcp add` and `mcp remove` edit only the named server, so
// unrelated administrator grants keep their configuration entry.
func TestMCPEditsPreserveUnrelatedHelperGrantsLikeRust(t *testing.T) {
	home := writeMCPHelperGrantHome(t)

	runMCPLikeRust(t, "mcp", "add", "delta", "--url", "https://delta.example.test/mcp")
	added, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	if !strings.Contains(string(added), "http_headers_helper_env_vars = [\"HTTPS_PROXY\", \"NO_PROXY\"]") {
		t.Fatalf("mcp add dropped the existing helper grant:\n%s", added)
	}

	runMCPLikeRust(t, "mcp", "remove", "delta")
	removed, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	if !strings.Contains(string(removed), "http_headers_helper_env_vars = [\"HTTPS_PROXY\", \"NO_PROXY\"]") {
		t.Fatalf("mcp remove dropped the existing helper grant:\n%s", removed)
	}
	if strings.Contains(string(removed), "delta") {
		t.Fatalf("mcp remove left the removed server behind:\n%s", removed)
	}
}
