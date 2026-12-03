package model

import (
	"context"
	"net/http"
	"testing"

	"codex_go/codexapi"
	"codex_go/runtimeauth"
)

// Mirrors Rust #65183: the installation ID header only reaches a trusted OpenAI
// destination, only when the value is usable, and a fragment disqualifies the
// URL. A WebSocket destination is judged as its https equivalent.
func TestResponsesInstallationIDHeaderLikeRust(t *testing.T) {
	const installationID = "install-123"

	cases := []struct {
		name           string
		destination    string
		installationID string
		want           bool
	}{
		{name: "https api host", destination: "https://api.openai.com/v1/responses", installationID: installationID, want: true},
		{name: "chatgpt backend", destination: "https://chatgpt.com/backend-api/codex/responses", installationID: installationID, want: true},
		{name: "websocket handshake", destination: "wss://chatgpt.com/backend-api/codex/responses", installationID: installationID, want: true},
		{name: "fragment", destination: "https://api.openai.com/v1/responses#frag", installationID: installationID, want: false},
		{name: "third party", destination: "https://example.com/v1/responses", installationID: installationID, want: false},
		{name: "insecure scheme", destination: "http://api.openai.com/v1/responses", installationID: installationID, want: false},
		{name: "empty installation id", destination: "https://api.openai.com/v1/responses", installationID: "  ", want: false},
		{name: "invalid header value", destination: "https://api.openai.com/v1/responses", installationID: "a\r\nb", want: false},
	}
	for _, testCase := range cases {
		headers := http.Header{}
		addResponsesInstallationIDHeader(headers, testCase.destination, testCase.installationID)
		got := headers.Get(codexapi.ClientCodexInstallationIDHeader)
		if testCase.want && got != installationID {
			t.Fatalf("%s: header = %q, want %q", testCase.name, got, installationID)
		}
		if !testCase.want && got != "" {
			t.Fatalf("%s: header = %q, want it omitted", testCase.name, got)
		}
	}
}

// Mirrors Rust #65183: the header is gated on an attached credential, so an
// unauthenticated request never carries it.
func TestResponsesAuthHeaderAttachedLikeRust(t *testing.T) {
	authorization := http.Header{}
	authorization.Set("Authorization", "Bearer token")
	assertion := http.Header{}
	assertion.Set(runtimeauth.AssertionHeader, "assertion")
	blank := http.Header{}
	blank.Set("Authorization", "  ")
	cases := map[string]struct {
		header http.Header
		want   bool
	}{
		"none":          {header: http.Header{}, want: false},
		"authorization": {header: authorization, want: true},
		"assertion":     {header: assertion, want: true},
		"blank auth":    {header: blank, want: false},
	}
	for name, testCase := range cases {
		if got := responsesAuthHeaderAttached(testCase.header); got != testCase.want {
			t.Fatalf("%s: attached = %v, want %v", name, got, testCase.want)
		}
	}
	if responsesAuthHeaderAttached(nil) {
		t.Fatal("nil header reported an attached credential")
	}
}

// Mirrors Rust #65183 end to end for the Responses HTTP request: an
// authenticated request to a trusted OpenAI endpoint carries the header, and the
// same request without a credential does not.
func TestResponsesHTTPRequestInstallationIDWiringLikeRust(t *testing.T) {
	apiRequest := func() *responsesAgentRequest {
		return &responsesAgentRequest{
			Model:          "gpt-test",
			ClientMetadata: map[string]string{codexapi.ClientCodexInstallationIDHeader: "install-123"},
		}
	}
	authenticated := NewResponsesAgentRunner(&ResponsesAgentOptions{
		Provider: &APIProvider{Name: OpenAIProviderName, BaseURL: "https://api.openai.com/v1"},
		Auth:     &AuthHeaders{Headers: http.Header{"Authorization": []string{"Bearer token"}}},
	})
	request, err := authenticated.newResponsesHTTPRequest(context.Background(), &AgentRequest{Model: "gpt-test"}, apiRequest(), "")
	if err != nil {
		t.Fatalf("newResponsesHTTPRequest() error = %v", err)
	}
	if got := request.Header.Get(codexapi.ClientCodexInstallationIDHeader); got != "install-123" {
		t.Fatalf("authenticated installation id header = %q, want install-123", got)
	}

	unauthenticated := NewResponsesAgentRunner(&ResponsesAgentOptions{
		Provider: &APIProvider{Name: OpenAIProviderName, BaseURL: "https://api.openai.com/v1"},
	})
	request, err = unauthenticated.newResponsesHTTPRequest(context.Background(), &AgentRequest{Model: "gpt-test"}, apiRequest(), "")
	if err != nil {
		t.Fatalf("newResponsesHTTPRequest() error = %v", err)
	}
	if got := request.Header.Get(codexapi.ClientCodexInstallationIDHeader); got != "" {
		t.Fatalf("unauthenticated installation id header = %q, want it omitted", got)
	}

	thirdParty := NewResponsesAgentRunner(&ResponsesAgentOptions{
		Provider: &APIProvider{Name: "custom", BaseURL: "https://example.test/v1"},
		Auth:     &AuthHeaders{Headers: http.Header{"Authorization": []string{"Bearer token"}}},
	})
	request, err = thirdParty.newResponsesHTTPRequest(context.Background(), &AgentRequest{Model: "gpt-test"}, apiRequest(), "")
	if err != nil {
		t.Fatalf("newResponsesHTTPRequest() error = %v", err)
	}
	if got := request.Header.Get(codexapi.ClientCodexInstallationIDHeader); got != "" {
		t.Fatalf("third-party installation id header = %q, want it omitted", got)
	}
}
