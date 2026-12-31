package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"codex_go/codexapi"
	"codex_go/model"

	"golang.org/x/oauth2"
)

const (
	mcpHTTPProtocolVersionHeader = "MCP-Protocol-Version"
	mcpHTTPSessionIDHeader       = "Mcp-Session-Id"
	mcpJSONRPCInternalErrorCode  = int64(-32603)
)

var mcpStreamableHTTPRetryDelays = []time.Duration{250 * time.Millisecond, time.Second}

// errMCPToolContinuationNotRestarted reports that session recovery refused to
// replay a tool call whose continuation had already submitted a signed
// verification proof (Rust #44346).
var errMCPToolContinuationNotRestarted = errors.New("MCP tool continuation failed; the tool was not restarted")

var errHTTPMCPClientShutDown = errors.New("MCP client is shut down")

// tokenHasExpired reports whether a stored access token is past its expiry
// boundary. Rust #43947 uses the real expiry here (not the refresh-skew buffer)
// so a failed proactive refresh stays an ordinary error while the token is
// still usable.
func tokenHasExpired(tokens *OAuthTokenSet, now time.Time) bool {
	if tokens == nil || tokens.ExpiresAtMillis == nil {
		return false
	}
	return !now.Before(time.UnixMilli(*tokens.ExpiresAtMillis))
}

// adoptRefreshedOAuthCredential re-reads the OAuth store after a failed refresh
// so a login completed concurrently can be adopted instead of prompting again
// (Rust #43947). It returns (nil, nil) when the original error should be
// returned and (nil, err) when reauthentication is required.
func (c *httpClient) adoptRefreshedOAuthCredential(previous *OAuthTokenSet, serverName string, codexHome string) (*OAuthTokenSet, error) {
	if c == nil || c.config == nil {
		return nil, nil
	}
	if !tokenHasExpired(previous, time.Now()) {
		return nil, nil
	}
	replacement, err := NewOAuthStoreWithMode(codexHome, c.config.OAuthCredentialsStoreMode).Load(serverName, c.config.URL)
	if err != nil || replacement == nil {
		return nil, nil
	}
	if tokenHasExpired(replacement, time.Now()) {
		return nil, nil
	}
	if strings.TrimSpace(replacement.ClientID) == "" || strings.TrimSpace(replacement.AccessToken) == "" {
		return nil, nil
	}
	// Refresh credentials must stay bound to the issuer already validated for
	// this authorization manager; an unbound or different issuer requires
	// reauthentication.
	if strings.TrimSpace(replacement.RefreshToken) != "" &&
		(strings.TrimSpace(replacement.Issuer) == "" || strings.TrimSpace(replacement.Issuer) != strings.TrimSpace(previous.Issuer)) {
		return nil, errors.New("MCP OAuth reauthentication required: stored refresh credential issuer changed")
	}
	return replacement, nil
}

type httpRPCResponse struct {
	JSONRPC   string           `json:"jsonrpc"`
	ID        int64            `json:"id,omitempty"`
	Result    *json.RawMessage `json:"result,omitempty"`
	Error     *stdioRPCError   `json:"error,omitempty"`
	idPresent bool
	idNumeric bool
}

// mcpDeadlineResponseBody keeps a handshake deadline context alive until the
// caller consumes the response body. Cancelling the context inside doRPC
// (before initialize/discover read the JSON body) surfaces spurious
// "context canceled" failures whenever the server does not deliver the body in
// the same packet as the headers.
type mcpDeadlineResponseBody struct {
	io.ReadCloser
	cancelOnce sync.Once
	cancel     context.CancelFunc
}

func (b *mcpDeadlineResponseBody) Close() error {
	if b == nil {
		return nil
	}
	b.cancelOnce.Do(b.cancel)
	if b.ReadCloser == nil {
		return nil
	}
	return b.ReadCloser.Close()
}

type mcpHTTPStatusError struct {
	Method     string
	Status     string
	StatusCode int
	Detail     string
	// WWWAuthenticate carries the challenge header values returned with a 401
	// Unauthorized response, so callers can surface interactive login hints
	// (Rust #42552).
	WWWAuthenticate []string
	RetryAfter      time.Duration
}

// mcpAuthenticationRequiredError marks a tool call that must not be sent
// unauthenticated because the local OAuth credential is expired and could not
// be refreshed (Rust #43947). The tool executor converts it into the reconnect
// signal without exposing provider or transport details.
type mcpAuthenticationRequiredError struct{}

func (e *mcpAuthenticationRequiredError) Error() string {
	return "MCP authentication required. Reconnect to continue using this server."
}

var errMCPAuthenticationRequired = &mcpAuthenticationRequiredError{}

func (e *mcpHTTPStatusError) Error() string {
	if e == nil {
		return ""
	}
	if strings.TrimSpace(e.Detail) != "" {
		return fmt.Sprintf("MCP HTTP %s failed: %s: %s", e.Method, e.Status, strings.TrimSpace(e.Detail))
	}
	return fmt.Sprintf("MCP HTTP %s failed: %s", e.Method, e.Status)
}

func (e *mcpHTTPStatusError) IsStatus(statusCode int) bool {
	return e != nil && e.StatusCode == statusCode
}

func (e *mcpHTTPStatusError) CombinedWWWAuthenticate() string {
	if e == nil {
		return ""
	}
	return strings.Join(e.WWWAuthenticate, ", ")
}

type httpClient struct {
	config         *ServerConfig
	client         *http.Client
	mu             sync.Mutex
	capabilitiesMu sync.Mutex
	closed         bool
	// closeRequested is published before Close waits for an in-flight call to
	// release mu. Recovery can therefore reject and clean up a newly allocated
	// session instead of committing it after shutdown has started (Rust
	// #64011).
	closeRequested atomic.Bool
	// connectionClosed is closed by Close so accepted-task waiters wake
	// immediately, matching Rust's shutdown cancellation token.
	closeOnce        sync.Once
	connectionClosed chan struct{}
	nextID           atomic.Int64
	initialized      bool
	// startupComplete mirrors `initialized` without the mutex so connection
	// reuse can distinguish a ready client from a pending startup (Rust #40636).
	startupComplete atomic.Bool
	// modernVersionOffered records that this handshake's server/discover
	// answered with a modern protocol offer, so a later rejected probe is a
	// discovery failure instead of a legacy fallback (Rust #65755).
	modernVersionOffered atomic.Bool
	// handshakeFinalAttempt lets a sessionless discovery distinguish a
	// transient 5xx from a legacy server that consistently rejects the probe.
	handshakeFinalAttempt atomic.Bool
	// startupWarningEmitted gates the credential-free startup warning so one
	// Streamable HTTP connection reports its first startup problem only once
	// (Rust #62906 startup_warning_emitted).
	startupWarningEmitted atomic.Bool
	sessionID             string
	serverName            string
	threadID              string
	turnID                string
	itemID                string
	roots                 []MCPRoot
	elicitation           MCPElicitationHandler
	progress              MCPProgressHandler
	openAIForm            bool
	userVerification      bool
	emaAuth               bool
	// networkPolicy advertises the experimental call-scoped network policy
	// capability to a trusted ChatGPT origin (Rust #56278).
	networkPolicy                      bool
	protocolMode                       MCPProtocolMode
	negotiatedProtocolVersion          string
	retrySleep                         func(time.Duration)
	supportsSandboxStateMetaCapability bool
	// serverCapabilities is the initialized server's advertised capabilities
	// object (Rust #44826); nil when unavailable.
	serverCapabilities   json.RawMessage
	initializeDeadline   time.Time
	initializeDeadlineOn bool
	// toolListChanges counts tools/list_changed notifications received on this
	// connection, so a catalog captured before one is never reused
	// (Rust #54656).
	toolListChanges mcpToolListRevision
	// catalog is the tool catalog this exact connection has published. It is
	// created lazily so callers without a catalog keep working (Rust #43031).
	catalogOnce sync.Once
	catalog     *clientToolCatalog
	// cleanupMu coordinates deletion of sessions allocated by a handshake that
	// has not been committed to this connection. A failed initialization can
	// race client teardown, so only one DELETE may own each session ID.
	cleanupMu               sync.Mutex
	pendingHandshakeSession map[string]struct{}
	sessionDeletions        map[string]*mcpSessionDeletion
}

type mcpSessionDeletion struct {
	sessionID string
	ctx       context.Context
	done      chan struct{}
	err       error
}

// toolCatalog returns the catalog owned by this connection, creating an empty
// one on first use.
func (c *httpClient) toolCatalog() *clientToolCatalog {
	if c == nil {
		return nil
	}
	c.catalogOnce.Do(func() {
		c.catalog = newClientToolCatalog(nil)
	})
	return c.catalog
}

type httpClientCallOptions struct {
	ServerName  string
	ThreadID    string
	TurnID      string
	ItemID      string
	Roots       []MCPRoot
	Elicitation MCPElicitationHandler
	Progress    MCPProgressHandler
	// DiscoveryModel is the active model for the hosted Apps tools/list
	// metadata. It applies to discovery only; the value is an object in _meta.
	DiscoveryModel string
	// DisableTransientRetries is used by bounded model-switch listings: a
	// failed attempt must surface once so the step can keep its fallback and
	// retry on the next step (Rust #66744).
	DisableTransientRetries bool
	// MetaForSession rebuilds the request _meta against the session that sends
	// each attempt, so a recovery retry resolves policy metadata against the
	// capabilities it negotiated (Rust #56278).
	MetaForSession func(capabilities json.RawMessage) (any, error)
	// OnTaskAccepted releases catalog/admission authority as soon as the
	// server returns a task handle.
	OnTaskAccepted func()
}

type mcpOAuthHeaderTransport struct {
	base           http.RoundTripper
	httpHeaders    map[string]string
	envHTTPHeaders map[string]string
}

