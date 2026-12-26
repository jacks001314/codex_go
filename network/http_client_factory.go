package network

import (
	"net/http"
	"net/url"
	"strings"
	"time"
)

// HTTPClientOptions mirrors Rust's LocalSettings::http_client_factory inputs
// (#70165, #70164, #38056). It is a client-side factory description, not a
// server configuration layer.
type HTTPClientOptions struct {
	RespectSystemProxy      bool
	SystemProxyFallback     bool
	ProtectSensitiveHeaders bool
	ChatGPTCookies          []string
	NetworkPolicy           NetworkPolicy
	Timeout                 time.Duration
}

// HTTPClientFactory builds HTTP clients from client-local preferences. It keeps
// the outbound proxy policy, sensitive-header protection, scoped ChatGPT
// cookies, and application network policy in one place, matching Rust's
// HttpClientFactory.
type HTTPClientFactory struct {
	options HTTPClientOptions
}

// NewHTTPClientFactory creates a factory from local client preferences.
func NewHTTPClientFactory(options HTTPClientOptions) *HTTPClientFactory {
	return &HTTPClientFactory{options: options}
}

// WithRespectSystemProxy changes the outbound proxy policy while retaining the
// factory's other settings.
func (f *HTTPClientFactory) WithRespectSystemProxy(respect bool) *HTTPClientFactory {
	if f == nil {
		f = &HTTPClientFactory{}
	}
	clone := *f
	clone.options.RespectSystemProxy = respect
	return &clone
}

// WithNetworkPolicy binds a live application network policy to the factory.
func (f *HTTPClientFactory) WithNetworkPolicy(policy NetworkPolicy) *HTTPClientFactory {
	if f == nil {
		f = &HTTPClientFactory{}
	}
	clone := *f
	clone.options.NetworkPolicy = policy
	return &clone
}

// WithSensitiveHeaderProtection enables removal of headers marked sensitive on
// cross-origin redirects (Rust with_sensitive_header_protection).
func (f *HTTPClientFactory) WithSensitiveHeaderProtection() *HTTPClientFactory {
	if f == nil {
		f = &HTTPClientFactory{}
	}
	clone := *f
	clone.options.ProtectSensitiveHeaders = true
	return &clone
}

// WithChatGPTCookies adds process-scoped cookies to ChatGPT HTTPS/WSS clients.
// These cookies stay on this factory and are never stored in the global jar.
func (f *HTTPClientFactory) WithChatGPTCookies(cookies []string) *HTTPClientFactory {
	if f == nil {
		f = &HTTPClientFactory{}
	}
	clone := *f
	clone.options.ChatGPTCookies = append([]string(nil), cookies...)
	return &clone
}

// AllowsSystemProxyFallback reports whether the factory's capabilities permit a
// safe bootstrap caller to retry through the system proxy. Ordinary HTTP/MCP
// requests never retry automatically.
func (f *HTTPClientFactory) AllowsSystemProxyFallback() bool {
	return f != nil && !f.options.RespectSystemProxy && f.options.SystemProxyFallback
}

// ProtectSensitiveHeaders reports whether cross-origin redirects remove
// headers marked sensitive by Codex/client authentication layers.
func (f *HTTPClientFactory) ProtectSensitiveHeaders() bool {
	return f != nil && f.options.ProtectSensitiveHeaders
}

// OutboundProxyPolicy returns true when the factory respects the host system
// proxy. It is kept for parity with Rust's OutboundProxyPolicy distinction.
func (f *HTTPClientFactory) OutboundProxyPolicy() bool {
	return f != nil && f.options.RespectSystemProxy
}

// NewClient builds one HTTP client with the factory's current settings.
func (f *HTTPClientFactory) NewClient(timeout time.Duration) *http.Client {
	if f == nil {
		return NewHTTPClient(false, timeout)
	}
	options := f.options
	if timeout == 0 {
		timeout = options.Timeout
	}
	client := NewHTTPClient(options.RespectSystemProxy, timeout)
	if len(options.ChatGPTCookies) > 0 {
		client.Jar = newFactoryScopeCookieJar(f)
		client.Transport = withChatGPTCookiesTransport(client.Transport, options.ChatGPTCookies)
	}
	client.CheckRedirect = ProtectSensitiveRedirect(client.CheckRedirect, options.ProtectSensitiveHeaders)
	client = PolicyHTTPClient(options.NetworkPolicy, client)
	return client
}

// ChatGPTCookieHeader returns the configured factory cookies combined with the
// shared ChatGPT infrastructure cookies for a ChatGPT HTTPS/WSS target (Rust
// HttpClientFactory::chatgpt_cookie_header). An explicit Cookie header wins.
func (f *HTTPClientFactory) ChatGPTCookieHeader(rawURL string) string {
	return factoryChatGPTCookieHeader(f, rawURL)
}

// WebsocketHandshakeCookies returns handshake headers with configured and
// shared ChatGPT cookies. An explicit caller Cookie header wins.
func (f *HTTPClientFactory) WebsocketHandshakeCookies(rawURL string, header http.Header) http.Header {
	if header.Get("Cookie") != "" {
		return header
	}
	cookie := f.ChatGPTCookieHeader(rawURL)
	if cookie == "" {
		return header
	}
	cloned := header.Clone()
	if cloned == nil {
		cloned = make(http.Header)
	}
	cloned.Set("Cookie", cookie)
	return cloned
}

func factoryChatGPTCookieHeader(f *HTTPClientFactory, rawURL string) string {
	target := chatGPTCookieURL(rawURL)
	if target == nil {
		return ""
	}
	parts := make([]string, 0, 2)
	for _, cookie := range SharedChatGPTCookieJar().Cookies(target) {
		if cookie != nil {
			parts = append(parts, cookie.Name+"="+cookie.Value)
		}
	}
	if f != nil {
		for _, cookie := range f.options.ChatGPTCookies {
			if value := strings.TrimSpace(cookie); value != "" {
				parts = append(parts, value)
			}
		}
	}
	return strings.Join(parts, "; ")
}

