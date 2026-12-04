package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMCPCLIHonorsDisabledOAuthStorageLikeRust covers Rust #65700 from the CLI
// surface: `mcp login` refuses before discovery, `mcp logout` keeps saved
// credentials, and `mcp add` skips the local OAuth probe a disabled host would
// never use.
func TestMCPCLIHonorsDisabledOAuthStorageLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	writeMCPCLIConfig(t, home, `
mcp_oauth_credentials_store = "disabled"

[mcp_servers.docs]
url = "https://mcp.invalid.test/mcp"
`)

	var stdout bytes.Buffer
	err := Run(context.Background(), []string{"mcp", "login", "docs"}, strings.NewReader(""), &stdout, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "local MCP OAuth credential storage is disabled") {
		t.Fatalf("mcp login error = %v", err)
	}

	stdout.Reset()
	if err := Run(context.Background(), []string{"mcp", "logout", "docs"}, strings.NewReader(""), &stdout, &bytes.Buffer{}); err != nil {
		t.Fatalf("mcp logout returned error: %v", err)
	}
	if !strings.Contains(stdout.String(), "Skipped deleting OAuth credentials for 'docs'") {
		t.Fatalf("logout stdout = %q", stdout.String())
	}

	// The URL is unresolvable on purpose: a disabled host must not run the
	// discovery probe, so the server is still added.
	stdout.Reset()
	if err := Run(context.Background(), []string{"mcp", "add", "calendar", "--url", "https://mcp.invalid.test/calendar"}, strings.NewReader(""), &stdout, &bytes.Buffer{}); err != nil {
		t.Fatalf("mcp add returned error: %v", err)
	}
	if !strings.Contains(stdout.String(), "Added global MCP server 'calendar'.") {
		t.Fatalf("add stdout = %q", stdout.String())
	}
	if strings.Contains(stdout.String(), "Detected OAuth support") {
		t.Fatalf("add started a local sign-in: %q", stdout.String())
	}
	data, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		t.Fatalf("ReadFile config error = %v", err)
	}
	if !strings.Contains(string(data), "[mcp_servers.calendar]") {
		t.Fatalf("config = %q", string(data))
	}
}
