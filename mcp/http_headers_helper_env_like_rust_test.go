package mcp

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	managedconfig "codex_go/config"
)

// Mirrors Rust #64672 is_absolute_helper_executable: a granted helper launches
// directly, so it needs an absolute path and, on Windows, an .exe suffix.
func TestMCPHTTPHeadersHelperGrantRequiresAbsoluteExecutableLikeRust(t *testing.T) {
	absolute := filepath.Join(t.TempDir(), "helper")
	if _, err := newMCPHTTPHeadersHelperTransport(nil, "https://example.com/mcp", mcpHTTPHeadersHelper{command: "helper", envVars: []string{}, direct: true}, ""); err == nil {
		t.Fatal("relative helper path was accepted for a granted helper")
	}
	if _, err := newMCPHTTPHeadersHelperTransport(nil, "https://example.com/mcp", mcpHTTPHeadersHelper{command: absolute, envVars: []string{}, direct: true}, ""); err != nil {
		if runtime.GOOS != "windows" {
			t.Fatalf("absolute helper path rejected: %v", err)
		}
	}
	if _, err := newMCPHTTPHeadersHelperTransport(nil, "https://example.com/mcp", mcpHTTPHeadersHelper{command: "helper"}, ""); err != nil {
		t.Fatalf("shell helper rejected: %v", err)
	}
}

// Mirrors Rust #64672: the granted helper sees the restricted MCP environment
// plus exactly the variables the configuration granted.
func TestMCPHTTPHeadersHelperEnvForwardsOnlyGrantedVariablesLikeRust(t *testing.T) {
	t.Setenv("CODEX_GRANTED_PROXY", "http://proxy.example")
	t.Setenv("CODEX_UNGRANTED_SECRET", "do-not-forward")
	env, err := mcpHTTPHeadersHelperEnv(mcpHTTPHeadersHelper{command: "helper", envVars: []string{"CODEX_GRANTED_PROXY"}, direct: true})
	if err != nil {
		t.Fatalf("mcpHTTPHeadersHelperEnv() error = %v", err)
	}
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "CODEX_GRANTED_PROXY=http://proxy.example") {
		t.Fatalf("granted variable missing from helper environment:\n%s", joined)
	}
	if strings.Contains(joined, "CODEX_UNGRANTED_SECRET") {
		t.Fatalf("ungranted variable reached the helper:\n%s", joined)
	}
	if runtime.GOOS == "windows" {
		if !strings.Contains(joined, "SYSTEMROOT=") {
			t.Fatalf("restricted environment lost the Windows core variables:\n%s", joined)
		}
	} else if !strings.Contains(joined, "PATH=") {
		t.Fatalf("restricted environment lost PATH:\n%s", joined)
	}
}

// Mirrors Rust #64672 resolve_http_headers_helper_env -> McpHttpHeadersHelper:
// the resolved grant travels on the server config, and a revoked grant keeps
// direct execution with no variables.
func TestApplyHTTPHeadersHelperEnvGrantsLikeRust(t *testing.T) {
	runtime := &RuntimeConfig{Servers: map[string]ServerRegistration{
		"docs":   {Name: "docs", Config: ServerConfig{URL: "https://example.com/mcp", HTTPHeadersHelper: "helper"}},
		"shells": {Name: "shells", Config: ServerConfig{URL: "https://example.com/mcp", HTTPHeadersHelper: "helper"}},
	}}
	runtime.ApplyHTTPHeadersHelperEnvGrants(map[string]managedconfig.MCPHelperEnvGrant{
		"docs":   {EnvVars: []string{"HTTPS_PROXY"}, DirectExec: true},
		"shells": {EnvVars: []string{}, DirectExec: true},
	})
	docs := runtime.Servers["docs"].Config
	if docs.HTTPHeadersHelperGrant == nil || len(*docs.HTTPHeadersHelperGrant) != 1 || (*docs.HTTPHeadersHelperGrant)[0] != "HTTPS_PROXY" {
		t.Fatalf("docs grant = %#v, want HTTPS_PROXY", docs.HTTPHeadersHelperGrant)
	}
	helper, ok := mcpHTTPHeadersHelperFromConfig(&docs)
	if !ok || !helper.direct || len(helper.envVars) != 1 {
		t.Fatalf("helper = %#v, want a direct launch with one variable", helper)
	}
	shells := runtime.Servers["shells"].Config
	if shells.HTTPHeadersHelperGrant == nil || len(*shells.HTTPHeadersHelperGrant) != 0 {
		t.Fatalf("shells grant = %#v, want the empty revoked grant", shells.HTTPHeadersHelperGrant)
	}
	if helper, _ := mcpHTTPHeadersHelperFromConfig(&shells); !helper.direct || len(helper.envVars) != 0 {
		t.Fatalf("revoked helper = %#v, want direct execution without variables", helper)
	}
	if helper, _ := mcpHTTPHeadersHelperFromConfig(&ServerConfig{URL: "https://example.com/mcp", HTTPHeadersHelper: "helper"}); helper.direct {
		t.Fatalf("helper without a grant = %#v, want shell syntax", helper)
	}
}
