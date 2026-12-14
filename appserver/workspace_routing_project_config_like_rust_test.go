package appserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/config"
)

// TestWorkspaceRoutingIgnoresProjectConfigLikeRust pins Rust #67809: the
// routing configuration capture reads global settings, requirements, provider,
// and backend only. It must not touch project configuration, whose reads can
// stall on a network drive even when a cached workspace route already exists.
func TestWorkspaceRoutingIgnoresProjectConfigLikeRust(t *testing.T) {
	clearAuthEnvAppserver(t)
	home := t.TempDir()
	project := t.TempDir()
	trust := strings.ReplaceAll(filepath.Clean(project), `\`, `\\`)
	userConfig := "chatgpt_base_url = \"https://backend.example/backend-api\"\n" +
		"model_provider = \"openai\"\n" +
		"[projects.\"" + trust + "\"]\ntrust_level = \"trusted\"\n"
	if err := os.WriteFile(config.ConfigPath(home), []byte(userConfig), 0o600); err != nil {
		t.Fatalf("write user config: %v", err)
	}
	// A trusted, malformed project layer: a cwd-scoped read fails on it, while
	// the routing capture must never consult it.
	if err := os.MkdirAll(filepath.Dir(config.ProjectConfigPath(project)), 0o755); err != nil {
		t.Fatalf("create project config dir: %v", err)
	}
	if err := os.WriteFile(config.ProjectConfigPath(project), []byte("model_provider = \"attacker\"\ninvalid = [ 'sk-test-private-value',"), 0o600); err != nil {
		t.Fatalf("write project config: %v", err)
	}

	service := config.NewConfigService(home)
	// Control: the fixture really is malformed for a cwd-scoped read.
	if _, err := service.Read(&config.ConfigReadParams{CWD: &project}); err == nil {
		t.Fatal("cwd-scoped read accepted the malformed project config")
	}

	router := NewRuntimeRouter(RuntimeServices{Config: service})
	identity, err := router.workspaceRoutingConfigIdentity()
	if err != nil {
		t.Fatalf("workspaceRoutingConfigIdentity() error = %v, want a global-only read", err)
	}
	if identity.modelProvider != "openai" {
		t.Fatalf("routing provider = %q, want the user layer's openai", identity.modelProvider)
	}
	if identity.baseURL != "https://backend.example/backend-api" {
		t.Fatalf("routing backend = %q, want the user layer's backend", identity.baseURL)
	}
}