func (t *mcpOAuthHeaderTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	cloned := request.Clone(request.Context())
	cloned.Header = request.Header.Clone()
	defaults := http.Header{"User-Agent": []string{mcpUserAgent()}}
	applyMCPHTTPHeaders(&http.Request{Header: defaults}, t.httpHeaders, t.envHTTPHeaders)
	for name, values := range defaults {
		if httpHeaderContainsKey(cloned.Header, name) {
			continue
		}
		cloned.Header[name] = append([]string(nil), values...)
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(cloned)
}

func httpHeaderContainsKey(headers http.Header, target string) bool {
	for name := range headers {
		if strings.EqualFold(name, target) {
			return true
		}
	}
	return false
}

func listMCPInventory(config *ServerConfig) (*stdioInventory, error) {
	if strings.TrimSpace(config.URL) != "" {
		return listMCPHTTPInventory(config)
	}
	if strings.TrimSpace(config.Command) != "" {
		return listMCPStdioInventory(config)
	}
	return &stdioInventory{}, nil
}

func isRunnableMCPConfig(config *ServerConfig) bool {
	return config != nil && (strings.TrimSpace(config.Command) != "" || strings.TrimSpace(config.URL) != "")
}

func listMCPHTTPInventory(config *ServerConfig) (*stdioInventory, error) {
	client := newMCPHTTPClient(config)
	return listMCPHTTPInventoryWithClient(client)
}

func listMCPHTTPInventoryWithClient(client *httpClient) (*stdioInventory, error) {
	return listMCPHTTPInventoryWithOptions(client, "", "", nil, false)
}

// listMCPHTTPInventoryWithOptions lists one remote server's catalog. When
// skipResourceTemplates is set the template listing is not requested and the
// reported template list stays empty (Rust #57861: hosted Apps always answers
// `resources/templates/list` with an empty list).
func listMCPHTTPInventoryWithOptions(client *httpClient, serverName string, threadID string, roots []MCPRoot, skipResourceTemplates bool, startupScope ...string) (*stdioInventory, error) {
	return listMCPHTTPInventoryWithDetail(client, serverName, threadID, roots, true, skipResourceTemplates, startupScope...)
}

// listMCPHTTPInventoryWithDetail lists one remote server's catalog, optionally
// skipping the resource listings a ToolsAndAuthOnly status read does not need
// (Rust McpSnapshotDetail).
func listMCPHTTPInventoryWithDetail(client *httpClient, serverName string, threadID string, roots []MCPRoot, includeInventory bool, skipResourceTemplates bool, startupScope ...string) (*stdioInventory, error) {
	return listMCPHTTPInventoryWithDetailAndModel(client, serverName, threadID, roots, includeInventory, skipResourceTemplates, "", startupScope...)
}

// listMCPHTTPInventoryWithDetailAndModel lists with the active discovery model
// for the hosted Codex Apps tools/list metadata. The legacy entry point keeps
// the existing call sites and tests unchanged.
func listMCPHTTPInventoryWithDetailAndModel(client *httpClient, serverName string, threadID string, roots []MCPRoot, includeInventory bool, skipResourceTemplates bool, discoveryModel string, startupScope ...string) (*stdioInventory, error) {
	result := &stdioInventory{}
	options := &httpClientCallOptions{ServerName: serverName, ThreadID: threadID, Roots: roots, DiscoveryModel: discoveryModel}
	var tools []MCPToolInfo
	var toolListMeta json.RawMessage
	var err error
	if len(startupScope) > 0 && startupScope[0] != "" {
		timeout := client.config.StartupTimeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		tools, toolListMeta, err = listAppsStartupTools(ctx, client, options, startupScope[0], &sharedAppsStartupListings)
	} else {
		tools, toolListMeta, err = listMCPHTTPTools(client, options)
	}
	// Capabilities are captured during the initialization that the tools call
	// triggers, so read them after the attempt even when discovery failed.
	if client != nil {
		result.ServerCapabilities = client.serverCapabilitiesRaw()
		result.NegotiatedModern = client.effectiveProtocolVersion() == modernMCPProtocol
	}
	if err != nil {
		return result, err
	}
	if client != nil && IsCodexAppsMCPServerName(serverName) && strings.TrimSpace(discoveryModel) != "" {
		client.toolCatalog().setDiscoveryModel(discoveryModel)
	}
	result.Tools = tools
	// Only a successful listing carries catalog metadata (Rust #54686).
	result.ToolListMeta = toolListMeta
	if !includeInventory {
		return result, nil
	}
	if resources, err := listMCPHTTPResources(client, options); err == nil {
		result.Resources = resources
	}
	if !skipResourceTemplates {
		if templates, err := listMCPHTTPResourceTemplates(client, options); err == nil {
			result.ResourceTemplates = templates
		}
	}
	return result, nil
}

func listMCPHTTPTools(client *httpClient, options *httpClientCallOptions) ([]MCPToolInfo, json.RawMessage, error) {
	return listMCPHTTPToolsWithContext(context.Background(), client, options)
}

func listMCPHTTPToolsWithContext(ctx context.Context, client *httpClient, options *httpClientCallOptions) ([]MCPToolInfo, json.RawMessage, error) {
	discoveryModel := ""
	if options != nil {
		discoveryModel = options.DiscoveryModel
	}
	return collectMCPPaginatedWithLimitAndMeta(ctx, "tools/list", mcpPaginationTimeout(client.config), mcpCatalogItemLimit(client.config), func(ctx context.Context, cursor *string) ([]MCPToolInfo, json.RawMessage, *string, error) {
		var response struct {
			Tools      []MCPToolInfo   `json:"tools"`
			NextCursor *string         `json:"nextCursor,omitempty"`
			Meta       json.RawMessage `json:"_meta,omitempty"`
		}
		if err := client.CallWithOptionsContext(ctx, options, "tools/list", mcpListParamsForCursorWithConfigAndModel(client.config, cursor, discoveryModel), &response); err != nil {
			if mcpUnadvertisedListingNotFound(err, cursor, client.serverCapabilitiesRaw(), "tools") {
				return nil, nil, nil, nil
			}
			return nil, nil, nil, err
		}
		// Rust #61398: Codex Apps pages may carry connector names and
		// descriptions in the shared `openai/apps` page metadata. Restore them
		// onto each tool before conversion so model-visible namespaces and
		// descriptions stay correct across pages.
		if options != nil && IsCodexAppsMCPServerName(options.ServerName) {
			restoreCodexAppsSharedConnectorMetadata(response.Tools, response.Meta)
		}
		if client != nil && client.effectiveProtocolVersion() >= modernMCPProtocol {
			valid := make([]MCPToolInfo, 0, len(response.Tools))
			for _, tool := range response.Tools {
				if err := mcpValidateParamHeaderAnnotations(tool.InputSchema); err != nil {
					continue
				}
				valid = append(valid, tool)
			}
			client.toolCatalog().cacheListedTools(valid)
			response.Tools = valid
		}
		return response.Tools, response.Meta, response.NextCursor, nil
	})
}

// restoreCodexAppsSharedConnectorMetadata copies nonempty connector metadata
// from a Codex Apps page's shared `openai/apps` entry onto the matching tool by
// `connector_id` (Rust #61398). Regular MCP servers never take this path.
func restoreCodexAppsSharedConnectorMetadata(tools []MCPToolInfo, pageMeta json.RawMessage) {
	if len(tools) == 0 || len(pageMeta) == 0 {
		return
	}
	var envelope struct {
		Apps []map[string]any `json:"openai/apps"`
	}
	if err := json.Unmarshal(pageMeta, &envelope); err != nil {
		return
	}
	shared := make(map[string]map[string]any, len(envelope.Apps))
	for _, app := range envelope.Apps {
		if connectorID := connectorMetaString(app, "connectorId"); connectorID != "" {
			shared[connectorID] = app
		}
	}
	if len(shared) == 0 {
		return
	}
	for i := range tools {
		meta, ok := tools[i].Meta.(map[string]any)
		if !ok {
			continue
		}
		connectorID := strings.TrimSpace(connectorMetaString(meta, "connector_id", "connectorId"))
		app, ok := shared[connectorID]
		if !ok {
			continue
		}
		for sharedKey, toolKey := range map[string]string{
			"connectorName":        "connector_name",
			"connectorDescription": "connector_description",
		} {
			if value, ok := app[sharedKey].(string); ok && strings.TrimSpace(value) != "" {
				meta[toolKey] = value
			}
		}
	}
}

func listMCPHTTPResources(client *httpClient, options *httpClientCallOptions) ([]MCPResource, error) {
	return collectMCPPaginatedWithLimit(context.Background(), "resources/list", mcpPaginationTimeout(client.config), mcpCatalogItemLimit(client.config), func(ctx context.Context, cursor *string) ([]MCPResource, *string, error) {
		var response struct {
			Resources  []MCPResource `json:"resources"`
			NextCursor *string       `json:"nextCursor,omitempty"`
		}
		if err := client.CallWithOptionsContext(ctx, options, "resources/list", mcpListParamsForCursor(cursor), &response); err != nil {
			if mcpUnadvertisedListingNotFound(err, cursor, client.serverCapabilitiesRaw(), "resources") {
				return nil, nil, nil
			}
			return nil, nil, err
		}
		return response.Resources, response.NextCursor, nil
	})
}

func listMCPHTTPResourceTemplates(client *httpClient, options *httpClientCallOptions) ([]MCPResourceTemplate, error) {
	return collectMCPPaginatedWithLimit(context.Background(), "resources/templates/list", mcpPaginationTimeout(client.config), mcpCatalogItemLimit(client.config), func(ctx context.Context, cursor *string) ([]MCPResourceTemplate, *string, error) {
		var response struct {
			ResourceTemplates []MCPResourceTemplate `json:"resourceTemplates"`
			NextCursor        *string               `json:"nextCursor,omitempty"`
		}
		if err := client.CallWithOptionsContext(ctx, options, "resources/templates/list", mcpListParamsForCursor(cursor), &response); err != nil {
			if mcpUnadvertisedListingNotFound(err, cursor, client.serverCapabilitiesRaw(), "resources") {
				return nil, nil, nil
			}
			return nil, nil, err
		}
		return response.ResourceTemplates, response.NextCursor, nil
	})
}

func callMCPHTTPTool(config *ServerConfig, serverName string, threadID string, elicitation MCPElicitationHandler, progress MCPProgressHandler, tool string, arguments any, meta any) (*MCPToolCallResponse, error) {
	client := newMCPHTTPClient(config)
	return callMCPHTTPToolWithClient(context.Background(), client, serverName, threadID, "", "", nil, elicitation, progress, tool, arguments, meta, nil)
}

func callMCPHTTPToolWithClient(ctx context.Context, client *httpClient, serverName string, threadID string, turnID string, itemID string, roots []MCPRoot, elicitation MCPElicitationHandler, progress MCPProgressHandler, tool string, arguments any, meta any, metaForSession func(json.RawMessage) (any, error)) (*MCPToolCallResponse, error) {
	return callMCPHTTPToolWithClientAndTaskAccepted(ctx, client, serverName, threadID, turnID, itemID, roots, elicitation, progress, tool, arguments, meta, metaForSession, nil)
}

func callMCPHTTPToolWithClientAndTaskAccepted(ctx context.Context, client *httpClient, serverName string, threadID string, turnID string, itemID string, roots []MCPRoot, elicitation MCPElicitationHandler, progress MCPProgressHandler, tool string, arguments any, meta any, metaForSession func(json.RawMessage) (any, error), onTaskAccepted func()) (*MCPToolCallResponse, error) {
	params := mcpToolCallParams(client.config, tool, arguments, meta)
	var response MCPToolCallResponse
	if err := client.CallWithOptionsContext(ctx, &httpClientCallOptions{
		ServerName:     serverName,
		ThreadID:       threadID,
		TurnID:         turnID,
		ItemID:         itemID,
		Roots:          roots,
		Elicitation:    elicitation,
		Progress:       progress,
		MetaForSession: metaForSession,
		OnTaskAccepted: onTaskAccepted,
	}, "tools/call", params, &response); err != nil {
		return nil, withMCPRequestErrorCode(err)
	}
	return &response, nil
}

func readMCPHTTPResource(config *ServerConfig, serverName string, elicitation MCPElicitationHandler, progress MCPProgressHandler, params *MCPResourceReadParams) (*MCPResourceReadResponse, error) {
	client := newMCPHTTPClient(config)
	return readMCPHTTPResourceWithClient(nil, client, serverName, nil, elicitation, progress, params)
}

// readMCPHTTPResourceWithClient performs the resources/read call. ctx carries
// the caller's request context so the outbound request keeps its W3C trace
// context even when no tracing layer is installed (Rust #60506).
func readMCPHTTPResourceWithClient(ctx context.Context, client *httpClient, serverName string, roots []MCPRoot, elicitation MCPElicitationHandler, progress MCPProgressHandler, params *MCPResourceReadParams) (*MCPResourceReadResponse, error) {
	if params == nil || strings.TrimSpace(params.URI) == "" {
		return nil, invalidMCPRequest("server and uri are required")
	}
	if ctx == nil {
		ctx = params.Context
	}
	if ctx == nil {
		ctx = context.Background()
	}
	threadID := ""
	if params != nil && params.ThreadID != nil {
		threadID = strings.TrimSpace(*params.ThreadID)
	}
	var response MCPResourceReadResponse
	if err := client.CallWithOptionsContext(ctx, &httpClientCallOptions{
		ServerName:  serverName,
		ThreadID:    threadID,
		Roots:       roots,
		Elicitation: elicitation,
		Progress:    progress,
	}, "resources/read", mcpResourceReadRequestParams(params), &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func newMCPHTTPClient(config *ServerConfig) *httpClient {
	return newMCPHTTPClientWithOpenAIForm(config, false)
}

func newMCPHTTPClientWithOpenAIForm(config *ServerConfig, openAIForm bool) *httpClient {
	return newMCPHTTPClientWithShared(config, openAIForm, nil)
}

func newMCPHTTPClientWithShared(config *ServerConfig, openAIForm bool, shared HTTPDoer) *httpClient {
	return newMCPHTTPClientWithFeatures(config, openAIForm, false, shared)
}

func newMCPHTTPClientWithFeatures(config *ServerConfig, openAIForm bool, userVerification bool, shared HTTPDoer) *httpClient {
	features := mcpClientFeatures{OpenAIForm: openAIForm, UserVerification: userVerification}
	if config != nil && config.EMAAuthExtension {
		features.EMAAuth = true
	}
	return newMCPHTTPClientWithCapabilities(config, features, shared)
}

// newMCPHTTPClientWithCapabilities builds a client that advertises exactly the
// capabilities projected for its server.
func newMCPHTTPClientWithCapabilities(config *ServerConfig, features mcpClientFeatures, shared HTTPDoer) *httpClient {
	client := mcpHTTPClientFromShared(shared, mcpClientTimeout(config))
	if config != nil {
		if socketPath, isDesktop := prepareDesktopMCPConfig(config); isDesktop {
			// Rust #63497: the Desktop socket supplies the peer, so the wire URL
			// is local, proxies do not apply, and redirects stay unfollowed.
			client.Transport = newDesktopSocketTransport(socketPath)
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		} else if policy := mcpRedirectPolicy(config.URL); policy != nil {
			client.CheckRedirect = policy
		}
	}
	if helper, hasHelper := mcpHTTPHeadersHelperFromConfig(config); hasHelper {
		cwd, _ := os.Getwd()
		helperTransport, helperErr := newMCPHTTPHeadersHelperTransport(client.Transport, config.URL, helper, cwd)
		if helperErr == nil {
			client.Transport = helperTransport
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		}
	}
	if config != nil && (config.DisableRedirects || config.RequestAuthSession != nil) {
		// Rust #63532: a provider-backed connection must not follow a redirect
		// away from the origin its per-request credentials were issued for.
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	if config != nil && config.RequestAuthSession != nil {
		// Fresh headers on every request, including the session delete, while the
		// transport keeps the connection across credential refreshes.
		client.Transport = &mcpRequestAuthTransport{base: client.Transport, session: config.RequestAuthSession}
	}
	protocolMode := MCPProtocolLegacy
	if config != nil {
		protocolMode = config.ProtocolMode
		if config.EMAAuthExtension {
			protocolMode = MCPProtocol20260728
		}
	}
	return &httpClient{
		config:           config,
		client:           mcpHTTPClientWithDefaultHeaders(client, config),
		connectionClosed: make(chan struct{}),
		openAIForm:       features.OpenAIForm,
		userVerification: features.UserVerification,
		emaAuth:          features.EMAAuth,
		networkPolicy:    features.NetworkPolicy,
		protocolMode:     protocolMode,
		retrySleep:       time.Sleep,
	}
}

// clientFeatures describes the capabilities this connection advertised.
func (c *httpClient) clientFeatures() mcpClientFeatures {
	if c == nil {
		return mcpClientFeatures{}
	}
	return mcpClientFeatures{
		OpenAIForm:       c.openAIForm,
		UserVerification: c.userVerification,
		EMAAuth:          c.emaAuth,
		NetworkPolicy:    c.networkPolicy,
	}
}

// mcpRedirectPolicy returns an http.Client CheckRedirect that follows only
// same-origin redirects (every hop stays on the configured server's origin) and
// requires HTTPS for redirects on non-loopback hostnames (Rust #39046). A nil
// policy (unparseable or empty configured URL) leaves the default behavior.
func mcpRedirectPolicy(configuredURL string) func(*http.Request, []*http.Request) error {
	origin, err := url.Parse(strings.TrimSpace(configuredURL))
	if err != nil || origin.Scheme == "" || origin.Host == "" {
		return nil
	}
	return func(request *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("mcp: stopped after 10 redirects")
		}
		if !sameMCPRedirectOrigin(request.URL, origin) {
			return fmt.Errorf("mcp: redirect to a different origin rejected: %s", request.URL)
		}
		if !loopbackMCPHost(request.URL.Hostname()) && !strings.EqualFold(request.URL.Scheme, "https") {
			return fmt.Errorf("mcp: insecure redirect rejected: %s", request.URL)
		}
		return nil
	}
}

func sameMCPRedirectOrigin(target *url.URL, origin *url.URL) bool {
	return strings.EqualFold(target.Scheme, origin.Scheme) &&
		strings.EqualFold(target.Hostname(), origin.Hostname()) &&
		effectiveMCPPort(target) == effectiveMCPPort(origin)
}

func effectiveMCPPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func loopbackMCPHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "localhost" || host == "localhost." {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type httpDoerRoundTripper struct {
	doer HTTPDoer
}

func (t httpDoerRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return t.doer.Do(request)
}

func mcpHTTPClientFromShared(shared HTTPDoer, timeout time.Duration) *http.Client {
	if client, ok := shared.(*http.Client); ok && client != nil {
		cloned := *client
		cloned.Timeout = timeout
		return &cloned
	}
	if shared != nil {
		return &http.Client{Timeout: timeout, Transport: httpDoerRoundTripper{doer: shared}}
	}
	return &http.Client{Timeout: timeout}
}

// oauthHTTPClient reuses the final MCP runtime client's routing, proxy, TLS,
// cookie, and redirect behavior while keeping OAuth request timeouts isolated
// from the active streamable HTTP session. Configured server headers are
// defaults: OAuth-specific request headers win when both provide the same key.
func (c *httpClient) oauthHTTPClient(timeout time.Duration) *http.Client {
	if c == nil || c.client == nil {
		client := *http.DefaultClient
		if timeout > 0 {
			client.Timeout = timeout
		}
		return &client
	}
	client := *c.client
	if timeout > 0 {
		client.Timeout = timeout
	}
	var httpHeaders map[string]string
	var envHTTPHeaders map[string]string
	if c.config != nil {
		httpHeaders = cloneStringMap(c.config.HTTPHeaders)
		envHTTPHeaders = cloneStringMap(c.config.EnvHTTPHeaders)
	}
	base := c.client.Transport
	if headerTransport, ok := base.(*mcpHeaderTransport); ok {
		base = headerTransport.base
	}
	client.Transport = &mcpOAuthHeaderTransport{
		base:           base,
		httpHeaders:    httpHeaders,
		envHTTPHeaders: envHTTPHeaders,
	}
	return &client
}

func mcpClientTimeout(config *ServerConfig) time.Duration {
	if config != nil && config.ToolTimeout > 0 {
		return config.ToolTimeout
	}
	return defaultMCPToolTimeout
}

func (c *httpClient) Close() error {
	if c == nil {
		return nil
	}
	c.closeRequested.Store(true)
	c.closeOnce.Do(func() {
		if c.connectionClosed != nil {
			close(c.connectionClosed)
		}
	})
	c.mu.Lock()
	sessionID := strings.TrimSpace(c.sessionID)
	c.sessionID = ""
	c.initialized = false
	c.startupComplete.Store(false)
	c.closed = true
	c.mu.Unlock()
	var err error
	if sessionID != "" {
		err = c.deleteSession(sessionID)
	}
	// A handshake canceled at its caller deadline leaves its DELETE running in
	// the background. Teardown still waits for that bounded work, without
	// issuing a second DELETE for the same session.
	c.waitForSessionDeletions()
	return err
}

// connectionCloseWaiter returns a channel closed when shutdown starts. It is
// used by accepted-task sleep and input waits to wake immediately.
func (c *httpClient) connectionCloseWaiter() <-chan struct{} {
	if c == nil {
		return nil
	}
	return c.connectionClosed
}

func (c *httpClient) isClosed() bool {
	if c == nil {
		return true
	}
	if c.closeRequested.Load() {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// isInitialized reports whether the MCP handshake completed for this
// connection (Rust #40636 startup_complete). A ready connection can be reused
// across a startup-timeout config change; a pending startup cannot.
func (c *httpClient) isInitialized() bool {
	return c != nil && c.startupComplete.Load()
}

func (c *httpClient) deleteSession(sessionID string) error {
	return c.coordinateSessionDeletion(context.Background(), sessionID)
}

func (c *httpClient) coordinateSessionDeletion(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if c == nil || sessionID == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.cleanupMu.Lock()
	if c.sessionDeletions == nil {
		c.sessionDeletions = map[string]*mcpSessionDeletion{}
	}
	deletion := c.sessionDeletions[sessionID]
	if deletion == nil {
		deletion = &mcpSessionDeletion{
			sessionID: sessionID,
			ctx:       ctx,
			done:      make(chan struct{}),
		}
		c.sessionDeletions[sessionID] = deletion
		go c.runSessionDeletion(deletion)
	}
	c.cleanupMu.Unlock()
	select {
	case <-deletion.done:
		return deletion.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *httpClient) runSessionDeletion(deletion *mcpSessionDeletion) {
	// Keep trace values from the initiating call while detaching cancellation,
	// so a caller deadline returns immediately without abandoning cleanup.
	ctx := context.WithoutCancel(deletion.ctx)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	deletion.err = c.deleteSessionHTTP(ctx, deletion.sessionID)
	close(deletion.done)
}

func (c *httpClient) waitForSessionDeletions() {
	if c == nil {
		return
	}
	c.cleanupMu.Lock()
	pending := make([]<-chan struct{}, 0, len(c.sessionDeletions))
	for _, deletion := range c.sessionDeletions {
		select {
		case <-deletion.done:
		default:
			pending = append(pending, deletion.done)
		}
	}
	c.cleanupMu.Unlock()
	for _, done := range pending {
		<-done
	}
}

func (c *httpClient) trackHandshakeSession(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if c == nil || sessionID == "" {
		return
	}
	c.cleanupMu.Lock()
	if c.pendingHandshakeSession == nil {
		c.pendingHandshakeSession = map[string]struct{}{}
	}
	c.pendingHandshakeSession[sessionID] = struct{}{}
	c.cleanupMu.Unlock()
}

func (c *httpClient) completeHandshakeSession(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if c == nil || sessionID == "" {
		return
	}
	c.cleanupMu.Lock()
	delete(c.pendingHandshakeSession, sessionID)
	// A server may reuse an ID after an earlier recovery. Once this connection
	// owns the session, teardown must be able to issue a fresh DELETE for it.
	delete(c.sessionDeletions, sessionID)
	c.cleanupMu.Unlock()
}

func (c *httpClient) cleanupAbandonedHandshakeSession(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if c == nil || sessionID == "" {
		return nil
	}
	c.cleanupMu.Lock()
	delete(c.pendingHandshakeSession, sessionID)
	c.cleanupMu.Unlock()
	return c.coordinateSessionDeletion(ctx, sessionID)
}

func (c *httpClient) deleteSessionHTTP(ctx context.Context, sessionID string) error {
	if c == nil || c.config == nil {
		return nil
	}
	endpoint := strings.TrimSpace(c.config.URL)
	if endpoint == "" {
		return nil
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	c.applyConfiguredHTTPHeaders(request)
	request.Header.Set("Accept", "application/json")
	request.Header.Set(mcpHTTPProtocolVersionHeader, c.effectiveProtocolVersion())
	request.Header.Set(mcpHTTPSessionIDHeader, strings.TrimSpace(sessionID))
	token, oauthToken := c.authorizationBearerToken(false)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if c.config.ApplyHTTPRequest != nil && strings.TrimSpace(c.config.BearerTokenEnvVar) == "" {
		if err := c.config.ApplyHTTPRequest(request, nil); err != nil {
			return err
		}
	}
	model.InjectTraceHeadersFromContext(ctx, request.Header)
	response, err := c.client.Do(request)
	if err != nil {
		return err
	}
	if response.StatusCode == http.StatusUnauthorized && oauthToken && strings.TrimSpace(token) != "" {
		retryToken, retryOAuthToken := c.authorizationBearerToken(true)
		if retryOAuthToken && strings.TrimSpace(retryToken) != "" {
			_ = response.Body.Close()
			request, err = http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
			if err != nil {
				return err
			}
			c.applyConfiguredHTTPHeaders(request)
			request.Header.Set("Accept", "application/json")
			request.Header.Set(mcpHTTPProtocolVersionHeader, c.effectiveProtocolVersion())
			request.Header.Set(mcpHTTPSessionIDHeader, strings.TrimSpace(sessionID))
			request.Header.Set("Authorization", "Bearer "+retryToken)
			if c.config.ApplyHTTPRequest != nil && strings.TrimSpace(c.config.BearerTokenEnvVar) == "" {
				if err := c.config.ApplyHTTPRequest(request, nil); err != nil {
					return err
				}
			}
			model.InjectTraceHeadersFromContext(ctx, request.Header)
			response, err = c.client.Do(request)
			if err != nil {
				return err
			}
		}
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusGone || response.StatusCode == http.StatusMethodNotAllowed {
		return nil
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		detail := strings.TrimSpace(string(body))
		if detail != "" {
			return fmt.Errorf("MCP HTTP session delete failed: %s: %s", response.Status, detail)
		}
		return fmt.Errorf("MCP HTTP session delete failed: %s", response.Status)
	}
	return nil
}

func (c *httpClient) Call(method string, params any, out any) error {
	return c.CallWithOptions(nil, method, params, out)
}

func (c *httpClient) CallWithOptions(options *httpClientCallOptions, method string, params any, out any) error {
	return c.CallWithOptionsContext(context.Background(), options, method, params, out)
}

func (c *httpClient) CallWithOptionsContext(ctx context.Context, options *httpClientCallOptions, method string, params any, out any) error {
	if c == nil {
		return errors.New("HTTP MCP client is nil")
	}
	if c.closeRequested.Load() {
		return errHTTPMCPClientShutDown
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	if c.closeRequested.Load() || c.closed {
		c.mu.Unlock()
		return errHTTPMCPClientShutDown
	}
	c.applyCallOptions(options)
	if !c.initialized {
		if err := c.reinitialize(ctx); err != nil {
			c.mu.Unlock()
			return err
		}
	}
	if c.closeRequested.Load() {
		c.mu.Unlock()
		return errHTTPMCPClientShutDown
	}
	taskNegotiated := shouldDetachHTTPTaskCall(method, c.protocolMode) &&
		mcpServerSupportsTasks(c.serverCapabilitiesRaw())
	if taskNegotiated {
		// The initial tools/call stays under c.mu so Close cannot race a
		// half-started request. Task follow-up polling runs after this lock is
		// released because taskRPC reacquires it to read the accepted session.
		callOptions := cloneHTTPClientCallOptions(options)
		seed, err := c.startHTTPTaskCallLocked(ctx, options, method, params)
		c.mu.Unlock()
		if err != nil {
			return err
		}
		if seed.isTask {
			if callOptions != nil && callOptions.OnTaskAccepted != nil {
				callOptions.OnTaskAccepted()
			}
			return c.finishHTTPTaskCall(ctx, callOptions, seed, out)
		}
		if seed.final == nil {
			return errors.New("unexpected MCP tool result")
		}
		if out == nil {
			return nil
		}
		return decodeMCPToolCallResultBytes(seed.final, out)
	}
	edits := c.newRequestEditsCache(method)
	submittedProof, err := c.callWithTransientRetries(ctx, options, method, params, out, edits)
	if err == nil || !isMCPHTTPSessionInvalidError(err) || strings.TrimSpace(c.sessionID) == "" {
		c.mu.Unlock()
		return err
	}
	if submittedProof {
		c.mu.Unlock()
		return errMCPToolContinuationNotRestarted
	}
	if resetErr := c.reinitialize(ctx); resetErr != nil {
		c.mu.Unlock()
		return resetErr
	}
	if c.closeRequested.Load() {
		c.mu.Unlock()
		return errHTTPMCPClientShutDown
	}
	_, err = c.callWithTransientRetries(ctx, options, method, params, out, edits)
	c.mu.Unlock()
	return err
}

func cloneHTTPClientCallOptions(options *httpClientCallOptions) *httpClientCallOptions {
	if options == nil {
		return nil
	}
	clone := *options
	clone.Roots = cloneMCPRoots(options.Roots)
	return &clone
}

type mcpHTTPTaskSeed struct {
	task        mcpTask
	isTask      bool
	meta        any
	features    mcpClientFeatures
	final       json.RawMessage
	sessionID   string
	serverName  string
	threadID    string
	turnID      string
	itemID      string
	roots       []MCPRoot
	elicitation MCPElicitationHandler
	progress    MCPProgressHandler
}

// startHTTPTaskCallLocked performs the initial tools/call on a negotiated
// tasks connection and returns the decoded task seed. The caller holds c.mu.
func (c *httpClient) startHTTPTaskCallLocked(ctx context.Context, options *httpClientCallOptions, method string, params any) (*mcpHTTPTaskSeed, error) {
	features := mcpClientFeaturesWithTasks(c.clientFeatures(), true)
	var taskMeta any
	if options != nil && options.MetaForSession != nil {
		resolved, err := options.MetaForSession(c.serverCapabilitiesRaw())
		if err != nil {
			return nil, err
		}
		taskMeta = cloneJSONValue(resolved)
		params = mcpParamsWithReplacedMeta(params, resolved)
	} else {
		taskMeta = requestParamsMeta(params)
	}
	baseParams := params
	requestParams := params
	continuation := &mcpContinuationState{}
	edits := c.newRequestEditsCache(method)
	for round := 0; ; round++ {
		attemptParams := mcpParamsWithTasksClientCapabilities(requestParams, c.clientFeatures())
		attemptParams = mcpParamsWithProtocolMetadataForFeatures(attemptParams, c.protocolMode, features)
		// Protocol metadata rebuilds clientCapabilities from features; preserve
		// the negotiated task extension on the exact request that is sent.
		attemptParams = mcpParamsWithTasksClientCapabilities(attemptParams, c.clientFeatures())
		attemptParams = mcpParamsWithProtocolMetadataForFeatures(attemptParams, c.protocolMode, mcpClientFeaturesWithTasks(c.clientFeatures(), true))
		var raw json.RawMessage
		_, err := c.callWithTransientRetriesFeatures(ctx, options, method, attemptParams, &raw, edits, features)
		if err != nil {
			return nil, err
		}
		if c.protocolMode == MCPProtocol20260728 {
			requestCtx := contextWithMCPClientContextAndRoots(ctx, c.threadID, c.turnID, c.itemID, c.roots)
			nextParams, inputRequired, err := nextMCP2026RequestParams(requestCtx, c.serverName, c.elicitation, features, continuation, baseParams, &raw)
			if err != nil {
				return nil, err
			}
			if inputRequired {
				if round >= maxMCPInputRequiredRounds {
					return nil, fmt.Errorf("MCP %s exceeded %d input-required rounds", method, maxMCPInputRequiredRounds)
				}
				requestParams = nextParams
				continue
			}
		}
		seed := &mcpHTTPTaskSeed{meta: taskMeta, features: features, sessionID: c.sessionID}
		seed.serverName, seed.threadID, seed.turnID, seed.itemID = c.serverName, c.threadID, c.turnID, c.itemID
		seed.roots, seed.elicitation, seed.progress = cloneMCPRoots(c.roots), c.elicitation, c.progress
		if task, taskErr := decodeMCPCreateTaskResult(raw); taskErr == nil {
			seed.task = task
			seed.isTask = true
			return seed, nil
		}
		// Rust tool_task::call accepts both CreateTaskResult and an ordinary
		// final CallToolResult on a task-capable connection.
		if fields, ok := decodeMCPJSONObject(raw); ok {
			if rt, ok := fields["resultType"].(string); ok && rt != "complete" {
				return nil, errors.New("unexpected MCP tool result")
			}
		}
		if _, err := completeMCPToolResult(raw); err != nil {
			return nil, err
		}
		seed.final = append(json.RawMessage(nil), raw...)
		return seed, nil
	}
}

func (c *httpClient) finishHTTPTaskCall(ctx context.Context, options *httpClientCallOptions, seed *mcpHTTPTaskSeed, out any) error {
	if seed == nil {
		return errors.New("unexpected MCP task response")
	}
	driver := newMCPTaskDriver(ctx, seed.progress, seed.task)
	driver.client = c
	driver.requestTimeout = mcpClientTimeout(c.config)
	driver.serverName = seed.serverName
	driver.threadID = seed.threadID
	driver.turnID = seed.turnID
	driver.itemID = seed.itemID
	driver.roots = cloneMCPRoots(seed.roots)
	driver.elicitation = seed.elicitation
	driver.progress = seed.progress
	driver.features = seed.features
	driver.meta = seed.meta
	driver.progressState.handler = seed.progress
	completed, err := driver.finish()
	if err != nil {
		return err
	}
	if out == nil || completed == nil {
		return nil
	}
	data, marshalErr := json.Marshal(completed)
	if marshalErr != nil {
		return marshalErr
	}
	return json.Unmarshal(data, out)
}

// callRawWithSessionRecoveryFeatures invokes a task call raw and returns the
// JSON-RPC result (not the response envelope), preserving session recovery
// rules from the normal call path.
func (c *httpClient) callRawWithSessionRecoveryFeatures(ctx context.Context, options *httpClientCallOptions, method string, params any, features mcpClientFeatures) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.initialized {
		if err := c.reinitialize(ctx); err != nil {
			return nil, err
		}
	}
	c.applyCallOptions(options)
	return c.callRawLocked(ctx, options, method, params, features)
}

func (c *httpClient) callRawLocked(ctx context.Context, options *httpClientCallOptions, method string, params any, features mcpClientFeatures) (json.RawMessage, error) {
	var raw json.RawMessage
	edits := c.newRequestEditsCache(method)
	submittedProof, err := c.callWithTransientRetriesFeatures(ctx, options, method, params, &raw, edits, features)
	if err == nil || !isMCPHTTPSessionInvalidError(err) || strings.TrimSpace(c.sessionID) == "" {
		return raw, err
	}
	if submittedProof {
		return nil, errMCPToolContinuationNotRestarted
	}
	if resetErr := c.reinitialize(ctx); resetErr != nil {
		return nil, resetErr
	}
	if c.closeRequested.Load() {
		return nil, errHTTPMCPClientShutDown
	}
	_, err = c.callWithTransientRetriesFeatures(ctx, options, method, params, &raw, edits, features)
	return raw, err
}

func shouldDetachHTTPTaskCall(method string, mode MCPProtocolMode) bool {
	return mode == MCPProtocol20260728 && method == "tools/call"
}

func (c *httpClient) protocolModeSnapshot() MCPProtocolMode {
	if c == nil {
		return MCPProtocolLegacy
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.protocolMode
}

// CallStream performs a long-lived streamable HTTP request (Rust
// CancellableEventStreamRequest): every server notification envelope from the
// SSE stream is delivered to onNotification, and the call returns when the
// matching-id response arrives, the stream ends, or ctx is cancelled. The
// caller must consume notifications promptly or drop the stream.
func (c *httpClient) CallStream(ctx context.Context, options *httpClientCallOptions, method string, params any, onNotification func(envelope *stdioRPCEnvelope) error) error {
	if c == nil {
		return errors.New("HTTP MCP client is nil")
	}
	if c.closeRequested.Load() {
		return errHTTPMCPClientShutDown
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closeRequested.Load() || c.closed {
		return errHTTPMCPClientShutDown
	}
	c.applyCallOptions(options)
	if !c.initialized {
		if err := c.reinitialize(ctx); err != nil {
			return err
		}
	}
	if c.closeRequested.Load() {
		return errHTTPMCPClientShutDown
	}
	response, requestID, err := c.doRPC(ctx, method, params, c.sessionID, true)
	if err != nil {
		return err
	}
	rpc, readErr := c.readRPCResponseWithStreamHandler(ctx, response, requestID, c.sessionID, onNotification)
	_ = response.Body.Close()
	if readErr != nil {
		return readErr
	}
	if rpc != nil && rpc.Error != nil {
		return newMCPRemoteError(method, rpc.Error)
	}
	return nil
}

func (c *httpClient) readRPCResponseWithStreamHandler(ctx context.Context, response *http.Response, id int64, sessionID string, onNotification func(envelope *stdioRPCEnvelope) error) (*httpRPCResponse, error) {
	contentType := ""
	if response != nil {
		contentType = response.Header.Get("Content-Type")
	}
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return readMCPHTTPSSEWithLimit(response.Body, id, 0, c.trackingToolListNotifications(onNotification))
	}
	return c.readRPCResponse(ctx, response, id, sessionID)
}

func (c *httpClient) applyCallOptions(options *httpClientCallOptions) {
	c.serverName = ""
	c.threadID = ""
	c.turnID = ""
	c.itemID = ""
	c.roots = nil
	c.elicitation = nil
	c.progress = nil
	if options == nil {
		return
	}
	c.serverName = strings.TrimSpace(options.ServerName)
	c.threadID = strings.TrimSpace(options.ThreadID)
	c.turnID = strings.TrimSpace(options.TurnID)
	c.itemID = strings.TrimSpace(options.ItemID)
	c.roots = cloneMCPRoots(options.Roots)
	c.elicitation = options.Elicitation
	c.progress = options.Progress
}

// discoveryTags returns the session-level protocol discovery tags captured for
// this server before overrides (Rust #68038).
func (c *httpClient) discoveryTags() *ProtocolDiscoveryTags {
	if c == nil || c.config == nil {
		return nil
	}
	return c.config.DiscoveryTags
}

func (c *httpClient) initialize(ctx context.Context) (string, error) {
	started := time.Now()
	c.capabilitiesMu.Lock()
	c.serverCapabilities = nil
	c.capabilitiesMu.Unlock()
	response, requestID, err := c.doRPC(ctx, "initialize", mcpClientInitializeParamsForFeatures(c.clientFeatures()), "", true)
	if err != nil {
		recordProtocolDiscoveryMetrics(mcpProtocolDiscoveryModeLabel(c.protocolMode), "failure", time.Since(started), c.discoveryTags())
		return "", err
	}
	defer response.Body.Close()
	sessionID := strings.TrimSpace(response.Header.Get(mcpHTTPSessionIDHeader))
	c.trackHandshakeSession(sessionID)
	rpc, err := c.readRPCResponse(ctx, response, requestID, sessionID)
	if err != nil {
		recordProtocolDiscoveryMetrics(mcpProtocolDiscoveryModeLabel(c.protocolMode), "failure", time.Since(started), c.discoveryTags())
		return sessionID, err
	}
	if rpc.Error != nil {
		recordProtocolDiscoveryMetrics(mcpProtocolDiscoveryModeLabel(c.protocolMode), "failure", time.Since(started), c.discoveryTags())
		return sessionID, newMCPRemoteError("initialize", rpc.Error)
	}
	var initialized struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if rpc.Result != nil && json.Unmarshal(*rpc.Result, &initialized) == nil {
		c.negotiatedProtocolVersion = strings.TrimSpace(initialized.ProtocolVersion)
	}
	outcome := "legacy"
	if c.negotiatedProtocolVersion == modernMCPProtocol {
		outcome = "modern"
	}
	recordProtocolDiscoveryMetrics(mcpProtocolDiscoveryModeLabel(c.protocolMode), outcome, time.Since(started), c.discoveryTags())
	c.supportsSandboxStateMetaCapability = checkSandboxStateMetaCapability(rpc.Result)
	c.capabilitiesMu.Lock()
	c.serverCapabilities = mcpServerCapabilitiesFromInitializeResult(rpc.Result)
	c.capabilitiesMu.Unlock()
	return sessionID, nil
}

func (c *httpClient) discover(ctx context.Context) (string, error) {
	started := time.Now()
	c.capabilitiesMu.Lock()
	c.serverCapabilities = nil
	c.capabilitiesMu.Unlock()
	response, requestID, err := c.doRPC(ctx, "server/discover", map[string]any{}, "", true)
	if err != nil {
		recordProtocolDiscoveryMetrics("auto", "failure", time.Since(started), c.discoveryTags())
		return "", err
	}
	defer response.Body.Close()
	sessionID := strings.TrimSpace(response.Header.Get(mcpHTTPSessionIDHeader))
	c.trackHandshakeSession(sessionID)
	rpc, err := c.readRPCResponse(ctx, response, requestID, sessionID)
	if err != nil {
		recordProtocolDiscoveryMetrics("auto", "failure", time.Since(started), c.discoveryTags())
		return sessionID, err
	}
	if rpc.Error != nil {
		classified := classifyMCPDiscoveryRPCError(rpc.Error)
		var offer *mcpModernVersionOfferError
		if errors.As(classified, &offer) {
			c.modernVersionOffered.Store(true)
		}
		if c.modernVersionOffered.Load() && isMCPDiscoveryFallbackError(classified) {
			recordProtocolDiscoveryMetrics("auto", "failure", time.Since(started), c.discoveryTags())
			return sessionID, fmt.Errorf("server rejected discovery after offering a modern protocol: %s", rpc.Error.Message)
		}
		recordProtocolDiscoveryMetrics("auto", "failure", time.Since(started), c.discoveryTags())
		return sessionID, classified
	}
	if err := validateMCPModernDiscovery(rpc.Result); err != nil {
		recordProtocolDiscoveryMetrics("auto", "failure", time.Since(started), c.discoveryTags())
		return sessionID, err
	}
	recordProtocolDiscoveryMetrics("auto", "modern", time.Since(started), c.discoveryTags())
	c.supportsSandboxStateMetaCapability = checkSandboxStateMetaCapability(rpc.Result)
	c.capabilitiesMu.Lock()
	c.serverCapabilities = mcpServerCapabilitiesFromInitializeResult(rpc.Result)
	c.capabilitiesMu.Unlock()
	return sessionID, nil
}

// serverCapabilitiesRaw returns the advertised capabilities captured during
// initialization (Rust #44826), or nil when unavailable.
func (c *httpClient) serverCapabilitiesRaw() json.RawMessage {
	if c == nil {
		return nil
	}
	c.capabilitiesMu.Lock()
	defer c.capabilitiesMu.Unlock()
	return cloneMCPRawMessage(c.serverCapabilities)
}

func (c *httpClient) notifyInitialized(ctx context.Context, sessionID string) error {
	response, _, err := c.doRPC(ctx, "notifications/initialized", map[string]any{}, sessionID, false)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	return err
}

func (c *httpClient) reinitialize(ctx context.Context) error {
	if c.closeRequested.Load() {
		return errHTTPMCPClientShutDown
	}
	if err := c.validateRequestHookTransport(); err != nil {
		return err
	}
	c.initialized = false
	c.startupComplete.Store(false)
	c.sessionID = ""
	c.modernVersionOffered.Store(false)
	c.handshakeFinalAttempt.Store(false)
	defer func() {
		c.modernVersionOffered.Store(false)
		c.handshakeFinalAttempt.Store(false)
	}()
	c.beginHandshake(ctx)
	defer c.endHandshake()
	for attempt := 0; ; attempt++ {
		c.handshakeFinalAttempt.Store(attempt >= len(mcpStreamableHTTPRetryDelays))
		c.protocolMode = MCPProtocolLegacy
		c.negotiatedProtocolVersion = ""
		if c.config != nil {
			c.protocolMode = c.config.ProtocolMode
		}
		var sessionID string
		var err error
		if c.protocolMode == MCPProtocol20260728 {
			sessionID, err = c.discover(ctx)
			var offer *mcpModernVersionOfferError
			if errors.As(err, &offer) {
				// A modern offer is a negotiation response, not evidence for a
				// legacy downgrade. Probe once more with the offer remembered.
				if cleanupErr := c.cleanupAbandonedHandshakeSession(ctx, sessionID); cleanupErr != nil && ctx.Err() != nil {
					return ctx.Err()
				}
				sessionID, err = c.discover(ctx)
			}
			if err == nil {
				if c.closeRequested.Load() {
					_ = c.cleanupAbandonedHandshakeSession(ctx, sessionID)
					return errHTTPMCPClientShutDown
				}
				c.sessionID = sessionID
				c.completeHandshakeSession(sessionID)
				c.initialized = true
				c.startupComplete.Store(true)
				return nil
			}
			if isMCPDiscoveryFallbackError(err) {
				discoveryErr := err
				if cleanupErr := c.cleanupAbandonedHandshakeSession(ctx, sessionID); cleanupErr != nil && ctx.Err() != nil {
					return ctx.Err()
				}
				c.protocolMode = MCPProtocolLegacy
				sessionID, err = c.initialize(ctx)
				if err != nil {
					err = &mcpLegacyFallbackError{Discovery: discoveryErr, Fallback: err}
				}
			}
		} else {
			sessionID, err = c.initialize(ctx)
		}
		if err == nil {
			c.sessionID = sessionID
			err = c.notifyInitialized(ctx, sessionID)
			if err == nil {
				if c.closeRequested.Load() {
					c.sessionID = ""
					_ = c.cleanupAbandonedHandshakeSession(ctx, sessionID)
					return errHTTPMCPClientShutDown
				}
				c.completeHandshakeSession(sessionID)
				c.initialized = true
				c.startupComplete.Store(true)
				return nil
			}
		}
		if cleanupErr := c.cleanupAbandonedHandshakeSession(ctx, sessionID); cleanupErr != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		c.sessionID = ""
		if attempt >= len(mcpStreamableHTTPRetryDelays) || !isRetryableMCPStreamableHTTPError(err) {
			return err
		}
		if err := c.sleepBeforeRetryContext(ctx, mcpStreamableHTTPRetryDelays[attempt]); err != nil {
			return err
		}
	}
}

// beginHandshake records the remaining initialization deadline so handshake
// HTTP requests (initialize, notifications/initialized, server/discover) stay
// bounded even when the endpoint stalls (Rust e244a9d94e, #37168).
func (c *httpClient) beginHandshake(ctx context.Context) {
	c.initializeDeadlineOn = false
	if ctx != nil {
		if deadline, ok := ctx.Deadline(); ok {
			c.initializeDeadline = deadline
			c.initializeDeadlineOn = true
			return
		}
	}
	if c.config != nil && c.config.StartupTimeout > 0 {
		c.initializeDeadline = time.Now().Add(c.config.StartupTimeout)
		c.initializeDeadlineOn = true
		return
	}
	c.initializeDeadline = time.Now().Add(15 * time.Second)
	c.initializeDeadlineOn = true
}

func (c *httpClient) endHandshake() {
	c.initializeDeadlineOn = false
}

func (c *httpClient) handshakeRequestTimeout(method string) time.Duration {
	if c == nil || !c.initializeDeadlineOn {
		return 0
	}
	switch method {
	case "initialize", "notifications/initialized", "server/discover":
	default:
		return 0
	}
	remaining := time.Until(c.initializeDeadline)
	if remaining <= 0 {
		return time.Millisecond
	}
	return remaining
}

func (c *httpClient) callWithTransientRetries(ctx context.Context, options *httpClientCallOptions, method string, params any, out any, edits *mcpRequestEditsCache) (bool, error) {
	return c.callWithTransientRetriesFeatures(ctx, options, method, params, out, edits, c.clientFeatures())
}

func (c *httpClient) callWithTransientRetriesFeatures(ctx context.Context, options *httpClientCallOptions, method string, params any, out any, edits *mcpRequestEditsCache, features mcpClientFeatures) (bool, error) {
	submittedProof := false
	for attempt := 0; ; attempt++ {
		if c.closeRequested.Load() {
			return submittedProof, errHTTPMCPClientShutDown
		}
		attemptParams, err := c.paramsWithSessionMeta(options, params)
		if err != nil {
			return submittedProof, err
		}
		attemptParams = mcpParamsWithProtocolMetadataForFeatures(attemptParams, c.protocolMode, features)
		var proof bool
		proof, err = c.callWithSessionFeatures(ctx, method, attemptParams, out, c.sessionID, edits, features)
		submittedProof = submittedProof || proof
		if err == nil {
			return submittedProof, nil
		}
		if options != nil && options.DisableTransientRetries {
			return submittedProof, err
		}
		if method != "tools/list" || attempt >= len(mcpStreamableHTTPRetryDelays) || !isRetryableMCPStreamableHTTPError(err) {
			return submittedProof, err
		}
		if err := c.sleepBeforeRetryContext(ctx, mcpStreamableHTTPRetryDelays[attempt]); err != nil {
			return submittedProof, err
		}
	}
}

// paramsWithSessionMeta replaces the request _meta with the value resolved for
// the session that sends this attempt. Resolution failures surface before the
// request is sent, so a local policy failure never reaches the server.
func (c *httpClient) paramsWithSessionMeta(options *httpClientCallOptions, params any) (any, error) {
	if options == nil || options.MetaForSession == nil {
		return params, nil
	}
	meta, err := options.MetaForSession(c.serverCapabilitiesRaw())
	if err != nil {
		return nil, err
	}
	return mcpParamsWithReplacedMeta(params, meta), nil
}

func (c *httpClient) sleepBeforeRetry(delay time.Duration) {
	_ = c.sleepBeforeRetryContext(context.Background(), delay)
}

func (c *httpClient) sleepBeforeRetryContext(ctx context.Context, delay time.Duration) error {
	if c.retrySleep != nil {
		c.retrySleep(delay)
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *httpClient) callWithSession(ctx context.Context, method string, params any, out any, sessionID string, edits *mcpRequestEditsCache) (bool, error) {
	return c.callWithSessionFeatures(ctx, method, params, out, sessionID, edits, c.clientFeatures())
}

func (c *httpClient) callWithSessionFeatures(ctx context.Context, method string, params any, out any, sessionID string, edits *mcpRequestEditsCache, features mcpClientFeatures) (bool, error) {
	baseParams := params
	requestParams := params
	continuation := &mcpContinuationState{}
	for round := 0; ; round++ {
		response, requestID, err := c.doRPCWithEditsCacheFeatures(ctx, method, requestParams, sessionID, true, edits, features)
		if err != nil {
			return continuation.submittedVerificationProof, err
		}
		rpc, readErr := c.readRPCResponse(ctx, response, requestID, sessionID)
		_ = response.Body.Close()
		if readErr != nil {
			return continuation.submittedVerificationProof, readErr
		}
		if rpc.Error != nil {
			return continuation.submittedVerificationProof, newMCPRemoteError(method, rpc.Error)
		}
		if c.protocolMode == MCPProtocol20260728 {
			requestCtx := contextWithMCPClientContextAndRoots(ctx, c.threadID, c.turnID, c.itemID, c.roots)
			nextParams, inputRequired, err := nextMCP2026RequestParams(requestCtx, c.serverName, c.elicitation, features, continuation, baseParams, rpc.Result)
			if err != nil {
				return continuation.submittedVerificationProof, err
			}
			if inputRequired {
				if round >= maxMCPInputRequiredRounds {
					return continuation.submittedVerificationProof, fmt.Errorf("MCP %s exceeded %d input-required rounds", method, maxMCPInputRequiredRounds)
				}
				requestParams = nextParams
				continue
			}
		}
		if out == nil || rpc.Result == nil {
			return continuation.submittedVerificationProof, nil
		}
		if rawOut, ok := out.(*json.RawMessage); ok {
			*rawOut = append(json.RawMessage(nil), (*rpc.Result)...)
			return continuation.submittedVerificationProof, nil
		}
		return continuation.submittedVerificationProof, decodeMCPFinalToolResult(method, *rpc.Result, out)
	}
}

// decodeMCPFinalToolResult decodes a final HTTP tool result with Rust's
// CallToolResult rules. Task-shaped results are rejected when the tasks
// extension was not negotiated, while an ordinary contentless result is
// accepted and normalized by completeMCPToolResult.
func decodeMCPFinalToolResult(method string, raw json.RawMessage, out any) error {
	if method != "tools/call" {
		return decodeRegularMCPToolResult(method, raw, out)
	}
	if out == nil {
		return nil
	}
	if _, ok := out.(*MCPToolCallResponse); !ok {
		return decodeRegularMCPToolResult(method, raw, out)
	}
	if fields, ok := decodeMCPJSONObject(raw); ok {
		if rt, ok := fields["resultType"].(string); ok && (rt == "task" || rt == "input_required") {
			return fmt.Errorf("MCP server returned a response without the negotiated tasks extension")
		}
	}
	response, err := completeMCPToolResult(raw)
	if err != nil {
		return err
	}
	data, err := json.Marshal(response)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

// requestHookProvider returns the registration's request hook, or nil when the
// server did not attach one.
func (c *httpClient) requestHookProvider() *McpRequestHookProvider {
	if c == nil || c.config == nil {
		return nil
	}
	return c.config.RequestHook
}

// newRequestEditsCache allocates the preparation cache for one logical call.
// Only tool messages replay the same edits across their retries; every other
// message, including protocol negotiation, is prepared as it is sent
// (Rust #65608).
func (c *httpClient) newRequestEditsCache(method string) *mcpRequestEditsCache {
	if c.requestHookProvider() == nil {
		return nil
	}
	switch method {
	case "tools/call", "tools/list":
		return &mcpRequestEditsCache{}
	default:
		return nil
	}
}

// mcpRequestEditsCache reuses the hook preparation of one logical call across
// its retries. Every attempt still applies the edits to its own fresh request
// metadata, so a recovery retry keeps the caller's context without asking the
// hook twice (Rust #65608). A preparation error is not cached.
type mcpRequestEditsCache struct {
	mu       sync.Mutex
	prepared bool
	edits    *McpRequestEdits
}

func (c *mcpRequestEditsCache) editsFor(ctx context.Context, provider *McpRequestHookProvider, method string, toolName string, meta any) (*McpRequestEdits, error) {
	if provider == nil {
		return nil, nil
	}
	if c == nil {
		return provider.Prepare(ctx, method, toolName, meta)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.prepared {
		return c.edits, nil
	}
	edits, err := provider.Prepare(ctx, method, toolName, meta)
	if err != nil {
		return nil, err
	}
	c.prepared, c.edits = true, edits
	return edits, nil
}

// applyRequestHook prepares one outbound message and returns its params with the
// hook's metadata edits applied plus the headers that must be added when the
// message is sent. A hook that edits protected metadata or headers fails the
// message before it reaches the transport.
func (c *httpClient) applyRequestHook(ctx context.Context, provider *McpRequestHookProvider, cache *mcpRequestEditsCache, method string, params any) (any, http.Header, error) {
	object, err := mcpParamsObject(params)
	if err != nil {
		return nil, nil, err
	}
	toolName := ""
	if method == "tools/call" {
		toolName, _ = object["name"].(string)
	}
	edits, err := cache.editsFor(ctx, provider, method, toolName, object["_meta"])
	if err != nil {
		return nil, nil, err
	}
	if edits == nil || (len(edits.Meta) == 0 && len(edits.Headers) == 0) {
		return params, nil, nil
	}
	if len(edits.Meta) == 0 {
		return params, edits.Headers, nil
	}
	meta, err := edits.ApplyMeta(object["_meta"])
	if err != nil {
		return nil, nil, err
	}
	next := cloneAnyMap(object)
	if next == nil {
		next = map[string]any{}
	}
	next["_meta"] = meta
	return next, edits.Headers, nil
}

// mcpParamsObject reads one message's params as an object. Rust rejects a params
// value that is neither null nor an object.
func mcpParamsObject(params any) (map[string]any, error) {
	switch value := params.(type) {
	case nil:
		return map[string]any{}, nil
	case map[string]any:
		return value, nil
	}
	data, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("Invalid MCP parameters: %w", err)
	}
	var object map[string]any
	if err := json.Unmarshal(data, &object); err != nil {
		return nil, fmt.Errorf("Invalid MCP parameters: %w", err)
	}
	if object == nil {
		return map[string]any{}, nil
	}
	return object, nil
}

// validateRequestHookTransport mirrors Rust make_rmcp_client: a hook prepares
// individual messages, which needs a host-local Streamable HTTP connection.
func (c *httpClient) validateRequestHookTransport() error {
	if c == nil || c.config == nil || c.config.RequestHook == nil {
		return nil
	}
	if strings.TrimSpace(c.config.URL) == "" || !c.config.IsLocalEnvironment() {
		return errors.New("MCP request preparation requires host-local HTTP")
	}
	return nil
}

func (c *httpClient) doRPC(ctx context.Context, method string, params any, sessionID string, includeID bool) (*http.Response, int64, error) {
	return c.doRPCWithEditsCache(ctx, method, params, sessionID, includeID, nil)
}

// doRPCWithEditsCache sends one JSON-RPC message. A non-nil cache reuses the
// hook preparation of one logical call across its retries, while every attempt
// still applies the edits to that attempt's own request metadata (Rust #65608).
func (c *httpClient) doRPCWithEditsCache(ctx context.Context, method string, params any, sessionID string, includeID bool, edits *mcpRequestEditsCache) (*http.Response, int64, error) {
	return c.doRPCWithEditsCacheFeatures(ctx, method, params, sessionID, includeID, edits, c.clientFeatures())
}

func (c *httpClient) doRPCWithEditsCacheFeatures(ctx context.Context, method string, params any, sessionID string, includeID bool, edits *mcpRequestEditsCache, features mcpClientFeatures) (*http.Response, int64, error) {
	if c == nil || c.config == nil {
		return nil, 0, errors.New("HTTP MCP client is nil")
	}
	endpoint := strings.TrimSpace(c.config.URL)
	if endpoint == "" {
		return nil, 0, errors.New("HTTP MCP URL is required")
	}
	params = mcpParamsWithProtocolMetadataForFeatures(params, c.protocolMode, features)
	var hookHeaders http.Header
	if provider := c.requestHookProvider(); provider != nil {
		preparedParams, headers, err := c.applyRequestHook(ctx, provider, edits, method, params)
		if err != nil {
			return nil, 0, err
		}
		params, hookHeaders = preparedParams, headers
	}
	payload := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	}
	var id int64
	if includeID {
		id = c.nextID.Add(1)
		payload["id"] = id
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, err
	}
	var standardHeaders http.Header
	if mcpVersionSupportsStandardHeaders(c.effectiveProtocolVersion()) {
		var toolSchema map[string]any
		if method == "tools/call" {
			if object, objectErr := mcpParamsObject(params); objectErr == nil {
				if toolName, _ := object["name"].(string); strings.TrimSpace(toolName) != "" {
					toolSchema, _ = c.toolCatalog().headerToolSchema(toolName)
				}
			}
		}
		standardHeaders = mcpStandardRequestHeaders(method, params, toolSchema)
	}
	var handshakeCancel context.CancelFunc
	if timeout := c.handshakeRequestTimeout(method); timeout > 0 {
		ctx, handshakeCancel = context.WithTimeout(ctx, timeout)
	}
	token, oauthToken := c.authorizationBearerToken(false)
	if method == "tools/call" && oauthToken && strings.TrimSpace(token) == "" {
		// Rust #43947: a failed local refresh must not send an unauthenticated
		// tool call; surface the reconnect signal instead.
		if handshakeCancel != nil {
			handshakeCancel()
		}
		return nil, 0, errMCPAuthenticationRequired
	}
	response, err := c.doHTTPRequestContextWithHeadersAndStandard(ctx, endpoint, data, sessionID, token, hookHeaders, standardHeaders)
	if err != nil {
		if handshakeCancel != nil {
			handshakeCancel()
		}
		return nil, 0, err
	}
	if response.StatusCode == http.StatusUnauthorized && oauthToken && strings.TrimSpace(token) != "" {
		retryToken, retryOAuthToken := c.authorizationBearerToken(true)
		if retryOAuthToken && strings.TrimSpace(retryToken) != "" {
			_ = response.Body.Close()
			response, err = c.doHTTPRequestContextWithHeadersAndStandard(ctx, endpoint, data, sessionID, retryToken, hookHeaders, standardHeaders)
			if err != nil {
				if handshakeCancel != nil {
					handshakeCancel()
				}
				return nil, 0, err
			}
		}
	}
	if handshakeCancel != nil {
		response.Body = &mcpDeadlineResponseBody{ReadCloser: response.Body, cancel: handshakeCancel}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		readLimit := int64(4096)
		isTaskRPC := method == "tasks/get" || method == "tasks/update" || method == "tasks/cancel"
		if method == "server/discover" || isTaskRPC {
			readLimit = maxModernMCPMessageBytes + 1
		}
		body, _ := io.ReadAll(io.LimitReader(response.Body, readLimit))
		_ = response.Body.Close()
		oversizedBody := int64(len(body)) > maxModernMCPMessageBytes
		if oversizedBody {
			return nil, 0, &mcpHTTPResponseTooLargeError{Limit: maxModernMCPMessageBytes}
		}
		if isTaskRPC && response.StatusCode != http.StatusUnauthorized && response.StatusCode != http.StatusForbidden {
			kind, rejection := classifyMCPHTTPRejection(response.StatusCode, body)
			if kind == mcpHTTPRejectionRPCError && rejection != nil && rejection.matchesID(id) {
				return nil, id, newMCPRemoteError(method, rejection.Error)
			}
		}
		sessionlessDiscover := method == "server/discover" && strings.TrimSpace(sessionID) == ""
		challenge := strings.TrimSpace(response.Header.Get("WWW-Authenticate"))
		statusErr := func() error {
			detail := mcpHTTPBodyPreview(body)
			if sessionlessDiscover && response.StatusCode == http.StatusBadRequest && challenge != "" {
				detail += " (WWW-Authenticate: " + mcpHTTPBodyPreview([]byte(challenge)) + ")"
			}
			return &mcpHTTPStatusError{Method: method, Status: response.Status, StatusCode: response.StatusCode, Detail: detail, WWWAuthenticate: response.Header.Values("WWW-Authenticate"), RetryAfter: mcpRetryAfter(response.Header.Get("Retry-After"))}
		}
		if !sessionlessDiscover {
			return nil, 0, statusErr()
		}

		// Authentication failures and redirects never justify a downgrade,
		// even when their body happens to contain a correlated JSON-RPC error.
		if response.StatusCode >= 300 && response.StatusCode <= 399 ||
			response.StatusCode == http.StatusUnauthorized ||
			response.StatusCode == http.StatusForbidden ||
			response.StatusCode == http.StatusProxyAuthRequired {
			return nil, 0, statusErr()
		}

		initialDiscovery := !c.modernVersionOffered.Load()
		canRetry := method == "server/discover" || method == "initialize" || method == "notifications/initialized" || method == "tools/list"
		discoveryRejection := false
		switch response.StatusCode {
		case http.StatusRequestTimeout, http.StatusTooManyRequests:
			if canRetry {
				return nil, 0, statusErr()
			}
		case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			if canRetry && (!initialDiscovery || !c.handshakeFinalAttempt.Load()) {
				if kind, rejection := classifyMCPHTTPRejection(response.StatusCode, body); kind == mcpHTTPRejectionRPCError {
					classified := classifyMCPDiscoveryRPCError(rejection.Error)
					var offer *mcpModernVersionOfferError
					if rejection.matchesID(id) && errors.As(classified, &offer) {
						c.modernVersionOffered.Store(true)
					}
				}
				return nil, 0, statusErr()
			}
			discoveryRejection = initialDiscovery
		default:
			discoveryRejection = response.StatusCode >= 400 && response.StatusCode <= 499
		}
		if !discoveryRejection {
			return nil, 0, statusErr()
		}

		kind, rejection := classifyMCPHTTPRejection(response.StatusCode, body)
		fallbackEligible := initialDiscovery && challenge == ""
		switch kind {
		case mcpHTTPRejectionPlain:
			if fallbackEligible {
				return nil, id, &mcpDiscoveryFallbackError{Discovery: statusErr()}
			}
			return nil, 0, statusErr()
		case mcpHTTPRejectionUnexpectedRPC:
			return nil, 0, statusErr()
		case mcpHTTPRejectionRPCError:
			if challenge != "" && rejection.Error.Code != mcpJSONRPCMethodNotFoundCode &&
				rejection.Error.Code != mcpJSONRPCHeaderMismatchCode &&
				rejection.Error.Code != mcpJSONRPCMissingClientCapabilityCode &&
				rejection.Error.Code != mcpJSONRPCUnsupportedProtocolVersionCode {
				return nil, 0, statusErr()
			}
			if !rejection.matchesID(id) {
				canRewrite := fallbackEligible &&
					rejection.Error.Code != mcpJSONRPCMethodNotFoundCode &&
					rejection.Error.Code != mcpJSONRPCHeaderMismatchCode &&
					rejection.Error.Code != mcpJSONRPCMissingClientCapabilityCode &&
					rejection.Error.Code != mcpJSONRPCUnsupportedProtocolVersionCode &&
					(rejection.hasNullID() || (response.StatusCode == http.StatusBadRequest && rejection.hasServerErrorID()))
				if !canRewrite {
					return nil, 0, errors.New("MCP HTTP server/discover error response did not match its request ID")
				}
			}
			classified := classifyMCPDiscoveryRPCError(rejection.Error)
			var offer *mcpModernVersionOfferError
			if errors.As(classified, &offer) {
				c.modernVersionOffered.Store(true)
			}
			if !initialDiscovery && isMCPDiscoveryFallbackError(classified) {
				return nil, 0, fmt.Errorf("server rejected discovery after offering a modern protocol: %s", rejection.Error.Message)
			}
			return nil, id, classified
		default:
			return nil, 0, statusErr()
		}
	}
	return response, id, nil
}

func isMCPHTTPSessionInvalidError(err error) bool {
	var statusErr *mcpHTTPStatusError
	if !errors.As(err, &statusErr) {
		return false
	}
	return statusErr.IsStatus(http.StatusNotFound) || statusErr.IsStatus(http.StatusGone)
}

func isRetryableMCPStreamableHTTPError(err error) bool {
	if err == nil {
		return false
	}
	// Rust #55691: a request held before dispatch (enterprise policy updating or
	// unavailable) is never replayed by the transport; the caller retries after
	// the policy is applied.
	var notSent *MCPEMARequestNotSentError
	if errors.As(err, &notSent) {
		return false
	}
	// Rust #55607: transient auth failures (for example a temporarily
	// unavailable managed credential) are retryable, while auth build errors and
	// network policy denials are terminal.
	if errors.Is(err, codexapi.ErrAuthBuild) {
		return false
	}
	if errors.Is(err, codexapi.ErrAuthTransient) {
		return true
	}
	var statusErr *mcpHTTPStatusError
	if errors.As(err, &statusErr) {
		switch statusErr.StatusCode {
		case http.StatusRequestTimeout,
			http.StatusTooManyRequests,
			http.StatusInternalServerError,
			http.StatusBadGateway,
			http.StatusServiceUnavailable,
			http.StatusGatewayTimeout:
			return true
		default:
			return false
		}
	}
	var remoteErr *MCPRemoteError
	if errors.As(err, &remoteErr) {
		return remoteErr.Code == mcpJSONRPCInternalErrorCode && strings.HasPrefix(remoteErr.Message, "http/request failed:")
	}
	var networkErr net.Error
	if errors.As(err, &networkErr) {
		return true
	}
	return errors.Is(err, io.ErrUnexpectedEOF)
}

func (c *httpClient) doHTTPRequest(endpoint string, data []byte, sessionID string, bearerToken string) (*http.Response, error) {
	return c.doHTTPRequestContext(context.Background(), endpoint, data, sessionID, bearerToken)
}

func (c *httpClient) doHTTPRequestContext(ctx context.Context, endpoint string, data []byte, sessionID string, bearerToken string) (*http.Response, error) {
	return c.doHTTPRequestContextWithHeaders(ctx, endpoint, data, sessionID, bearerToken, nil)
}

// doHTTPRequestContextWithHeaders sends one Streamable HTTP message, adding the
// request hook's own headers after Codex's configuration, session and
// authentication headers are in place (Rust #65608).
func (c *httpClient) doHTTPRequestContextWithHeaders(ctx context.Context, endpoint string, data []byte, sessionID string, bearerToken string, hookHeaders http.Header) (*http.Response, error) {
	return c.doHTTPRequestContextWithHeadersAndStandard(ctx, endpoint, data, sessionID, bearerToken, hookHeaders, nil)
}

// doHTTPRequestContextWithHeadersAndStandard sends a request with optional
// SEP-2243 standard headers (which intentionally cannot flow through the hook
// allow-list because they are protocol headers, not x-* hook headers).
func (c *httpClient) doHTTPRequestContextWithHeadersAndStandard(ctx context.Context, endpoint string, data []byte, sessionID string, bearerToken string, hookHeaders http.Header, standardHeaders http.Header) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	c.applyConfiguredHTTPHeaders(request)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set(mcpHTTPProtocolVersionHeader, c.effectiveProtocolVersion())
	if strings.TrimSpace(sessionID) != "" {
		request.Header.Set(mcpHTTPSessionIDHeader, strings.TrimSpace(sessionID))
	}
	if token := strings.TrimSpace(bearerToken); token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if c.config != nil && c.config.ApplyHTTPRequest != nil && strings.TrimSpace(c.config.BearerTokenEnvVar) == "" {
		if err := c.config.ApplyHTTPRequest(request, data); err != nil {
			return nil, err
		}
	}
	for name, values := range standardHeaders {
		for _, value := range values {
			request.Header.Set(name, value)
		}
	}
	if hookHeaders != nil {
		edits := &McpRequestEdits{Headers: hookHeaders}
		if err := edits.ApplyHeaders(request.Header); err != nil {
			return nil, err
		}
	}
	model.InjectTraceHeadersFromContext(ctx, request.Header)
	return c.client.Do(request)
}

func (c *httpClient) effectiveProtocolVersion() string {
	if c != nil && strings.TrimSpace(c.negotiatedProtocolVersion) != "" {
		return strings.TrimSpace(c.negotiatedProtocolVersion)
	}
	if c == nil {
		return defaultMCPProtocol
	}
	return c.protocolMode.protocolVersion()
}

func (c *httpClient) applyConfiguredHTTPHeaders(request *http.Request) {
	if c == nil || c.config == nil || request == nil {
		return
	}
	applyMCPHTTPHeaders(request, c.config.HTTPHeaders, c.config.EnvHTTPHeaders)
}

func readMCPHTTPRPCResponse(response *http.Response, id int64) (*httpRPCResponse, error) {
	return readMCPHTTPRPCResponseWithHandler(response, id, nil)
}

// toolsListRevision reports this connection's tool catalog invalidation
// sequence (Rust #54656).
func (c *httpClient) toolsListRevision() uint64 {
	if c == nil {
		return 0
	}
	return c.toolListChanges.current()
}

// trackingToolListNotifications wraps a stream's notification handler so a
// tools/list_changed notification invalidates this connection's catalog before
// the caller observes it (Rust #54656).
func (c *httpClient) trackingToolListNotifications(handler func(envelope *stdioRPCEnvelope) error) func(envelope *stdioRPCEnvelope) error {
	return func(envelope *stdioRPCEnvelope) error {
		if envelope != nil {
			recordMCPToolListChangedNotification(&c.toolListChanges, envelope.Method)
		}
		if handler == nil {
			return nil
		}
		return handler(envelope)
	}
}

// taskRPC sends one task follow-up on the already accepted connection. The
// caller must not hold c.mu; tasks/call itself must not be repeated here.
func (c *httpClient) taskRPC(ctx context.Context, driver *mcpTaskDriver, method string, params any, out any) error {
	if c == nil {
		return errHTTPMCPClientShutDown
	}
	if c.closeRequested.Load() {
		return errHTTPMCPClientShutDown
	}
	c.mu.Lock()
	if c.closeRequested.Load() {
		c.mu.Unlock()
		return errHTTPMCPClientShutDown
	}
	sessionID := c.sessionID
	baseFeatures := c.clientFeatures()
	protocolMode := c.protocolMode
	c.mu.Unlock()
	if strings.TrimSpace(sessionID) == "" && c.protocolModeSnapshot() != MCPProtocol20260728 {
		return errHTTPMCPClientShutDown
	}
	params = mcpParamsWithTasksClientCapabilities(params, baseFeatures)
	if driver != nil && driver.meta != nil {
		if object, err := mcpParamsObject(params); err == nil {
			meta, _ := object["_meta"].(map[string]any)
			meta = cloneAnyMap(meta)
			if meta == nil {
				meta = map[string]any{}
			}
			if base, ok := driver.meta.(map[string]any); ok {
				for key, value := range base {
					if _, protected := meta[key]; !protected {
						meta[key] = value
					}
				}
			}
			object["_meta"] = meta
			params = object
		}
	}
	features := mcpClientFeaturesWithTasks(baseFeatures, true)
	params = mcpParamsWithProtocolMetadataForFeatures(params, protocolMode, features)
	params = mcpParamsWithTasksClientCapabilities(params, baseFeatures)
	params = mcpParamsWithProtocolMetadataForFeatures(params, protocolMode, features)
	var edits *mcpRequestEditsCache
	if c.requestHookProvider() != nil {
		edits = c.newRequestEditsCache(method)
	}
	response, requestID, err := c.doRPCWithEditsCacheFeatures(ctx, method, params, sessionID, true, edits, features)
	if err != nil {
		return err
	}
	rpc, readErr := c.readRPCResponseForTask(ctx, response, requestID, sessionID, driver)
	_ = response.Body.Close()
	if readErr != nil {
		return readErr
	}
	if rpc == nil {
		return errors.New("unexpected MCP task response")
	}
	if rpc.Error != nil {
		return newMCPRemoteError(method, rpc.Error)
	}
	if rpc.Result == nil {
		if method == "tasks/get" {
			return errors.New("unexpected MCP task response")
		}
		return errors.New("unexpected MCP task acknowledgement")
	}
	if method == "tasks/get" {
		if err := validateMCPTaskResponse(*rpc.Result); err != nil {
			return err
		}
		if out != nil {
			return json.Unmarshal(*rpc.Result, out)
		}
		return nil
	}
	if err := validateMCPTaskAck(*rpc.Result); err != nil {
		return err
	}
	if out != nil {
		return json.Unmarshal(*rpc.Result, out)
	}
	return nil
}

func (c *httpClient) readRPCResponseForTask(ctx context.Context, response *http.Response, id int64, sessionID string, driver *mcpTaskDriver) (*httpRPCResponse, error) {
	serverName := c.serverName
	elicitation := c.elicitation
	threadID, turnID, itemID, roots := c.threadID, c.turnID, c.itemID, c.roots
	if driver != nil {
		if strings.TrimSpace(driver.serverName) != "" {
			serverName = driver.serverName
		}
		if driver.elicitation != nil {
			elicitation = driver.elicitation
		}
		threadID, turnID, itemID, roots = driver.threadID, driver.turnID, driver.itemID, driver.roots
	}
	progress := c.progress
	return readMCPHTTPRPCResponseWithHandlerAndLimit(response, id, modernMCPMessageLimit(c.protocolModeSnapshot()), func(envelope *stdioRPCEnvelope) error {
		if envelope == nil {
			return nil
		}
		envelopeCtx := contextWithMCPClientContextAndRoots(ctx, threadID, turnID, itemID, roots)
		if len(envelope.ID) == 0 {
			recordMCPToolListChangedNotification(&c.toolListChanges, envelope.Method)
			return handleMCPClientNotification(envelopeCtx, serverName, progress, envelope.Method, envelope.Params)
		}
		result, rpcErr := mcpClientRequestResult(envelopeCtx, serverName, elicitation, envelope.Method, envelope.ID, envelope.Params)
		payload := map[string]any{"jsonrpc": "2.0", "id": envelope.ID}
		if rpcErr != nil {
			payload["error"] = rpcErr
		} else {
			payload["result"] = result
		}
		return c.doClientResponse(envelopeCtx, payload, sessionID)
	})
}

func (c *httpClient) readRPCResponse(ctx context.Context, response *http.Response, id int64, sessionID string) (*httpRPCResponse, error) {
	return readMCPHTTPRPCResponseWithHandlerAndLimit(response, id, modernMCPMessageLimit(c.protocolMode), func(envelope *stdioRPCEnvelope) error {
		if envelope == nil {
			return nil
		}
		ctx := contextWithMCPClientContextAndRoots(ctx, c.threadID, c.turnID, c.itemID, c.roots)
		if len(envelope.ID) == 0 {
			// Rust #54656: a tools/list_changed notification invalidates this
			// connection's catalog before a later response can be delivered.
			recordMCPToolListChangedNotification(&c.toolListChanges, envelope.Method)
			return handleMCPClientNotification(ctx, c.serverName, c.progress, envelope.Method, envelope.Params)
		}
		result, rpcErr := mcpClientRequestResult(ctx, c.serverName, c.elicitation, envelope.Method, envelope.ID, envelope.Params)
		payload := map[string]any{
			"jsonrpc": "2.0",
			"id":      envelope.ID,
		}
		if rpcErr != nil {
			payload["error"] = rpcErr
		} else {
			payload["result"] = result
		}
		return c.doClientResponse(ctx, payload, sessionID)
	})
}

func readMCPHTTPRPCResponseWithHandler(response *http.Response, id int64, requestHandler func(envelope *stdioRPCEnvelope) error) (*httpRPCResponse, error) {
	return readMCPHTTPRPCResponseWithHandlerAndLimit(response, id, 0, requestHandler)
}

func readMCPHTTPRPCResponseWithHandlerAndLimit(response *http.Response, id int64, maxBytes int64, requestHandler func(envelope *stdioRPCEnvelope) error) (*httpRPCResponse, error) {
	if response == nil || response.Body == nil {
		return nil, errors.New("MCP HTTP response is empty")
	}
	contentType := response.Header.Get("Content-Type")
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return readMCPHTTPSSEWithLimit(response.Body, id, maxBytes, requestHandler)
	}
	var rpc httpRPCResponse
	if maxBytes <= 0 {
		if err := json.NewDecoder(response.Body).Decode(&rpc); err != nil {
			return nil, err
		}
		if !rpc.matchesID(id) {
			return nil, errors.New("MCP HTTP response did not match its request ID")
		}
		return &rpc, nil
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, &mcpHTTPResponseTooLargeError{Limit: maxBytes}
	}
	if err := json.Unmarshal(data, &rpc); err != nil {
		return nil, err
	}
	if !rpc.matchesID(id) {
		return nil, errors.New("MCP HTTP response did not match its request ID")
	}
	return &rpc, nil
}

func readMCPHTTPSSE(reader io.Reader, id int64, requestHandler func(envelope *stdioRPCEnvelope) error) (*httpRPCResponse, error) {
	return readMCPHTTPSSEWithLimit(reader, id, 0, requestHandler)
}

func readMCPHTTPSSEWithLimit(reader io.Reader, id int64, maxBytes int64, requestHandler func(envelope *stdioRPCEnvelope) error) (*httpRPCResponse, error) {
	scanner := bufio.NewScanner(reader)
	scannerLimit := 16 << 20
	if maxBytes > 0 && maxBytes < int64(scannerLimit) {
		scannerLimit = int(maxBytes)
	}
	scanner.Buffer(make([]byte, 0, 64*1024), scannerLimit)
	var data bytes.Buffer
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if rpc, done, err := decodeMCPHTTPSSEData(data.Bytes(), id, requestHandler); done || err != nil {
				return rpc, err
			}
			data.Reset()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, ok := strings.Cut(line, ":")
		if !ok || field != "data" {
			continue
		}
		value = strings.TrimPrefix(value, " ")
		if data.Len() > 0 {
			data.WriteByte('\n')
		}
		data.WriteString(value)
		if maxBytes > 0 && int64(data.Len()) > maxBytes {
			return nil, &mcpHTTPResponseTooLargeError{Limit: maxBytes}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if rpc, done, err := decodeMCPHTTPSSEData(data.Bytes(), id, requestHandler); done || err != nil {
		return rpc, err
	}
	return nil, io.EOF
}

func decodeMCPHTTPSSEData(data []byte, id int64, requestHandler func(envelope *stdioRPCEnvelope) error) (*httpRPCResponse, bool, error) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
		return nil, false, nil
	}
	var envelope stdioRPCEnvelope
	if err := json.Unmarshal(data, &envelope); err == nil && strings.TrimSpace(envelope.Method) != "" {
		if requestHandler != nil {
			if err := requestHandler(&envelope); err != nil {
				return nil, false, err
			}
		}
		return nil, false, nil
	}
	var rpc httpRPCResponse
	if err := json.Unmarshal(data, &rpc); err != nil {
		return nil, false, err
	}
	if !rpc.matchesID(id) {
		return nil, false, nil
	}
	return &rpc, true, nil
}

func (c *httpClient) doClientResponse(ctx context.Context, payload map[string]any, sessionID string) error {
	if c == nil || c.config == nil {
		return errors.New("HTTP MCP client is nil")
	}
	endpoint := strings.TrimSpace(c.config.URL)
	if endpoint == "" {
		return errors.New("HTTP MCP URL is required")
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	token, oauthToken := c.authorizationBearerToken(false)
	if ctx == nil {
		ctx = context.Background()
	}
	response, err := c.doHTTPRequestContext(ctx, endpoint, data, sessionID, token)
	if err != nil {
		return err
	}
	if response.StatusCode == http.StatusUnauthorized && oauthToken && strings.TrimSpace(token) != "" {
		retryToken, retryOAuthToken := c.authorizationBearerToken(true)
		if retryOAuthToken && strings.TrimSpace(retryToken) != "" {
			_ = response.Body.Close()
			response, err = c.doHTTPRequestContext(ctx, endpoint, data, sessionID, retryToken)
			if err != nil {
				return err
			}
		}
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		detail := strings.TrimSpace(string(body))
		if detail != "" {
			return fmt.Errorf("MCP HTTP client response failed: %s: %s", response.Status, detail)
		}
		return fmt.Errorf("MCP HTTP client response failed: %s", response.Status)
	}
	// Rust #63075: a reply answers the peer's request, so a body returned to
	// that POST must never be dispatched as a message for our own pending
	// requests. Only an acknowledgement is acceptable.
	body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	if mcpReplyPostBodyCarriesResponse(body, response.Header.Get("Content-Type")) {
		return errors.New("MCP HTTP client reply expected an acknowledgement, got a JSON-RPC response")
	}
	return nil
}

// mcpReplyPostBodyCarriesResponse reports whether a reply POST's body holds a
// JSON-RPC response or error, either as JSON or as SSE data frames.
func mcpReplyPostBodyCarriesResponse(body []byte, contentType string) bool {
	isResponse := func(data []byte) bool {
		var envelope struct {
			Method string          `json:"method"`
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(data, &envelope) != nil || strings.TrimSpace(envelope.Method) != "" {
			return false
		}
		return len(bytes.TrimSpace(envelope.Result)) > 0 || len(bytes.TrimSpace(envelope.Error)) > 0
	}
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		for _, line := range strings.Split(string(body), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			if isResponse([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:")))) {
				return true
			}
		}
		return false
	}
	return isResponse(bytes.TrimSpace(body))
}

func (c *httpClient) bearerToken() string {
	token, _ := c.authorizationBearerToken(false)
	return token
}

func (c *httpClient) authorizationBearerToken(forceRefresh bool) (string, bool) {
	name := strings.TrimSpace(c.config.BearerTokenEnvVar)
	if name != "" {
		// Rust #48143: an executor-only identity must never read host environment
		// values. Its configuration is rejected before a request is made, so this
		// guard only keeps the value out of reach.
		if EffectiveCredentialPolicy(c.config.CredentialPolicy) == CredentialPolicyExecutorOnly {
			return "", false
		}
		return strings.TrimSpace(os.Getenv(name)), false
	}
	if c.config.ApplyHTTPRequest != nil || configuredAuthorizationHeader(c.config) {
		return "", false
	}
	if c.config.EffectiveAuth() == ServerAuthChatGPT && !c.config.IsLocalEnvironment() {
		return "", false
	}
	codexHome := strings.TrimSpace(c.config.CodexHome)
	if codexHome == "" {
		return "", false
	}
	serverName := strings.TrimSpace(c.config.OAuthServerName)
	if serverName == "" {
		return "", false
	}
	serverName = c.config.OAuthCredentialName(serverName)
	tokens, err := NewOAuthStoreWithMode(codexHome, c.config.OAuthCredentialsStoreMode).Load(serverName, c.config.URL)
	if err != nil || tokens == nil {
		return "", false
	}
	if forceRefresh {
		if strings.TrimSpace(tokens.RefreshToken) == "" {
			return "", true
		}
		refreshed, err := c.refreshOAuthTokenForRequest(tokens, serverName, codexHome, true)
		if err != nil || refreshed == nil {
			return "", true
		}
		return refreshed.AccessTokenForRequest(time.Now()), true
	}
	now := time.Now()
	if token := tokens.AccessTokenForRequest(now); token != "" {
		return token, true
	}
	if strings.TrimSpace(tokens.RefreshToken) == "" {
		return "", true
	}
	refreshed, err := c.refreshOAuthTokenForRequest(tokens, serverName, codexHome, false)
	if err != nil || refreshed == nil {
		return "", true
	}
	return refreshed.AccessTokenForRequest(time.Now()), true
}

// mcpRetiredOAuthRefreshTokens remembers the refresh tokens this runtime
// retired after a definitive rejection. Rust #54079 keeps the rejection alive
// for the connection even when persisting the retirement fails
// (oauth/credential_store.rs:341 rejected_credentials), so a credential whose
// retirement could not be written is still not replayed.
var mcpRetiredOAuthRefreshTokens sync.Map

// mcpRetiredOAuthRefreshTokenKey scopes a retirement to one credential: a
// refresh token is only meaningful for the Codex home, server and URL that
// stored it.
func mcpRetiredOAuthRefreshTokenKey(codexHome string, serverName string, serverURL string) string {
	return strings.TrimSpace(codexHome) + "\x00" + strings.TrimSpace(serverName) + "\x00" + strings.TrimSpace(serverURL)
}

// markMCPOAuthRefreshTokenRetired records a definitively rejected refresh token
// for this runtime.
func markMCPOAuthRefreshTokenRetired(key string, refreshToken string) {
	key = strings.TrimSpace(key)
	refreshToken = strings.TrimSpace(refreshToken)
	if key == "" || refreshToken == "" {
		return
	}
	mcpRetiredOAuthRefreshTokens.Store(key+"\x00"+refreshToken, struct{}{})
}

// mcpOAuthRefreshTokenRetired reports whether this runtime already retired the
// refresh token of that credential.
func mcpOAuthRefreshTokenRetired(key string, refreshToken string) bool {
	key = strings.TrimSpace(key)
	refreshToken = strings.TrimSpace(refreshToken)
	if key == "" || refreshToken == "" {
		return false
	}
	_, ok := mcpRetiredOAuthRefreshTokens.Load(key + "\x00" + refreshToken)
	return ok
}

func (c *httpClient) refreshOAuthTokenForRequest(tokens *OAuthTokenSet, serverName string, codexHome string, force bool) (*OAuthTokenSet, error) {
	if c == nil || c.config == nil || tokens == nil {
		return nil, errors.New("HTTP MCP OAuth refresh requires client and tokens")
	}
	store := NewOAuthStoreWithMode(codexHome, c.config.OAuthCredentialsStoreMode)
	// Hold the cross-process credential lock through the authoritative reread,
	// the provider request, and persistence (Rust refresh_transaction). A
	// competitor that already refreshed is adopted instead of replaying its
	// rotating refresh token.
	lock, err := acquireMCPOAuthCredentialLockForServer(codexHome, serverName, c.config.URL)
	if err != nil {
		return nil, err
	}
	defer lock.Release()
	latest, err := store.Load(serverName, c.config.URL)
	if err != nil {
		return nil, err
	}
	if latest == nil {
		return nil, fmt.Errorf("OAuth tokens for server %s were removed before refresh; authorization required", serverName)
	}
	now := time.Now()
	if !force && tokenNeedsRefresh(tokens.ExpiresAtMillis, now) && latest.AccessTokenForRequest(now) != "" {
		// The pre-lock snapshot was only a hint; this locked reread is
		// authoritative, so adopt a winner from another process. Refresh
		// credentials must remain bound to the issuer already validated for
		// this connection.
		if strings.TrimSpace(latest.RefreshToken) != "" &&
			(strings.TrimSpace(latest.Issuer) == "" || strings.TrimSpace(latest.Issuer) != strings.TrimSpace(tokens.Issuer)) {
			return nil, errors.New("MCP OAuth reauthentication required: stored refresh credential issuer changed")
		}
		return latest, nil
	}
	// Rust #54079 (oauth/credential_store.rs:156-160): a refresh token this
	// runtime already retired after a definitive rejection must not be
	// replayed, even when persisting the retirement failed.
	retireKey := mcpRetiredOAuthRefreshTokenKey(codexHome, serverName, c.config.URL)
	if mcpOAuthRefreshTokenRetired(retireKey, latest.RefreshToken) {
		return nil, errors.New("MCP OAuth reauthentication required: stored refresh token was rejected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), mcpOAuthLoginDiscoveryMaxTimeout)
	defer cancel()
	discovery, err := DiscoverStreamableHTTPOAuth(ctx, c.config.URL, c.client)
	if err != nil {
		return nil, err
	}
	if discovery == nil || strings.TrimSpace(discovery.TokenEndpoint) == "" {
		return nil, errors.New("MCP OAuth token endpoint was not discovered")
	}
	// Rust #39615: a stored refresh token must only be used with the issuer
	// that originally granted it. A missing or changed issuer requires
	// reauthentication, and an unexpired access token can still be used
	// without exposing the refresh token.
	discoveredIssuer := strings.TrimSpace(discovery.Issuer)
	storedIssuer := strings.TrimSpace(latest.Issuer)
	if storedIssuer != "" && discoveredIssuer != "" && !strings.EqualFold(storedIssuer, discoveredIssuer) {
		return nil, fmt.Errorf("MCP OAuth refresh issuer changed: stored %q, discovered %q", storedIssuer, discoveredIssuer)
	}
	clientID, clientSecret, omitClientSecretFromRecord, err := mcpOAuthRefreshCredentials(c.config, latest)
	if err != nil {
		return nil, err
	}
	refreshed, err := NewOAuthTokenClient(c.client).RefreshToken(ctx, &OAuthRefreshOptions{
		ServerName:                 serverName,
		ServerURL:                  c.config.URL,
		ClientID:                   clientID,
		ClientSecret:               clientSecret,
		OmitClientSecretFromRecord: omitClientSecretFromRecord,
		Issuer:                     discoveredIssuer,
		TokenEndpoint:              discovery.TokenEndpoint,
		AccessToken:                latest.AccessToken,
		RefreshToken:               latest.RefreshToken,
		Scopes:                     latest.Scopes,
		ExpiresAtMillis:            latest.ExpiresAtMillis,
	})
	if err != nil {
		// Rust #43947: a browser login can finish while the provider refresh is
		// in flight. Re-read the store and adopt an unexpired replacement
		// credential before failing; a failed proactive refresh while the access
		// token is still valid stays an ordinary error.
		if !isPermanentMCPOAuthRefreshError(err) {
			replacement, adoptionErr := c.adoptRefreshedOAuthCredential(latest, serverName, codexHome)
			if adoptionErr != nil {
				return nil, adoptionErr
			}
			if replacement != nil {
				return replacement, nil
			}
		}
		if isPermanentMCPOAuthRefreshError(err) {
			// Rust #54079: retire the rejected refresh token instead of deleting
			// the credential. The access token and the record stay, a concurrent
			// replacement login is preserved because the retirement only applies
			// while the stored credential still matches this refresh's snapshot,
			// and the runtime remembers the rejection when it cannot be written
			// (oauth/credential_store.rs:303-382).
			_, _ = store.retireRefreshTokenWithLockHeld(serverName, c.config.URL, latest)
			markMCPOAuthRefreshTokenRetired(retireKey, latest.RefreshToken)
		}
		return nil, err
	}
	if err := store.saveWithLockHeld(refreshed); err != nil {
		return nil, err
	}
	return refreshed, nil
}

func isPermanentMCPOAuthRefreshError(err error) bool {
	var retrieveErr *oauth2.RetrieveError
	if !errors.As(err, &retrieveErr) {
		text := strings.ToLower(err.Error())
		return strings.Contains(text, "invalid_grant") || strings.Contains(text, "invalid_client") || strings.Contains(text, "unauthorized_client")
	}
	errorCode := strings.ToLower(strings.TrimSpace(retrieveErr.ErrorCode))
	if errorCode == "" {
		errorCode = strings.ToLower(string(retrieveErr.Body))
	}
	switch {
	case strings.Contains(errorCode, "invalid_grant"), strings.Contains(errorCode, "invalid_client"), strings.Contains(errorCode, "unauthorized_client"):
		return true
	default:
		return false
	}
}

func checkSandboxStateMetaCapability(result *json.RawMessage) bool {
	if result == nil {
		return false
	}
	var initResult struct {
		Capabilities struct {
			Experimental map[string]any `json:"experimental"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(*result, &initResult); err != nil {
		return false
	}
	if initResult.Capabilities.Experimental == nil {
		return false
	}
	// Rust #53709: the experimental `codex/sandbox-state` capability is accepted
	// alongside the deprecated `codex/sandbox-state-meta` alias, and both receive
	// identical policy values.
	if _, ok := initResult.Capabilities.Experimental[mcpSandboxStateCapability]; ok {
		return true
	}
	_, ok := initResult.Capabilities.Experimental[mcpSandboxStateMetaCapability]
	return ok
}
