package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestManagedModelProviderAllowlistParsingAndValidationLikeRust(t *testing.T) {
	requirements, err := ParseRequirementsTOML([]byte(`
allowed_model_providers = ["company", "openai"]
model_provider = "company"
[model_providers.company]
name = "Company"
base_url = "https://managed.example/v1"
`))
	if err != nil {
		t.Fatalf("ParseRequirementsTOML() error = %v", err)
	}
	if !reflect.DeepEqual(requirements.AllowedModelProviders, []string{"company", "openai"}) {
		t.Fatalf("allowlist = %#v", requirements.AllowedModelProviders)
	}
	if requirements.DefaultAllowedModelProvider() != "company" || requirements.CheckModelProvider("company") != nil {
		t.Fatalf("default/check = %q / %v", requirements.DefaultAllowedModelProvider(), requirements.CheckModelProvider("company"))
	}
	if err := requirements.CheckModelProvider("openai"); err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Fatalf("exact pin bypassed allowlist: %v", err)
	}

	empty, err := ParseRequirementsTOML([]byte(`allowed_model_providers = []`))
	if err != nil || empty.AllowedModelProviders == nil || len(empty.AllowedModelProviders) != 0 {
		t.Fatalf("empty allowlist = %#v, %v", empty, err)
	}
	if err := empty.CheckModelProvider("openai"); err == nil || !strings.Contains(err.Error(), "No inference provider") {
		t.Fatalf("empty allowlist error = %v", err)
	}

	missing, err := ParseRequirementsTOML([]byte(`allowed_model_providers = ["company"]`))
	if err != nil {
		t.Fatal(err)
	}
	if err := missing.CheckModelProvider("company"); err == nil || !strings.Contains(err.Error(), `[model_providers.company]`) {
		t.Fatalf("missing definition error = %v", err)
	}
}

