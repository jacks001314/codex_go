package model

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"codex_go/agent"
	"codex_go/auth"
)

func TestResolveProviderAuthUsesProviderEnvKeyBeforeCodexAuth(t *testing.T) {
	t.Setenv("CUSTOM_API_KEY", "provider-token")
	headers, err := ResolveProviderAuth(&auth.AuthDotJSON{
		AuthMode:     "api-key",
		OpenAIAPIKey: "openai-token",
	}, ProviderInfo{EnvKey: "CUSTOM_API_KEY"})
	if err != nil {
		t.Fatalf("ResolveProviderAuth returned error: %v", err)
	}
	if got := headers.Headers.Get("Authorization"); got != "Bearer provider-token" {
		t.Fatalf("Authorization = %q", got)
	}
}

func TestResolveProviderAuthUsesExperimentalBearerToken(t *testing.T) {
	headers, err := ResolveProviderAuth(nil, ProviderInfo{ExperimentalBearerToken: "static-token"})
	if err != nil {
		t.Fatalf("ResolveProviderAuth returned error: %v", err)
	}
	if got := headers.Headers.Get("Authorization"); got != "Bearer static-token" {
		t.Fatalf("Authorization = %q", got)
	}
}

func TestResolveProviderAuthUsesCommandAuth(t *testing.T) {
	info := &ProviderAuthInfo{TimeoutMS: 5000}
	if runtime.GOOS == "windows" {
		info.Command = "cmd"
		info.Args = []string{"/D", "/Q", "/C", "echo command-token"}
	} else {
		info.Command = "sh"
		info.Args = []string{"-c", "printf '%s\n' command-token"}
	}
	headers, err := ResolveProviderCommandAuth(context.Background(), info)
	if err != nil {
		t.Fatalf("ResolveProviderCommandAuth returned error: %v", err)
	}
	if got := headers.Headers.Get("Authorization"); got != "Bearer command-token" {
		t.Fatalf("Authorization = %q", got)
	}
}

func TestResolveProviderAuthUsesCommandAuthJSON(t *testing.T) {
	info := &ProviderAuthInfo{TimeoutMS: 5000}
	if runtime.GOOS == "windows" {
		info.Command = "cmd"
		info.Args = []string{"/D", "/Q", "/C", "echo {\"authorization\":\"Bearer json-token\"}"}
	} else {
		info.Command = "sh"
		info.Args = []string{"-c", "printf '%s\n' '{\"authorization\":\"Bearer json-token\"}'"}
	}
	headers, err := ResolveProviderCommandAuth(context.Background(), info)
	if err != nil {
		t.Fatalf("ResolveProviderCommandAuth returned error: %v", err)
	}
	if got := headers.Headers.Get("Authorization"); got != "Bearer json-token" {
		t.Fatalf("Authorization = %q", got)
	}
}

// TestResolveProviderAuthCommandErrorOmitsStderrLikeRust mirrors Rust #69830:
// provider auth commands can print credentials to stderr, so the refresh error
// keeps only the command name and exit status.
func TestResolveProviderAuthCommandErrorOmitsStderrLikeRust(t *testing.T) {
	info := &ProviderAuthInfo{TimeoutMS: 5000}
	if runtime.GOOS == "windows" {
		info.Command = "cmd"
		info.Args = []string{"/D", "/Q", "/C", "echo secret-from-stderr 1>&2 & exit /b 3"}
	} else {
		info.Command = "sh"
		info.Args = []string{"-c", "printf '%s\n' 'secret-from-stderr' >&2; exit 3"}
	}
	_, err := ResolveProviderCommandAuth(context.Background(), info)
	if err == nil {
		t.Fatal("ResolveProviderCommandAuth returned nil error, want a failed command")
	}
	message := err.Error()
	prefix := "provider auth command `" + info.Command + "` exited with status "
	if !strings.HasPrefix(message, prefix) {
		t.Fatalf("error = %v, want prefix %q", err, prefix)
	}
	if strings.Contains(message, "secret-from-stderr") {
		t.Fatalf("error = %v, want stderr omitted", err)
	}
}

func TestResolveProviderAuthCommandTimeoutNamesCommandLikeRust(t *testing.T) {
	info := &ProviderAuthInfo{TimeoutMS: 100}
	if runtime.GOOS == "windows" {
		info.Command = "cmd"
		info.Args = []string{"/D", "/Q", "/C", "ping -n 5 127.0.0.1 >nul"}
	} else {
		info.Command = "sh"
		info.Args = []string{"-c", "sleep 5"}
	}
	_, err := ResolveProviderCommandAuth(context.Background(), info)
	if err == nil {
		t.Fatal("ResolveProviderCommandAuth returned nil error, want a timeout")
	}
	want := "provider auth command `" + info.Command + "` timed out after 100 ms"
	if err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context deadline preserved", err)
	}
}

