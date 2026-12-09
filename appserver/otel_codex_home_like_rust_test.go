package appserver

// Mirrors Rust #66513: the gateway OAuth store and the OTel headers helper both
// resolve under the app server's own CODEX_HOME, so the provider build must
// receive the router's home rather than falling back to the process environment.

import (
	"os"
	"path/filepath"
	"testing"

	"codex_go/network"
)

func TestAppServerForwardsItsCodexHomeToOtelLikeRust(t *testing.T) {
	home := t.TempDir()
	other := t.TempDir()
	t.Setenv("CODEX_HOME", other)

	options := appServerOtelInitOptions(nil, home, true, network.NetworkPolicy{})
	if options.CodexHome != home {
		t.Fatalf("otel_init CodexHome = %q, want the app server's codex home %q", options.CodexHome, home)
	}
	if options.ServiceName != otelAppServerServiceName {
		t.Fatalf("otel_init ServiceName = %q, want %q", options.ServiceName, otelAppServerServiceName)
	}
}

func TestAppServerOtelUsesItsHomeForTheGatewayOAuthStoreLikeRust(t *testing.T) {
	home := t.TempDir()
	other := t.TempDir()
	t.Setenv("CODEX_HOME", other)
	if err := os.WriteFile(filepath.Join(other, "auth.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	options := appServerOtelInitOptions(nil, home, true, network.NetworkPolicy{})
	if options.CodexHome == other {
		t.Fatalf("otel_init CodexHome = %q, want it to ignore the CODEX_HOME environment", options.CodexHome)
	}
	if options.CodexHome != home {
		t.Fatalf("otel_init CodexHome = %q, want %q", options.CodexHome, home)
	}
}
