package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"codex_go/headershelper"
)

var mcpHTTPHeadersHelperReserved = map[string]bool{
	"accept": true, "authorization": true, "connection": true,
	"content-encoding": true, "content-length": true, "content-type": true,
	"host": true, "keep-alive": true, "last-event-id": true,
	"mcp-protocol-version": true, "mcp-session-id": true, "origin": true,
	"proxy-connection": true, "referer": true, "te": true, "trailer": true,
	"transfer-encoding": true, "upgrade": true,
}

// mcpHTTPHeadersHelper is one configured local helper launch (Rust #64672
// McpHttpHeadersHelper): EnvVars nil keeps shell-command syntax, while a
// non-nil list - even an empty one after a revocation - launches the helper
// executable directly with exactly the granted host variables.
type mcpHTTPHeadersHelper struct {
	command string
	envVars []string
	direct  bool
}

// mcpHTTPHeadersHelperFromConfig builds the launch shape for a server config.
func mcpHTTPHeadersHelperFromConfig(config *ServerConfig) (mcpHTTPHeadersHelper, bool) {
	if config == nil {
		return mcpHTTPHeadersHelper{}, false
	}
	command := strings.TrimSpace(config.HTTPHeadersHelper)
	if command == "" {
		return mcpHTTPHeadersHelper{}, false
	}
	helper := mcpHTTPHeadersHelper{command: command}
	if config.HTTPHeadersHelperGrant != nil {
		helper.envVars = append([]string{}, (*config.HTTPHeadersHelperGrant)...)
		helper.direct = true
	}
	return helper, true
}

type mcpHTTPHeadersHelperTransport struct {
	base   http.RoundTripper
	origin string
	helper mcpHTTPHeadersHelper
	cwd    string
	run    func(context.Context, mcpHTTPHeadersHelper, string) (http.Header, error)

	once sync.Once
	mu   sync.Mutex
	// headers is the last successful helper response. epoch advances after every
	// refresh attempt (success, failure, or unchanged) so concurrent rejections
	// from the same cohort share one helper invocation.
	headers     http.Header
	err         error
	epoch       uint64
	refreshing  bool
	refreshDone chan struct{}
	refreshErr  error
}

func newMCPHTTPHeadersHelperTransport(base http.RoundTripper, serverURL string, helper mcpHTTPHeadersHelper, cwd string) (*mcpHTTPHeadersHelperTransport, error) {
	parsed, err := url.Parse(strings.TrimSpace(serverURL))
	if err != nil {
		return nil, fmt.Errorf("invalid MCP HTTP headers helper URL: %w", err)
	}
	if strings.TrimSpace(helper.command) == "" {
		return nil, fmt.Errorf("http_headers_helper must not be empty")
	}
	if helper.direct && !mcpHTTPHeadersHelperExecutablePath(helper.command) {
		return nil, fmt.Errorf("MCP HTTP headers helper with http_headers_helper_env_vars requires %s", mcpHTTPHeadersHelperExecutableRequirement())
	}
	return &mcpHTTPHeadersHelperTransport{
		base:   base,
		origin: parsed.Scheme + "://" + parsed.Host,
		helper: helper,
		cwd:    cwd,
		run:    runMCPHTTPHeadersHelperContext,
	}, nil
}

// mcpHTTPHeadersHelperExecutablePath mirrors Rust is_absolute_helper_executable:
// a direct launch needs an absolute path, and Windows also needs an .exe suffix.
func mcpHTTPHeadersHelperExecutablePath(command string) bool {
	if !filepath.IsAbs(strings.TrimSpace(command)) {
		return false
	}
	if runtime.GOOS != "windows" {
		return true
	}
	return strings.EqualFold(filepath.Ext(command), ".exe")
}

func mcpHTTPHeadersHelperExecutableRequirement() string {
	if runtime.GOOS == "windows" {
		return "an absolute .exe path on Windows"
	}
	return "an absolute executable path"
}

func (t *mcpHTTPHeadersHelperTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if t == nil || request == nil || request.URL == nil {
		return nil, fmt.Errorf("nil MCP HTTP headers helper request")
	}
	if request.URL.Scheme+"://"+request.URL.Host != t.origin {
		return t.roundTrip(request, nil)
	}
	headers, epoch, err := t.headersForRequest()
	if err != nil {
		return nil, err
	}
	response, err := t.roundTrip(request, headers)
	if err != nil || response == nil || request.Method != http.MethodPost || (response.StatusCode != http.StatusUnauthorized && response.StatusCode != http.StatusForbidden) {
		return response, err
	}
	refreshed, nextEpoch, refreshErr := t.refreshHeaders(request.Context(), epoch)
	if refreshErr != nil || nextEpoch == epoch || headersEqual(headers, refreshed) {
		return response, err
	}
	_ = response.Body.Close()
	return t.roundTrip(request, refreshed)
}