func TestResolveProviderAuthCommandEmptyTokenNamesCommandLikeRust(t *testing.T) {
	info := &ProviderAuthInfo{TimeoutMS: 5000}
	if runtime.GOOS == "windows" {
		info.Command = "cmd"
		info.Args = []string{"/D", "/Q", "/C", "echo."}
	} else {
		info.Command = "sh"
		info.Args = []string{"-c", "printf '\n'"}
	}
	_, err := ResolveProviderCommandAuth(context.Background(), info)
	want := "provider auth command `" + info.Command + "` produced an empty token"
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
}

func TestResolveProviderAuthFallsBackToCodexAuth(t *testing.T) {
	headers, err := ResolveProviderAuth(&auth.AuthDotJSON{
		AuthMode:     "api-key",
		OpenAIAPIKey: "openai-token",
	}, ProviderInfo{RequiresOpenAIAuth: true})
	if err != nil {
		t.Fatalf("ResolveProviderAuth returned error: %v", err)
	}
	if got := headers.Headers.Get("Authorization"); got != "Bearer openai-token" {
		t.Fatalf("Authorization = %q", got)
	}
}

func TestResolveProviderAuthCustomProviderDoesNotInheritAmbientAuthLikeRust(t *testing.T) {
	headers, err := ResolveProviderAuth(&auth.AuthDotJSON{
		AuthMode: "chatgpt",
		Tokens:   map[string]any{"access_token": "ambient-token", "chatgpt_account_id": "account-123"},
	}, ProviderInfo{RequiresOpenAIAuth: false})
	if err != nil {
		t.Fatalf("ResolveProviderAuth returned error: %v", err)
	}
	if got := headers.Headers.Get("Authorization"); got != "" {
		t.Fatalf("custom provider inherited Authorization %q", got)
	}
	if got := headers.Headers.Get("ChatGPT-Account-ID"); got != "" {
		t.Fatalf("custom provider inherited ChatGPT-Account-ID %q", got)
	}
}

func TestResolveProviderAuthCustomProviderKeepsExplicitBearerLikeRust(t *testing.T) {
	headers, err := ResolveProviderAuth(&auth.AuthDotJSON{
		AuthMode: "chatgpt",
		Tokens:   map[string]any{"access_token": "ambient-token", "chatgpt_account_id": "account-123"},
	}, ProviderInfo{ExperimentalBearerToken: "provider-token"})
	if err != nil {
		t.Fatalf("ResolveProviderAuth returned error: %v", err)
	}
	if got := headers.Headers.Get("Authorization"); got != "Bearer provider-token" {
		t.Fatalf("Authorization = %q, want provider bearer", got)
	}
	if got := headers.Headers.Get("ChatGPT-Account-ID"); got != "" {
		t.Fatalf("explicit bearer inherited ChatGPT-Account-ID %q", got)
	}
}

func TestResolveProviderAuthOpenAIProviderKeepsAmbientAuthLikeRust(t *testing.T) {
	headers, err := ResolveProviderAuth(&auth.AuthDotJSON{
		AuthMode: "chatgpt",
		Tokens:   map[string]any{"access_token": "ambient-token", "chatgpt_account_id": "account-123"},
	}, ProviderInfo{RequiresOpenAIAuth: true})
	if err != nil {
		t.Fatalf("ResolveProviderAuth returned error: %v", err)
	}
	if got := headers.Headers.Get("Authorization"); got != "Bearer ambient-token" {
		t.Fatalf("Authorization = %q, want ambient token", got)
	}
	if got := headers.Headers.Get("ChatGPT-Account-ID"); got != "account-123" {
		t.Fatalf("ChatGPT-Account-ID = %q, want account-123", got)
	}
}

func TestResolveProviderAuthRejectsBedrockAPIKeyForConfiguredProvider(t *testing.T) {
	_, err := ResolveProviderAuth(&auth.AuthDotJSON{
		AuthMode:      "bedrock-api-key",
		BedrockAPIKey: map[string]string{"api_key": "bedrock"},
	}, ProviderInfo{RequiresOpenAIAuth: true})
	if err == nil {
		t.Fatal("ResolveProviderAuth returned nil error, want failure")
	}
	if !strings.Contains(err.Error(), "Bedrock API key") {
		t.Fatalf("error = %v", err)
	}
}

