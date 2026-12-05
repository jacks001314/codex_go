package appserver

import (
	"os"
	"testing"

	"codex_go/config"
	"codex_go/model"
	"codex_go/session"
)

func TestModelProviderListHonorsManagedAllowlistLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(config.ConfigPath(home), []byte(`
model_provider = "company"
[model_providers.local]
name = "Local"
base_url = "https://local.example/v1"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeManagedProviderRequirements(t, home, `
allowed_model_providers = ["company", "openai"]
[model_providers.company]
name = "Company"
base_url = "https://managed.example/v1"
`)
	router := newManagedProviderRouter(t, home)
	got := modelProviderListResult(t, router)
	data := got["data"].([]any)
	if len(data) != 2 || data[0].(map[string]any)["id"] != "company" || data[1].(map[string]any)["id"] != "openai" {
		t.Fatalf("provider list = %#v", data)
	}
	if got["defaultProviderId"] != "company" || got["canChangeDefault"] != true {
		t.Fatalf("list settings = %#v", got)
	}
}

func TestModelProviderListHonorsExplicitEmptyAllowlistLikeRust(t *testing.T) {
	home := t.TempDir()
	writeManagedProviderRequirements(t, home, `allowed_model_providers = []`)
	router := newManagedProviderRouter(t, home)
	got := modelProviderListResult(t, router)
	data := got["data"].([]any)
	if len(data) != 0 || got["defaultProviderId"] != "openai" || got["canChangeDefault"] != true {
		t.Fatalf("empty provider list = %#v", got)
	}
}

func TestThreadStartRejectsProviderOutsideManagedAllowlistLikeRust(t *testing.T) {
	home := t.TempDir()
	writeManagedProviderRequirements(t, home, `allowed_model_providers = ["openai"]`)
	router := newManagedProviderRouter(t, home)
	response := router.Handle(requestWithParams(t, IntID(1), MethodThreadStart, ThreadStartParams{ModelProvider: "local"}))
	if response.Error == nil || response.Error.Message == "" {
		t.Fatalf("thread/start response = %#v", response)
	}
}

func TestRetainedModelProviderRejectedAfterAllowlistRevocationLikeRust(t *testing.T) {
	home := t.TempDir()
	writeManagedProviderRequirements(t, home, `
allowed_model_providers = ["company", "openai"]
[model_providers.company]
name = "Company"
base_url = "https://managed.example/v1"
`)
	router := newManagedProviderRouter(t, home)
	threadID := startManagedProviderThread(t, router)
	writeManagedProviderRequirements(t, home, `allowed_model_providers = ["openai"]`)
	if _, err := router.modelListServiceForProvider("company"); err == nil {
		t.Fatal("explicit company model/list remained usable after allowlist revocation")
	}
	if _, err := router.modelListServiceForProvider("openai"); err != nil {
		t.Fatalf("approved named model/list was blocked by revoked startup default: %v", err)
	}
	record, err := router.services.ThreadRouter.store.Read(session.ThreadID(threadID), true, true)
	if err != nil {
		t.Fatalf("read thread %s: %v", threadID, err)
	}
	if err := router.checkThreadModelProvider(record); err == nil {
		t.Fatal("retained company route remained usable after allowlist revocation")
	}
}

func TestManagedOpenAIRouteRejectsRetainedLocalRedirectsLikeRust(t *testing.T) {
	home := t.TempDir()
	writeManagedProviderRequirements(t, home, `allowed_model_providers = ["openai"]`)
	router := newManagedProviderRouter(t, home)
	localProvider := model.BuiltInProviders("https://local.example/v1")[model.OpenAIProviderID]
	if err := router.checkModelProviderRoute(threadModelProviderRoute{
		providerID:     model.OpenAIProviderID,
		provider:       localProvider,
		chatgptBaseURL: config.DefaultChatGPTBaseURL,
	}); err == nil {
		t.Fatal("retained local OpenAI inference redirect remained usable")
	}
	managedProvider := model.BuiltInProviders("")[model.OpenAIProviderID]
	if err := router.checkModelProviderRoute(threadModelProviderRoute{
		providerID:     model.OpenAIProviderID,
		provider:       managedProvider,
		chatgptBaseURL: "https://local.example/backend-api/",
	}); err == nil {
		t.Fatal("retained local ChatGPT redirect remained usable")
	}
	if err := router.checkModelProviderRoute(threadModelProviderRoute{
		providerID:     model.OpenAIProviderID,
		provider:       managedProvider,
		chatgptBaseURL: config.DefaultChatGPTBaseURL,
	}); err != nil {
		t.Fatalf("managed OpenAI route rejected: %v", err)
	}
}