func (t *mcpHTTPHeadersHelperTransport) roundTrip(request *http.Request, headers http.Header) (*http.Response, error) {
	cloned := request.Clone(request.Context())
	cloned.Header = request.Header.Clone()
	explicitAuthorization := strings.TrimSpace(cloned.Header.Get("Authorization")) != ""
	for name, values := range headers {
		if explicitAuthorization && strings.EqualFold(name, "Authorization") {
			continue
		}
		cloned.Header.Del(name)
		for _, value := range values {
			cloned.Header.Add(name, value)
		}
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(cloned)
}

func (t *mcpHTTPHeadersHelperTransport) headersForRequest() (http.Header, uint64, error) {
	t.once.Do(func() {
		headers, err := t.run(context.Background(), t.helper, t.cwd)
		t.mu.Lock()
		t.headers = headers
		t.err = err
		t.mu.Unlock()
	})
	t.mu.Lock()
	defer t.mu.Unlock()
	return cloneHTTPHeaderForHelper(t.headers), t.epoch, t.err
}

func (t *mcpHTTPHeadersHelperTransport) refreshHeaders(ctx context.Context, rejectedEpoch uint64) (http.Header, uint64, error) {
	t.mu.Lock()
	if t.epoch != rejectedEpoch {
		headers, epoch, err := cloneHTTPHeaderForHelper(t.headers), t.epoch, t.refreshErr
		t.mu.Unlock()
		return headers, epoch, err
	}
	if !t.refreshing {
		t.refreshing = true
		t.refreshDone = make(chan struct{})
		t.refreshErr = nil
		done := t.refreshDone
		helper, cwd := t.helper, t.cwd
		go func() {
			headers, err := t.run(context.Background(), helper, cwd)
			t.mu.Lock()
			if err == nil && headers != nil {
				t.headers = headers
			}
			t.refreshErr = err
			t.epoch = rejectedEpoch + 1
			t.refreshing = false
			close(done)
			t.mu.Unlock()
		}()
	}
	done := t.refreshDone
	t.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		return nil, rejectedEpoch, ctx.Err()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return cloneHTTPHeaderForHelper(t.headers), t.epoch, t.refreshErr
}

func headersEqual(left http.Header, right http.Header) bool {
	if len(left) != len(right) {
		return false
	}
	for name, values := range left {
		other := right.Values(name)
		if len(other) != len(values) {
			return false
		}
		for index := range values {
			if other[index] != values[index] {
				return false
			}
		}
	}
	return true
}

func cloneHTTPHeaderForHelper(header http.Header) http.Header {
	if header == nil {
		return nil
	}
	return header.Clone()
}

// runMCPHTTPHeadersHelper executes the helper through the shared runner and
// keeps MCP's reserved-header contract (Rust #61018 keeps that validation in
// rmcp-client).
func runMCPHTTPHeadersHelper(helper mcpHTTPHeadersHelper, cwd string) (http.Header, error) {
	return runMCPHTTPHeadersHelperContext(context.Background(), helper, cwd)
}

func runMCPHTTPHeadersHelperContext(ctx context.Context, helper mcpHTTPHeadersHelper, cwd string) (http.Header, error) {
	env, err := mcpHTTPHeadersHelperEnv(helper)
	if err != nil {
		return nil, fmt.Errorf("MCP HTTP headers helper failed: %w", err)
	}
	headers, err := headershelper.RunWithOptions(ctx, helper.command, cwd, headershelper.RunOptions{Executable: helper.direct, Env: env})
	if err != nil {
		return nil, fmt.Errorf("MCP HTTP headers helper failed: %w", err)
	}
	return mcpHTTPHeadersFromHelper(headers)
}

// mcpHTTPHeadersHelperEnv mirrors Rust's helper environment: the restricted MCP
// server environment plus exactly the variables the configuration granted. A
// helper without a grant still runs with the restricted environment instead of
// inheriting every host variable.
func mcpHTTPHeadersHelperEnv(helper mcpHTTPHeadersHelper) ([]string, error) {
	envVars := make([]EnvVar, 0, len(helper.envVars))
	for _, name := range helper.envVars {
		envVars = append(envVars, EnvVar{Name: name})
	}
	env, err := createEnvForMCPServer(nil, envVars)
	if err != nil {
		return nil, err
	}
	pairs := envPairs(env)
	sort.Strings(pairs)
	return pairs, nil
}

// parseMCPHTTPHeadersHelperOutput parses one helper response and applies MCP's
// reserved-header contract.
func parseMCPHTTPHeadersHelperOutput(data []byte) (http.Header, error) {
	headers, err := headershelper.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("MCP HTTP headers helper failed: %w", err)
	}
	return mcpHTTPHeadersFromHelper(headers)
}

func mcpHTTPHeadersFromHelper(helperHeaders headershelper.Headers) (http.Header, error) {
	headers := helperHeaders.HTTPHeader()
	for name := range headers {
		if mcpHTTPHeadersHelperReserved[strings.ToLower(name)] {
			return nil, fmt.Errorf("MCP HTTP headers helper returned a reserved header")
		}
	}
	return headers, nil
}
