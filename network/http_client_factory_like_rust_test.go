package network

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func TestHTTPClientFactoryRespectsProxyPolicyAndFallbackCapabilityLikeRust(t *testing.T) {
	factory := NewHTTPClientFactory(HTTPClientOptions{})
	if factory.OutboundProxyPolicy() {
		t.Fatal("default factory unexpectedly respects the system proxy")
	}
	if factory.AllowsSystemProxyFallback() {
		t.Fatal("default factory unexpectedly reports a proxy fallback")
	}
	transport, ok := unwrapHTTPTransport(factory.NewClient(0))
	if !ok {
		t.Fatal("factory client does not expose an HTTP transport")
	}
	if transport.Proxy != nil {
		t.Fatal("respect_system_proxy=false did not disable system proxy selection")
	}

	fallback := NewHTTPClientFactory(HTTPClientOptions{SystemProxyFallback: true})
	if !fallback.AllowsSystemProxyFallback() {
		t.Fatal("system_proxy_fallback capability was not retained")
	}
	fallbackTransport, ok := unwrapHTTPTransport(fallback.NewClient(0))
	if !ok || fallbackTransport.Proxy != nil {
		t.Fatal("system_proxy_fallback changed the primary proxy policy")
	}
	respect := factory.WithRespectSystemProxy(true)
	if !respect.OutboundProxyPolicy() {
		t.Fatal("WithRespectSystemProxy did not update the outbound policy")
	}
	if respect.AllowsSystemProxyFallback() {
		t.Fatal("respect_system_proxy=true must disable proxy fallback")
	}
}

func TestHTTPClientFactoryPSPCookiesAreScopedAndDoNotPolluteSharedJarLikeRust(t *testing.T) {
	target, _ := url.Parse("https://psp-http.chatgpt.com/v1")
	SharedChatGPTCookieJar().SetCookies(target, []*http.Cookie{{Name: "__oailb", Value: "shared-psp", Path: "/", Secure: true}})
	t.Cleanup(func() {
		SharedChatGPTCookieJar().SetCookies(target, []*http.Cookie{{Name: "__oailb", Value: "", Path: "/", MaxAge: -1}})
	})
	for _, raw := range []string{
		"https://psp-http.chatgpt.com/v1",
		"wss://psp-http.chatgpt.com/v1",
	} {
		factory := NewHTTPClientFactory(HTTPClientOptions{
			ChatGPTCookies: []string{"oai-chat-psp=true"},
			Timeout:        0,
		})
		if got := factory.ChatGPTCookieHeader(raw); got != "oai-chat-psp=true; __oailb=shared-psp" && got != "__oailb=shared-psp; oai-chat-psp=true" {
			t.Fatalf("factory cookie header for %s = %q", raw, got)
		}
	}
	factory := NewHTTPClientFactory(HTTPClientOptions{ChatGPTCookies: []string{"oai-chat-psp=true"}})
	if got := factory.ChatGPTCookieHeader("https://psp-http.example.com/v1"); got != "" {
		t.Fatalf("non-ChatGPT factory cookie header = %q, want empty", got)
	}
	if got := factory.ChatGPTCookieHeader("ws://psp-http.chatgpt.com/v1"); got != "" {
		t.Fatalf("insecure websocket factory cookie header = %q, want empty", got)
	}
	if cookies := SharedChatGPTCookieJar().Cookies(target); len(cookies) != 1 || cookies[0].Name != "__oailb" {
		t.Fatalf("shared jar was polluted by process cookies: %#v", cookies)
	}
	if got := WebsocketHandshakeCookiesForClient(factory.NewClient(0), "wss://psp-http.chatgpt.com/v1", http.Header{"X-Test": []string{"1"}}).Get("Cookie"); !strings.Contains(got, "oai-chat-psp=true") {
		t.Fatalf("factory websocket cookie = %q, want process cookie", got)
	}
	explicit := http.Header{"Cookie": []string{"session=caller"}}
	if got := WebsocketHandshakeCookiesForClient(factory.NewClient(0), "wss://psp-http.chatgpt.com/v1", explicit).Get("Cookie"); got != "session=caller" {
		t.Fatalf("explicit websocket cookie = %q", got)
	}
}

