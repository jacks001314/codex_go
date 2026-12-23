package model

import (
	"testing"

	"codex_go/auth"
)

// Mirrors Rust provider_tests::custom_provider_uses_build_version_only_for_openai_destinations
// (#69898): a custom provider sending a request to a first-party OpenAI
// destination carries the build version, replacing a stale configured value,
// while other destinations keep their configured headers.
func TestCustomProviderUsesBuildVersionOnlyForOpenAIDestinationsLikeRust(t *testing.T) {
	version := CodexBuildVersion()
	cases := []struct {
		url        string
		configured string
		want       string
	}{
		{url: "https://api.openai.com/v1", want: version},
		{url: "https://chatgpt.com/backend-api/codex", want: version},
		{url: "https://api.openai.com/v1", configured: "stale", want: version},
		{url: "https://api.openai.com.example.test/v1", want: ""},
		{url: "https://proxy.example.test/openai/v1", want: ""},
		{url: "https://proxy.example.test/openai/v1", configured: "custom", want: "custom"},
	}
	for _, testCase := range cases {
		info := ProviderInfo{Name: "mock", BaseURL: testCase.url}
		if testCase.configured != "" {
			info.HTTPHeaders = map[string]string{"Version": testCase.configured}
		}
		provider := CreateRuntimeProvider(info, nil)
		apiProvider, _, err := provider.APIProviderAndAuth()
		if err != nil {
			t.Fatalf("APIProviderAndAuth(%q) error = %v", testCase.url, err)
		}
		if got := apiProvider.Headers.Get(VersionHeaderName); got != testCase.want {
			t.Fatalf("version header for %q (configured %q) = %q, want %q", testCase.url, testCase.configured, got, testCase.want)
		}
	}
}

// Mirrors Rust provider_tests::bedrock_requests_do_not_default_to_the_cli_version
// (#69898): Bedrock endpoints never gain a default version header.
func TestBedrockRequestsDoNotDefaultToTheCLIVersionLikeRust(t *testing.T) {
	snapshot := auth.AuthDotJSON{
		AuthMode:      "bedrock-api-key",
		BedrockAPIKey: map[string]any{"api_key": "bedrock-api-key-test", "region": "us-east-1"},
	}
	for _, info := range []ProviderInfo{
		CreateAmazonBedrockProvider(nil),
		CreateAmazonBedrockRuntimeProvider(nil),
	} {
		provider := CreateRuntimeProvider(info, &snapshot)
		apiProvider, _, err := provider.APIProviderAndAuth()
		if err != nil {
			t.Fatalf("APIProviderAndAuth(%q) error = %v", apiProvider.BaseURL, err)
		}
		if got := apiProvider.Headers.Get(VersionHeaderName); got != "" {
			t.Fatalf("version header for %q = %q, want empty", apiProvider.BaseURL, got)
		}
	}
}