func TestAuthHeadersFromChatGPTTokens(t *testing.T) {
	headers, err := AuthHeadersFromAuth(auth.AuthDotJSON{
		AuthMode: "chatgpt",
		Tokens: map[string]any{
			"access_token":       "chatgpt-token",
			"account_id":         "acct-123",
			"is_fedramp_account": true,
		},
	})
	if err != nil {
		t.Fatalf("AuthHeadersFromAuth returned error: %v", err)
	}
	if got := headers.Headers.Get("Authorization"); got != "Bearer chatgpt-token" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := headers.Headers.Get("ChatGPT-Account-ID"); got != "acct-123" {
		t.Fatalf("ChatGPT-Account-ID = %q", got)
	}
	if got := headers.Headers.Get("X-OpenAI-Fedramp"); got != "true" {
		t.Fatalf("X-OpenAI-Fedramp = %q", got)
	}
}

func TestAuthHeadersFromPersonalAccessTokenUsesAccountRouting(t *testing.T) {
	headers, err := AuthHeadersFromAuth(auth.AuthDotJSON{
		PersonalAccessToken: "at-test-token",
		Tokens: map[string]any{
			"chatgpt_account_id":         "account-pat",
			"chatgpt_account_is_fedramp": true,
		},
	})
	if err != nil {
		t.Fatalf("AuthHeadersFromAuth returned error: %v", err)
	}
	if got := headers.Headers.Get("Authorization"); got != "Bearer at-test-token" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := headers.Headers.Get("ChatGPT-Account-ID"); got != "account-pat" {
		t.Fatalf("ChatGPT-Account-ID = %q", got)
	}
	if got := headers.Headers.Get("X-OpenAI-Fedramp"); got != "true" {
		t.Fatalf("X-OpenAI-Fedramp = %q", got)
	}
}

func TestAuthHeadersFromExternalChatGPTTokens(t *testing.T) {
	headers, err := AuthHeadersFromAuth(auth.AuthDotJSON{
		AuthMode: "chatgptAuthTokens",
		Tokens: map[string]any{
			"access_token":       "external-token",
			"chatgpt_account_id": "acct-456",
		},
	})
	if err != nil {
		t.Fatalf("AuthHeadersFromAuth returned error: %v", err)
	}
	if got := headers.Headers.Get("Authorization"); got != "Bearer external-token" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := headers.Headers.Get("ChatGPT-Account-ID"); got != "acct-456" {
		t.Fatalf("ChatGPT-Account-ID = %q", got)
	}
}

func TestAuthHeadersFromAgentIdentityDoesNotExposeBearer(t *testing.T) {
	_, err := AuthHeadersFromAuth(auth.AuthDotJSON{
		AuthMode:      "agent-identity",
		AgentIdentity: "jwt-token",
	})
	if err == nil || !strings.Contains(err.Error(), "agent identity auth does not expose a bearer token") {
		t.Fatalf("AuthHeadersFromAuth error = %v", err)
	}
}

func TestAuthHeadersFromAgentIdentityRecordUsesAgentAssertion(t *testing.T) {
	keyMaterial, err := agent.GenerateAgentKeyMaterial()
	if err != nil {
		t.Fatalf("GenerateAgentKeyMaterial() error = %v", err)
	}
	taskID := "task-1"
	headers, err := AuthHeadersFromAuth(auth.AuthDotJSON{
		AuthMode: "agent-identity",
		AgentIdentity: &auth.AgentIdentityAuthRecord{
			AgentRuntimeID:        "agent-1",
			AgentPrivateKey:       keyMaterial.PrivateKeyPKCS8Base64,
			AccountID:             "account-1",
			ChatGPTUserID:         "user-1",
			PlanType:              auth.PlanPro,
			ChatGPTAccountFedRAMP: true,
			TaskID:                &taskID,
		},
	})
	if err != nil {
		t.Fatalf("AuthHeadersFromAuth returned error: %v", err)
	}
	request, err := http.NewRequest(http.MethodPost, "https://example.test/responses", nil)
	if err != nil {
		t.Fatalf("NewRequest returned error: %v", err)
	}
	if err := headers.Apply(context.Background(), request, []byte("{}")); err != nil {
		t.Fatalf("Apply returned error: %v", err)
	}
	if got := request.Header.Get("Authorization"); !strings.HasPrefix(got, "AgentAssertion ") {
		t.Fatalf("Authorization = %q", got)
	}
	if got := request.Header.Get("ChatGPT-Account-ID"); got != "account-1" {
		t.Fatalf("ChatGPT-Account-ID = %q", got)
	}
	if got := request.Header.Get("X-OpenAI-Fedramp"); got != "true" {
		t.Fatalf("X-OpenAI-Fedramp = %q", got)
	}
	if headers.AgentIdentityTelemetry == nil || headers.AgentIdentityTelemetry.AgentID != "agent-1" || headers.AgentIdentityTelemetry.TaskID != "task-1" {
		t.Fatalf("AgentIdentityTelemetry = %#v", headers.AgentIdentityTelemetry)
	}
}