func TestHTTPClientFactoryRequestCookieTrueOutwardPriorityAndRedirectProtectionLikeRust(t *testing.T) {
	var seenCookies, seenAuth, seenProxyAuth, seenCustom atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCookies.Store(r.Header.Get("Cookie"))
		seenAuth.Store(r.Header.Get("Authorization"))
		seenProxyAuth.Store(r.Header.Get("Proxy-Authorization"))
		seenCustom.Store(r.Header.Get("X-OpenAI-Test"))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	base := NewHTTPClientFactory(HTTPClientOptions{
		ChatGPTCookies:          []string{"oai-chat-psp=true"},
		ProtectSensitiveHeaders: true,
	})
	client := base.NewClient(0)
	request, err := http.NewRequest(http.MethodGet, server.URL+"/v1", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Cookie", "session=explicit")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("request error = %v", err)
	}
	_ = response.Body.Close()
	if got, _ := seenCookies.Load().(string); got != "session=explicit" {
		t.Fatalf("explicit Cookie header was overwritten: %q", got)
	}

	// The server is not a ChatGPT host, so PSP cookies must not leak there, but
	// the default redirect policy still drops standard credential headers on a
	// cross-origin hop.
	redirectFrom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, server.URL+"/redirected", http.StatusFound)
	}))
	defer redirectFrom.Close()

	redirectClient := NewHTTPClientFactory(HTTPClientOptions{ProtectSensitiveHeaders: true}).NewClient(0)
	redirectRequest, err := http.NewRequest(http.MethodGet, redirectFrom.URL+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	redirectRequest.Header.Set("Authorization", "Bearer secret")
	redirectRequest.Header.Set("Cookie", "session=secret")
	redirectRequest.Header.Set("Proxy-Authorization", "Basic secret")
	redirectRequest.Header.Set("WWW-Authenticate", "Basic realm=x")
	redirectRequest.Header.Set("Cookie2", "$Version=1")
	redirectRequest.Header.Set("X-OpenAI-Test", "secret")
	redirectResponse, err := redirectClient.Do(redirectRequest)
	if err != nil {
		t.Fatalf("redirect request error = %v", err)
	}
	_ = redirectResponse.Body.Close()
	if got, _ := seenCookies.Load().(string); got != "" {
		t.Fatalf("cross-origin Cookie leaked: %q", got)
	}
	if got, _ := seenAuth.Load().(string); got != "" {
		t.Fatalf("cross-origin Authorization leaked: %q", got)
	}
	if got, _ := seenProxyAuth.Load().(string); got != "" {
		t.Fatalf("cross-origin Proxy-Authorization leaked: %q", got)
	}
	if got, _ := seenCustom.Load().(string); got != "" {
		t.Fatalf("cross-origin custom sensitive header leaked: %q", got)
	}
}

func TestHTTPClientFactorySameOriginRedirectAndNetworkPolicyLikeRust(t *testing.T) {
	var seenAuthorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		seenAuthorization = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := NewHTTPClientFactory(HTTPClientOptions{ProtectSensitiveHeaders: true}).NewClient(0)
	request, _ := http.NewRequest(http.MethodGet, server.URL+"/redirect", nil)
	request.Header.Set("Authorization", "Bearer same-origin")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("same-origin request error = %v", err)
	}
	_ = response.Body.Close()
	if seenAuthorization != "Bearer same-origin" {
		t.Fatalf("same-origin Authorization = %q", seenAuthorization)
	}

	controller := NewNetworkPolicyController()
	policy := controller.Policy()
	controller.Publish(policy.Revision(), RestrictedDestinationPolicy([]string{"allowed-policy.example"}))
	policyClient := NewHTTPClientFactory(HTTPClientOptions{}).WithNetworkPolicy(policy).NewClient(0)
	_, err = policyClient.Do(&http.Request{URL: &url.URL{Scheme: "https", Host: "policy-target.example"}})
	if !errors.Is(err, ErrNetworkPolicyDestination) {
		t.Fatalf("policy client error = %v, want destination denial", err)
	}
	if _, err := policyClient.Do(&http.Request{URL: &url.URL{Scheme: "https", Host: "allowed-policy.example"}}); errors.Is(err, ErrNetworkPolicyDestination) {
		t.Fatalf("allowed policy destination was denied: %v", err)
	}
}

func unwrapHTTPTransport(client *http.Client) (*http.Transport, bool) {
	if client == nil {
		return nil, false
	}
	current := client.Transport
	for current != nil {
		switch typed := current.(type) {
		case *http.Transport:
			return typed, true
		case *compressionTransport:
			current = typed.next
		case *chatgptCookieTransport:
			current = typed.next
		case *PolicyRoundTripper:
			current = typed.Next
		case *proxyAuthTransport:
			current = typed.base
		default:
			return nil, false
		}
	}
	return nil, false
}