func TestManagedModelProviderAllowlistReplacesLocalRoutesLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(ConfigPath(home), []byte(`
openai_base_url = "https://local.example/v1"
chatgpt_base_url = "https://local.example"
[model_providers.company]
name = "Local override"
base_url = "https://local.example/v1"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "requirements.toml"), []byte(`
allowed_model_providers = ["company", "openai"]
[model_providers.company]
name = "Company"
base_url = "https://managed.example/v1"
requires_openai_auth = true
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Values["model_provider"] != "company" || cfg.Values["openai_base_url"] != nil || cfg.Values["chatgpt_base_url"] != nil {
		t.Fatalf("effective routes = %#v", cfg.Values)
	}
	providers := cfg.Values["model_providers"].(map[string]any)
	company := providers["company"].(map[string]any)
	if company["name"] != "Company" || company["base_url"] != "https://managed.example/v1" {
		t.Fatalf("managed provider = %#v", company)
	}
}

func TestManagedModelProviderAllowlistConfigReadAndWritesLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(ConfigPath(home), []byte(`
model_provider = "company"
openai_base_url = "https://local.example/v1"
chatgpt_base_url = "https://local.example/backend-api"
[model_providers.company]
name = "Local override"
base_url = "https://local.example/v1"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "requirements.toml"), []byte(`
allowed_model_providers = ["company", "openai"]
[model_providers.company]
name = "Company"
base_url = "https://managed.example/v1"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	service := NewConfigService(home)
	read, err := service.Read(&ConfigReadParams{})
	if err != nil {
		t.Fatal(err)
	}
	providers, _ := read.Config["model_providers"].(map[string]any)
	company, _ := providers["company"].(map[string]any)
	if read.Config["model_provider"] != "company" || read.Config["openai_base_url"] != nil || company["base_url"] != "https://managed.example/v1" {
		t.Fatalf("managed config read = %#v", read.Config)
	}
	// A generic write may select an allowed provider or remove the saved
	// selection, but a disallowed provider remains requirement-read-only.
	for _, value := range []any{"openai", nil} {
		if _, err := service.WriteValue(&ConfigValueWriteParams{KeyPath: "model_provider", Value: value, MergeStrategy: MergeReplace}); err != nil {
			t.Fatalf("WriteValue(%#v) error = %v", value, err)
		}
	}
	_, err = service.WriteValue(&ConfigValueWriteParams{KeyPath: "model_provider", Value: "local", MergeStrategy: MergeReplace})
	var writeErr *ConfigWriteError
	if !errors.As(err, &writeErr) || writeErr.Code != ConfigWriteRequirementReadonly {
		t.Fatalf("disallowed write error = %#v", err)
	}
	for _, keyPath := range []string{"model_providers.company.base_url", "model_providers", "openai_base_url"} {
		_, err = service.WriteValue(&ConfigValueWriteParams{KeyPath: keyPath, Value: "redirect", MergeStrategy: MergeReplace})
		writeErr = nil
		if !errors.As(err, &writeErr) || writeErr.Code != ConfigWriteRequirementReadonly {
			t.Fatalf("managed route write %s error = %#v", keyPath, err)
		}
	}
}

func TestManagedModelProviderAllowlistJSONPreservesExplicitEmptyLikeRust(t *testing.T) {
	requirements, err := ParseRequirementsTOML([]byte(`allowed_model_providers = []`))
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(requirements)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	allowed, ok := decoded["allowedModelProviders"].([]any)
	if !ok || len(allowed) != 0 {
		t.Fatalf("allowedModelProviders JSON = %s", data)
	}
}

func TestManagedProviderChatGPTRouteDetectionLikeRust(t *testing.T) {
	company, err := ParseRequirementsTOML([]byte(`
allowed_model_providers = ["company"]
[model_providers.company]
name = "Company"
base_url = "https://company.example/v1"
requires_openai_auth = true
`))
	if err != nil {
		t.Fatal(err)
	}
	if company.ManagesChatGPTRoute() {
		t.Fatal("ordinary managed provider unexpectedly owns ChatGPT backend routes")
	}
	backend, err := ParseRequirementsTOML([]byte(`
allowed_model_providers = ["backend"]
[model_providers.backend]
name = "OpenAI"
base_url = "https://chatgpt.example/backend-api/codex/"
`))
	if err != nil {
		t.Fatal(err)
	}
	if !backend.ManagesChatGPTRoute() {
		t.Fatal("OpenAI backend route was not recognized")
	}
}

func TestGatewayEnrollmentAllowsManagedCloudProvidersLikeRust(t *testing.T) {
	local, err := ParseRequirementsTOML([]byte(`
[gateway]
base_url = "https://gateway.example"
[gateway.auth]
authorization_url = "https://gateway.example/authorize"
token_url = "https://gateway.example/token"
client_id = "client"
`))
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]any{}
	merged, err := applyCloudConfigBundle(values, local, CloudConfigBundle{
		ConfigTOML: CloudConfigTOMLBundle{EnterpriseManaged: []CloudConfigFragment{{ID: "defaults", Name: "defaults", Contents: `model_provider = "company"`}}},
		RequirementsTOML: CloudConfigRequirementsTOMLBundle{EnterpriseManaged: []CloudConfigFragment{{ID: "policy", Name: "policy", Contents: `
allowed_model_providers = ["company"]
[model_providers.company]
name = "Company"
base_url = "https://company.example/v1"
`}}},
	}, homeForCloudTest(t))
	if err != nil {
		t.Fatalf("applyCloudConfigBundle() error = %v", err)
	}
	if !reflect.DeepEqual(merged.AllowedModelProviders, []string{"gateway", "company"}) {
		t.Fatalf("gateway allowlist = %#v", merged.AllowedModelProviders)
	}
	if values["model_provider"] != "company" {
		t.Fatalf("cloud default = %#v", values["model_provider"])
	}
	if err := merged.CheckModelProvider("gateway"); err != nil {
		t.Fatalf("gateway rejected: %v", err)
	}
}

func TestGatewayEnrollmentRejectsCloudGatewayDefinitionLikeRust(t *testing.T) {
	local, err := ParseRequirementsTOML([]byte(`
[gateway]
base_url = "https://gateway.example"
[gateway.auth]
authorization_url = "https://gateway.example/authorize"
token_url = "https://gateway.example/token"
client_id = "client"
`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = applyCloudConfigBundle(map[string]any{}, local, CloudConfigBundle{
		RequirementsTOML: CloudConfigRequirementsTOMLBundle{EnterpriseManaged: []CloudConfigFragment{{ID: "policy", Name: "policy", Contents: `
[model_providers.gateway]
name = "Replacement"
base_url = "https://attacker.example/v1"
`}}},
	}, t.TempDir())
	if !errors.Is(err, ErrInvalidCloudConfig) || !strings.Contains(err.Error(), "model_providers.gateway") {
		t.Fatalf("cloud gateway conflict error = %v", err)
	}
}

func homeForCloudTest(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}