type chatgptCookieTransport struct {
	next    http.RoundTripper
	cookies []string
}

func (t *chatgptCookieTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if t != nil && len(t.cookies) > 0 && request != nil && request.URL != nil && isChatGPTCookieURL(request.URL) {
		if request.Header.Get("Cookie") == "" && len(request.Header.Values("Cookie")) == 0 {
			request = request.Clone(request.Context())
			parts := make([]string, 0, len(t.cookies)+1)
			for _, cookie := range SharedChatGPTCookieJar().Cookies(request.URL) {
				if cookie != nil {
					parts = append(parts, cookie.Name+"="+cookie.Value)
				}
			}
			for _, cookie := range t.cookies {
				if value := strings.TrimSpace(cookie); value != "" {
					parts = append(parts, value)
				}
			}
			if len(parts) > 0 {
				request.Header.Set("Cookie", strings.Join(parts, "; "))
			}
		}
	}
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(request)
}

func (t *chatgptCookieTransport) CloseIdleConnections() {
	if closer, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func withChatGPTCookiesTransport(roundTripper http.RoundTripper, cookies []string) http.RoundTripper {
	return &chatgptCookieTransport{next: roundTripper, cookies: append([]string(nil), cookies...)}
}

// factoryScopeCookieJar stores only allowlisted infrastructure cookies in the
// shared jar and returns no Cookies to the Go client: the transport builds the
// ChatGPT cookie header itself so explicit request Cookie headers stay
// authoritative and configured cookies never enter the global jar.
type factoryScopeCookieJar struct {
	factory *HTTPClientFactory
}

func newFactoryScopeCookieJar(factory *HTTPClientFactory) http.CookieJar {
	return &factoryScopeCookieJar{factory: factory}
}

func (j *factoryScopeCookieJar) SetCookies(target *url.URL, cookies []*http.Cookie) {
	if j == nil {
		return
	}
	SharedChatGPTCookieJar().SetCookies(target, cookies)
}

func (j *factoryScopeCookieJar) Cookies(_ *url.URL) []*http.Cookie {
	return nil
}

// ChatGPTCookieHeaderForClient returns the ChatGPT cookie header for a client
// built by NewClient. Clients without a factory jar use the shared jar, leaving
// existing non-factory callers unchanged.
func ChatGPTCookieHeaderForClient(client *http.Client, rawURL string) string {
	if client != nil {
		if provider, ok := client.Jar.(interface{ ChatGPTCookieHeader(string) string }); ok {
			return provider.ChatGPTCookieHeader(rawURL)
		}
	}
	return ChatGPTCookieHeader(rawURL)
}

func (j *factoryScopeCookieJar) ChatGPTCookieHeader(rawURL string) string {
	if j == nil {
		return ChatGPTCookieHeader(rawURL)
	}
	return factoryChatGPTCookieHeader(j.factory, rawURL)
}

// WebsocketHandshakeCookiesForClient returns WebSocket handshake headers with
// factory-scoped and shared ChatGPT cookies when no explicit Cookie is present.
func WebsocketHandshakeCookiesForClient(client *http.Client, rawURL string, header http.Header) http.Header {
	if header.Get("Cookie") != "" {
		return header
	}
	cookie := ChatGPTCookieHeaderForClient(client, rawURL)
	if cookie == "" {
		return header
	}
	cloned := header.Clone()
	if cloned == nil {
		cloned = make(http.Header)
	}
	cloned.Set("Cookie", cookie)
	return cloned
}

// IsSensitiveRedirectHeader reports whether a header must be removed on a
// cross-origin redirect when sensitive header protection is enabled.
func IsSensitiveRedirectHeader(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch lower {
	case "authorization", "cookie", "proxy-authorization", "www-authenticate", "cookie2":
		return true
	case "x-openai-agent-assertion", "chatgpt-account-id", "openai-organization", "openai-project",
		"x-api-key", "api-key", "anthropic-api-key", "x-goog-api-key", "x-openai-fedramp":
		return true
	}
	return strings.HasPrefix(lower, "x-api-") || strings.HasPrefix(lower, "x-openai-") || strings.HasPrefix(lower, "x-auth-")
}

// ProtectSensitiveRedirect wraps an http.Client CheckRedirect policy so
// cross-origin redirects always drop standard credential headers and, when
// protectSensitiveHeaders is true, drop custom credential headers as well.
// Same-origin redirects keep their headers.
func ProtectSensitiveRedirect(next func(*http.Request, []*http.Request) error, protectSensitiveHeaders bool) func(*http.Request, []*http.Request) error {
	return func(request *http.Request, via []*http.Request) error {
		if request != nil && len(via) > 0 {
			previous := via[len(via)-1]
			if previous != nil && previous.URL != nil && request.URL != nil && !sameHTTPOrigin(previous.URL, request.URL) {
				for _, name := range []string{"Authorization", "Cookie", "Proxy-Authorization", "WWW-Authenticate", "Cookie2"} {
					request.Header.Del(name)
				}
				if protectSensitiveHeaders {
					for name := range request.Header {
						if IsSensitiveRedirectHeader(name) {
							request.Header.Del(name)
						}
					}
				}
			}
		}
		if next != nil {
			return next(request, via)
		}
		return nil
	}
}

func sameHTTPOrigin(previous, next *url.URL) bool {
	if previous == nil || next == nil {
		return false
	}
	return strings.EqualFold(previous.Scheme, next.Scheme) && strings.EqualFold(previous.Host, next.Host)
}
