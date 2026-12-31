package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type stdioInventory struct {
	Tools             []MCPToolInfo
	Resources         []MCPResource
	ResourceTemplates []MCPResourceTemplate
	// ServerCapabilities is the initialized server's advertised capabilities
	// object (Rust #44826), independent of tool discovery success.
	ServerCapabilities json.RawMessage
	// ToolListMeta is the response-level `_meta` of the first `tools/list` page
	// that produced Tools (Rust #54686); nil when tool discovery failed, so the
	// status wire field serializes as null.
	ToolListMeta json.RawMessage
	// NegotiatedModern reports that the connection that produced this catalog
	// finished the modern discovery handshake, so the catalog belongs to the
	// modern protocol generation (Rust #60037).
	NegotiatedModern bool
}

// mcpStdioStderrDrainGrace bounds how long teardown waits for queued stderr
// diagnostics before closing the pipe, even when an escaped descendant keeps it
// open (Rust #43870).
const mcpStdioStderrDrainGrace = 250 * time.Millisecond

type stdioClient struct {
	mu               sync.Mutex
	capabilitiesMu   sync.Mutex
	writeMu          sync.Mutex
	closed           bool
	config           *ServerConfig
	transport        *stdioTransport
	process          *mcpStdioProcess
	stdin            io.WriteCloser
	reader           *bufio.Reader
	stderr           *stdioOutputBuffer
	nextID           int64
	started          bool
	initialized      bool
	initializing     bool
	initDone         chan struct{}
	initErr          error
	pending          map[int64]*stdioPendingCall
	pendingOrder     []int64
	openAIForm       bool
	userVerification bool
	// networkPolicy advertises the experimental call-scoped network policy
	// capability to a trusted ChatGPT origin (Rust #56278).
	networkPolicy bool
	protocolMode  MCPProtocolMode
	// messageLimit is the bounded framing limit selected at launch. Discovery
	// keeps the modern limit even after falling back to the legacy handshake,
	// matching Rust's bounded local transport (Rust #57210).
	messageLimit int64
	// legacyFallback is a previously working legacy connection for the same
	// account, kept while this connection attempts a protocol upgrade. Once the
	// upgrade fails for a non-authentication reason every call is delegated to
	// it (Rust #57210).
	legacyFallback *stdioClient
	// delegate is the retained legacy connection this client hands all traffic
	// to after a failed upgrade.
	delegate *stdioClient
	// startupInputReceived records that the helper asked its chat for input
	// before it finished starting, which binds it to that chat and keeps it out
	// of the shared pool (Rust #57211).
	startupInputReceived bool
	// catalog is the tool catalog this exact connection has published. Shared
	// pooled helpers keep one catalog per live connection (Rust #43031).
	catalogOnce                        sync.Once
	catalog                            *clientToolCatalog
	supportsSandboxStateMetaCapability bool
	// elicitationCancellations remembers server cancellations for this
	// connection so elicitations return `cancel` instead of hanging
	// (Rust #44238). It is reset for every new connection attempt.
	elicitationCancellations mcpElicitationCancellationMemory
	// authChanges, when set, lets this stdio connection notify an opted-in
	// server about credential/ownership changes (Rust #43428). authChangeStop
	// tears down the watcher for the current connection.
	authChanges    MCPAuthChangeSource
	authChangeStop func()
	// serverCapabilities is the initialized server's advertised capabilities
	// object (Rust #44826); nil when unavailable or before initialization.
	serverCapabilities json.RawMessage
	// toolListChanges counts tools/list_changed notifications received on this
	// connection, so a catalog captured before one is never reused (Rust #54656).
	toolListChanges mcpToolListRevision
	// negotiatedModern records that this connection finished the modern
	// discovery handshake, so the catalog published on it belongs to the modern
	// protocol generation (Rust #60037).
	negotiatedModern bool
	// connectionClosed is closed when the current transport fails or EOFs so
	// task waiting loops wake immediately instead of sleeping to their next poll.
	connectionClosed chan struct{}
}

// stdioTransport is one live connection to a stdio-protocol server. cmd is nil
// when a launcher hosts the server behind a Unix socket, in which case conn
// carries the stdio wire protocol.
type stdioTransport struct {
	cmd  *exec.Cmd
	conn net.Conn
}

func (t *stdioTransport) command() *exec.Cmd {
	if t == nil {
		return nil
	}
	return t.cmd
}

// toolCatalog returns the catalog owned by this connection, creating an empty
// one on first use.
func (c *stdioClient) toolCatalog() *clientToolCatalog {
	if c == nil {
		return nil
	}
	c.catalogOnce.Do(func() {
		c.catalog = newClientToolCatalog(nil)
	})
	return c.catalog
}

// negotiatedModernProtocol reports whether this connection finished the modern
// discovery handshake. A connection that fell back to the legacy initialize
// reports false even though it keeps the modern framing limit, and that is the
// distinction the tool catalog cache needs (Rust #60037).
func (c *stdioClient) negotiatedModernProtocol() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.negotiatedModern && c.initialized
}

// os/exec copies a child's output from background goroutines. Keep each
// process's buffer independent and safe to inspect while those copies finish.
type stdioOutputBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (b *stdioOutputBuffer) Write(p []byte) (int, error) {
	if b == nil {
		return len(p), nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.Write(p)
}

func (b *stdioOutputBuffer) String() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.String()
}

type stdioPendingCall struct {
	ID      int64
	Method  string
	Context context.Context
	Options *stdioCallOptions
	Result  chan stdioCallResult
}

type stdioCallResult struct {
	Response *stdioRPCResponse
	Error    error
}

type stdioCallOptions struct {
	ServerName  string
	ThreadID    string
	TurnID      string
	ItemID      string
	Roots       []MCPRoot
	Elicitation MCPElicitationHandler
	Progress    MCPProgressHandler
	// DiscoveryModel is the active model for hosted Apps tools/list metadata.
	DiscoveryModel string
	// Lease is the calling chat's server-side connection lease. It is opened
	// after initialization and tags the request with the host-owned id, so a
	// release can cancel exactly this chat's pending requests (Rust #57978).
	Lease *mcpChatLease
	// MetaForSession resolves dynamic per-session metadata (for example network
	// policy) for modern calls, including accepted tasks.
	MetaForSession func(capabilities json.RawMessage) (any, error)
	// OnTaskAccepted releases catalog/admission authority as soon as the
	// server returns a task handle.
	OnTaskAccepted func()
}

type stdioRPCResponse struct {
	JSONRPC   string           `json:"jsonrpc"`
	ID        int64            `json:"id,omitempty"`
	Result    *json.RawMessage `json:"result,omitempty"`
	Error     *stdioRPCError   `json:"error,omitempty"`
	idPresent bool
	idNumeric bool
}

type stdioRPCError struct {
	Code    int64           `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type stdioRPCEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func listMCPStdioInventory(config *ServerConfig) (*stdioInventory, error) {
	client := newMCPStdioClient(config)
	defer client.Close()
	return listMCPStdioInventoryWithClient(client)
}

func listMCPStdioInventoryWithClient(client *stdioClient) (*stdioInventory, error) {
	return listMCPStdioInventoryWithOptions(client, "", "", nil, false)
}

// listMCPStdioInventoryWithOptions lists one local server's catalog. When
// skipResourceTemplates is set the template listing is not requested and the
// reported template list stays empty (Rust #57861).
func listMCPStdioInventoryWithOptions(client *stdioClient, serverName string, threadID string, roots []MCPRoot, skipResourceTemplates bool) (*stdioInventory, error) {
	return listMCPStdioInventoryWithDetail(client, serverName, threadID, roots, true, skipResourceTemplates)
}

// listMCPStdioInventoryWithDetail lists one local server's catalog, optionally
// skipping the resource listings a ToolsAndAuthOnly status read does not need
// (Rust McpSnapshotDetail).
func listMCPStdioInventoryWithDetail(client *stdioClient, serverName string, threadID string, roots []MCPRoot, includeInventory bool, skipResourceTemplates bool) (*stdioInventory, error) {
	return listMCPStdioInventoryWithDetailAndModel(client, serverName, threadID, roots, includeInventory, skipResourceTemplates, "")
}

// listMCPStdioInventoryWithDetailAndModel carries the discovery model through
// the stdio tools/list path for parity with the HTTP transport.
func listMCPStdioInventoryWithDetailAndModel(client *stdioClient, serverName string, threadID string, roots []MCPRoot, includeInventory bool, skipResourceTemplates bool, discoveryModel string) (*stdioInventory, error) {
	result := &stdioInventory{}
	options := &stdioCallOptions{ServerName: serverName, ThreadID: threadID, Roots: roots, DiscoveryModel: discoveryModel}
	tools, toolListMeta, err := listMCPStdioTools(client, options)
	// Capabilities are captured during the initialization that the tools call
	// triggers, so read them after the attempt even when discovery failed.
	if client != nil {
		result.ServerCapabilities = client.serverCapabilitiesRaw()
		result.NegotiatedModern = client.negotiatedModernProtocol()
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
	if resources, err := listMCPStdioResources(client, options); err == nil {
		result.Resources = resources
	}
	if !skipResourceTemplates {
		if templates, err := listMCPStdioResourceTemplates(client, options); err == nil {
			result.ResourceTemplates = templates
		}
	}
	return result, nil
}

func listMCPStdioTools(client *stdioClient, options *stdioCallOptions) ([]MCPToolInfo, json.RawMessage, error) {
	return listMCPStdioToolsWithContext(context.Background(), client, options)
}

func listMCPStdioToolsWithContext(ctx context.Context, client *stdioClient, options *stdioCallOptions) ([]MCPToolInfo, json.RawMessage, error) {
	discoveryModel := ""
	if options != nil {
		discoveryModel = options.DiscoveryModel
	}
	if ctx == nil {
		ctx = context.Background()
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
		if client != nil && client.protocolModeSnapshot().usesModernMCPLifecycle() {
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

func listMCPStdioResources(client *stdioClient, options *stdioCallOptions) ([]MCPResource, error) {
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

func listMCPStdioResourceTemplates(client *stdioClient, options *stdioCallOptions) ([]MCPResourceTemplate, error) {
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

func callMCPStdioTool(config *ServerConfig, serverName string, threadID string, turnID string, itemID string, elicitation MCPElicitationHandler, progress MCPProgressHandler, tool string, arguments any, meta any) (*MCPToolCallResponse, error) {
	client := newMCPStdioClient(config)
	defer client.Close()
	return callMCPStdioToolWithClient(client, serverName, threadID, turnID, itemID, nil, elicitation, progress, tool, arguments, meta)
}

func callMCPStdioToolWithClient(client *stdioClient, serverName string, threadID string, turnID string, itemID string, roots []MCPRoot, elicitation MCPElicitationHandler, progress MCPProgressHandler, tool string, arguments any, meta any) (*MCPToolCallResponse, error) {
	return callMCPStdioToolWithLease(client, nil, serverName, threadID, turnID, itemID, roots, elicitation, progress, tool, arguments, meta)
}

// callMCPStdioToolWithLease tags the call with the chat's server-side lease.
// The host owns the lease metadata, so any caller-supplied value is replaced
// (Rust #57978).
func callMCPStdioToolWithLease(client *stdioClient, lease *mcpChatLease, serverName string, threadID string, turnID string, itemID string, roots []MCPRoot, elicitation MCPElicitationHandler, progress MCPProgressHandler, tool string, arguments any, meta any) (*MCPToolCallResponse, error) {
	return callMCPStdioToolWithLeaseAndTaskAccepted(client, lease, serverName, threadID, turnID, itemID, roots, elicitation, progress, tool, arguments, meta, nil)
}

func callMCPStdioToolWithLeaseAndTaskAccepted(client *stdioClient, lease *mcpChatLease, serverName string, threadID string, turnID string, itemID string, roots []MCPRoot, elicitation MCPElicitationHandler, progress MCPProgressHandler, tool string, arguments any, meta any, onTaskAccepted func()) (*MCPToolCallResponse, error) {
	params := mcpToolCallParams(client.config, tool, arguments, meta)
	var response MCPToolCallResponse
	if err := client.CallWithOptions(&stdioCallOptions{ServerName: serverName, ThreadID: threadID, TurnID: turnID, ItemID: itemID, Roots: roots, Elicitation: elicitation, Progress: progress, Lease: lease, OnTaskAccepted: onTaskAccepted}, "tools/call", params, &response); err != nil {
		return nil, withMCPRequestErrorCode(err)
	}
	return &response, nil
}

// mcpParamsWithConnectionLease attaches or replaces the host-owned lease id on
// a request that already carries `_meta`.
func mcpParamsWithConnectionLease(params any, leaseID string) any {
	values, ok := params.(map[string]any)
	if !ok || strings.TrimSpace(leaseID) == "" {
		return params
	}
	meta, _ := values["_meta"].(map[string]any)
	clone := cloneAnyMap(meta)
	if clone == nil {
		clone = map[string]any{}
	}
	clone[ConnectionLeaseMetaKey] = leaseID
	values["_meta"] = clone
	return values
}

func readMCPStdioResource(config *ServerConfig, serverName string, elicitation MCPElicitationHandler, progress MCPProgressHandler, params *MCPResourceReadParams) (*MCPResourceReadResponse, error) {
	client := newMCPStdioClient(config)
	defer client.Close()
	return readMCPStdioResourceWithClient(client, serverName, nil, elicitation, progress, params)
}

func readMCPStdioResourceWithClient(client *stdioClient, serverName string, roots []MCPRoot, elicitation MCPElicitationHandler, progress MCPProgressHandler, params *MCPResourceReadParams) (*MCPResourceReadResponse, error) {
	return readMCPStdioResourceWithLease(client, nil, serverName, roots, elicitation, progress, params)
}

// readMCPStdioResourceWithLease carries the chat's server-side lease id, which
// the host owns, on the resource-read request (Rust #57978).
func readMCPStdioResourceWithLease(client *stdioClient, lease *mcpChatLease, serverName string, roots []MCPRoot, elicitation MCPElicitationHandler, progress MCPProgressHandler, params *MCPResourceReadParams) (*MCPResourceReadResponse, error) {
	if params == nil || strings.TrimSpace(params.URI) == "" {
		return nil, invalidMCPRequest("server and uri are required")
	}
	threadID := ""
	if params != nil && params.ThreadID != nil {
		threadID = strings.TrimSpace(*params.ThreadID)
	}
	var response MCPResourceReadResponse
	if err := client.CallWithOptions(&stdioCallOptions{ServerName: serverName, ThreadID: threadID, Roots: roots, Elicitation: elicitation, Progress: progress, Lease: lease}, "resources/read", mcpResourceReadRequestParams(params), &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func newMCPStdioClient(config *ServerConfig) *stdioClient {
	return newMCPStdioClientWithOpenAIForm(config, false)
}

func newMCPStdioClientWithOpenAIForm(config *ServerConfig, openAIForm bool) *stdioClient {
	return newMCPStdioClientWithFeatures(config, openAIForm, false)
}

func newMCPStdioClientWithFeatures(config *ServerConfig, openAIForm bool, userVerification bool) *stdioClient {
	return newMCPStdioClientWithCapabilities(config, mcpClientFeatures{
		OpenAIForm:       openAIForm,
		UserVerification: userVerification,
	})
}

// newMCPStdioClientWithCapabilities builds a client that advertises exactly the
// capabilities projected for its server.
func newMCPStdioClientWithCapabilities(config *ServerConfig, features mcpClientFeatures) *stdioClient {
	cloned := cloneServerConfig(config)
	return &stdioClient{
		config:           &cloned,
		nextID:           1,
		openAIForm:       features.OpenAIForm,
		userVerification: features.UserVerification,
		networkPolicy:    features.NetworkPolicy,
		protocolMode:     cloned.ProtocolMode,
	}
}

// clientFeatures describes the capabilities this connection advertised.
func (c *stdioClient) clientFeatures() mcpClientFeatures {
	if c == nil {
		return mcpClientFeatures{}
	}
	return mcpClientFeatures{
		OpenAIForm:       c.openAIForm,
		AuthChange:       c.authChanges != nil,
		UserVerification: c.userVerification,
		NetworkPolicy:    c.networkPolicy,
	}
}

func (c *stdioClient) Call(method string, params any, out any) error {
	return c.CallWithOptions(nil, method, params, out)
}

func (c *stdioClient) CallWithOptions(options *stdioCallOptions, method string, params any, out any) error {
	return c.CallWithOptionsContext(context.Background(), options, method, params, out)
}

func (c *stdioClient) CallWithOptionsContext(ctx context.Context, options *stdioCallOptions, method string, params any, out any) error {
	if c == nil || c.config == nil {
		return errors.New("stdio MCP client is nil")
	}
	if strings.TrimSpace(c.config.Command) == "" {
		return errors.New("stdio MCP command is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if options != nil {
		ctx = contextWithMCPClientContextAndRoots(ctx, options.ThreadID, options.TurnID, options.ItemID, options.Roots)
	}
	if delegate := c.legacyDelegate(); delegate != nil {
		return delegate.CallWithOptionsContext(ctx, options, method, params, out)
	}
	// Rust keeps the startup handshake and the first tool request on separate
	// deadlines. A discovery fallback may legitimately spend its own startup
	// budget and then initialize a fresh helper; that must not leave the
	// subsequent request with an already-expired tool-call deadline.
	initBudget := newMCPCallBudget(c.startupBudget())
	initCtx, cancelInit := initBudget.context(ctx)
	err := c.ensureInitialized(initCtx, options)
	cancelInit()
	if err != nil {
		fallbackBudget := newMCPCallBudget(c.startupBudget())
		fallbackCtx, cancelFallback := fallbackBudget.context(ctx)
		fallback := c.tryLegacyFallback(fallbackCtx, options, err)
		cancelFallback()
		if fallback != nil {
			return fallback.CallWithOptionsContext(ctx, options, method, params, out)
		}
		return err
	}
	// Rust #57196: the request budget starts after initialization and pauses
	// only while this chat awaits user input.
	budget := newMCPCallBudget(c.callTimeout())
	stderr := c.currentStderr()
	baseParams := params
	requestParams := params
	continuation := &mcpContinuationState{}
	serverName := serverNameFromStdioOptions(options)
	elicitation := elicitationFromStdioOptions(options)
	taskNegotiated := shouldDetachHTTPTaskCall(method, c.protocolModeSnapshot()) && mcpServerSupportsTasks(c.serverCapabilitiesRaw())
	callFeatures := c.clientFeatures()
	var taskCaps any
	rawTaskMeta := any(nil)
	if taskNegotiated {
		callFeatures = mcpClientFeaturesWithTasks(callFeatures, true)
		// Resolve per-session metadata once so task follow-ups retain the same
		// caller metadata as the accepted tools/call.
		if options != nil && options.MetaForSession != nil {
			resolved, metaErr := options.MetaForSession(c.serverCapabilitiesRaw())
			if metaErr != nil {
				return metaErr
			}
			baseParams = mcpParamsWithReplacedMeta(baseParams, resolved)
			requestParams = baseParams
			rawTaskMeta = resolved
		} else {
			rawTaskMeta = requestParamsMeta(baseParams)
		}
		taskCaps = mcpParamsWithTasksClientCapabilities(baseParams, c.clientFeatures())
		_ = taskCaps
	}
	for round := 0; ; round++ {
		if c.isClosed() {
			return io.ErrClosedPipe
		}
		requestCtx, cancelRequest := budget.context(ctx)
		attemptParams := requestParams
		if taskNegotiated && round == 0 {
			attemptParams = mcpParamsWithTasksClientCapabilities(attemptParams, c.clientFeatures())
		}
		prepared := mcpParamsWithProtocolMetadataForFeatures(attemptParams, c.protocolModeSnapshot(), callFeatures)
		if taskNegotiated && c.protocolModeSnapshot() == MCPProtocol20260728 {
			prepared = mcpParamsWithTasksClientCapabilities(prepared, c.clientFeatures())
			prepared = mcpParamsWithProtocolMetadataForFeatures(prepared, c.protocolModeSnapshot(), callFeatures)
		}
		if options != nil && options.Lease != nil && mcpMethodUsesConnectionLease(method) {
			leaseID, leaseErr := options.Lease.ensureOpen(c)
			if leaseErr != nil {
				cancelRequest()
				return decorateMCPStdioError(leaseErr, stderr)
			}
			prepared = mcpParamsWithConnectionLease(prepared, leaseID)
		}
		response, err := c.doRequestWithFeatures(requestCtx, options, method, prepared, callFeatures)
		cancelRequest()
		if err != nil {
			return decorateMCPStdioError(err, stderr)
		}
		if response.Error != nil {
			return newMCPRemoteError(method, response.Error)
		}
		if c.protocolModeSnapshot() == MCPProtocol20260728 {
			// The caller's own timeout is paused while the user answers, so the
			// waiting time is not charged to the request (Rust #57196).
			inputStarted := time.Now()
			nextParams, inputRequired, err := nextMCP2026RequestParams(ctx, serverName, elicitation, callFeatures, continuation, baseParams, response.Result)
			if err != nil {
				return err
			}
			if inputRequired {
				budget.pause(time.Since(inputStarted))
				if round >= maxMCPInputRequiredRounds {
					return fmt.Errorf("MCP %s exceeded %d input-required rounds", method, maxMCPInputRequiredRounds)
				}
				requestParams = nextParams
				continue
			}
		}
		if taskNegotiated && response.Result != nil {
			if task, taskErr := decodeMCPCreateTaskResult(*response.Result); taskErr == nil {
				driver := newMCPTaskDriver(ctx, nil, task)
				driver.stdio = c
				driver.requestTimeout = c.taskRequestTimeout()
				driver.features = callFeatures
				driver.meta = rawTaskMeta
				driver.metaForSession = nil
				endTask := func() {}
				if options != nil {
					driver.serverName = options.ServerName
					driver.threadID = options.ThreadID
					driver.turnID = options.TurnID
					driver.itemID = options.ItemID
					driver.roots = cloneMCPRoots(options.Roots)
					driver.elicitation = options.Elicitation
					driver.progress = options.Progress
					driver.progressState.handler = options.Progress
					driver.lease = options.Lease
					endTask = options.Lease.beginTask()
				}
				if options != nil && options.OnTaskAccepted != nil {
					options.OnTaskAccepted()
				}
				completed, finishErr := driver.finish()
				endTask()
				if finishErr != nil {
					return finishErr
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
		}
		if out == nil || response.Result == nil {
			return nil
		}
		if method == "tools/call" {
			if _, ok := out.(*MCPToolCallResponse); ok {
				return decodeMCPToolCallResultBytes(*response.Result, out)
			}
		}
		return json.Unmarshal(*response.Result, out)
	}
}

func requestParamsMeta(params any) any {
	object, err := mcpParamsObject(params)
	if err != nil {
		return nil
	}
	return cloneJSONValue(object["_meta"])
}

// mcpCallBudget hands out a per-attempt deadline while excluding time a call
// spent waiting for the user's input (Rust #57196).
type mcpCallBudget struct {
	timeout time.Duration
	started time.Time
	paused  time.Duration
}

func newMCPCallBudget(timeout time.Duration) *mcpCallBudget {
	return &mcpCallBudget{timeout: timeout, started: time.Now()}
}

func (b *mcpCallBudget) context(parent context.Context) (context.Context, context.CancelFunc) {
	if b == nil {
		return context.WithCancel(parent)
	}
	remaining := b.timeout - time.Since(b.started) + b.paused
	if remaining <= 0 {
		remaining = time.Nanosecond
	}
	return context.WithTimeout(parent, remaining)
}

func (b *mcpCallBudget) pause(elapsed time.Duration) {
	if b == nil || elapsed <= 0 {
		return
	}
	b.paused += elapsed
}

func (c *stdioClient) doRequest(ctx context.Context, options *stdioCallOptions, method string, params any) (*stdioRPCResponse, error) {
	// Leases cover chat-scoped work only: catalog and lifecycle requests stay
	// independent of any one chat (Rust #57978).
	if options != nil && options.Lease != nil && mcpMethodUsesConnectionLease(method) {
		leaseID, err := options.Lease.ensureOpen(c)
		if err != nil {
			return nil, err
		}
		params = mcpParamsWithConnectionLease(params, leaseID)
	}
	params = mcpParamsWithProtocolMetadataForFeatures(params, c.protocolModeSnapshot(), c.clientFeatures())
	return c.doRequestWithFeatures(ctx, options, method, params, mcpClientFeatures{})
}

// doRequestWithFeatures sends an already-prepared request. The normal path uses
// clientFeatures(); task calls pass the tasks-augmented set so modern protocol
// metadata does not erase io.modelcontextprotocol/tasks.
func (c *stdioClient) doRequestWithFeatures(ctx context.Context, options *stdioCallOptions, method string, params any, features mcpClientFeatures) (*stdioRPCResponse, error) {
	_ = features
	transport := c.currentTransport()
	id := c.nextRequestID()
	pending := &stdioPendingCall{
		ID:      id,
		Method:  method,
		Context: ctx,
		Options: cloneStdioCallOptions(options),
		Result:  make(chan stdioCallResult, 1),
	}
	c.registerPending(pending)
	if err := c.writeFrame(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}); err != nil {
		c.unregisterPending(id)
		c.failTransportFor(transport, err)
		return nil, err
	}
	select {
	case result := <-pending.Result:
		if result.Error != nil {
			return nil, result.Error
		}
		if result.Response == nil {
			return nil, io.ErrUnexpectedEOF
		}
		return result.Response, nil
	case <-ctx.Done():
		c.unregisterPending(id)
		if c.isInitialized() {
			// A ready (possibly shared) connection keeps serving other callers;
			// only this request is cancelled (Rust #57196).
			c.cancelRemoteRequest(transport, id, ctx.Err())
			return nil, ctx.Err()
		}
		c.failTransportFor(transport, ctx.Err())
		return nil, ctx.Err()
	}
}

// cancelRemoteRequest asks the server to stop work for one request without
// disturbing the connection. A failed write still tears the transport down.
func (c *stdioClient) cancelRemoteRequest(owner *stdioTransport, id int64, reason error) {
	message := "cancelled"
	if reason != nil {
		message = reason.Error()
	}
	err := c.writeFrame(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/cancelled",
		"params": map[string]any{
			"requestId": id,
			"reason":    message,
		},
	})
	if err != nil {
		c.failTransportFor(owner, err)
	}
}

// supportsConnectionLease reports whether the helper negotiated the per-chat
// connection-lease extension (Rust #57978). Catalog requests do not need it.
func (c *stdioClient) supportsConnectionLease() bool {
	if c == nil {
		return false
	}
	capabilities := c.serverCapabilitiesRaw()
	if len(capabilities) == 0 {
		return false
	}
	var parsed struct {
		Extensions map[string]json.RawMessage `json:"extensions"`
	}
	if json.Unmarshal(capabilities, &parsed) != nil {
		return false
	}
	_, ok := parsed.Extensions[ConnectionLeaseCapability]
	return ok
}

// openConnectionLease registers this chat as a logical owner of the shared
// helper. A bounded wait keeps a wedged helper from stalling startup.
func (c *stdioClient) openConnectionLease(leaseID string) error {
	if c == nil || strings.TrimSpace(leaseID) == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), connectionLeaseTimeout)
	defer cancel()
	if err := c.CallWithOptionsContext(ctx, &stdioCallOptions{}, "codex/connection/open", map[string]any{"leaseId": leaseID}, nil); err != nil {
		return fmt.Errorf("open MCP connection lease: %w", err)
	}
	return nil
}

// releaseConnectionLease cancels this chat's pending requests before writing
// the release. MCP cancellation has no acknowledgement: the helper owns any
// handler still winding down once it receives both writes in this order.
func (c *stdioClient) releaseConnectionLease(leaseID string, lease *mcpChatLease) error {
	if c == nil || strings.TrimSpace(leaseID) == "" {
		return nil
	}
	if lease != nil {
		lease.cancel()
	}
	c.cancelPendingForLease(leaseID)
	if lease != nil {
		waitCtx, waitCancel := context.WithTimeout(context.Background(), connectionLeaseTimeout)
		waitErr := lease.waitTasks(waitCtx)
		waitCancel()
		if waitErr != nil {
			return fmt.Errorf("wait for MCP task cancellation: %w", waitErr)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), connectionLeaseTimeout)
	defer cancel()
	if err := c.CallWithOptionsContext(ctx, &stdioCallOptions{}, "codex/connection/release", map[string]any{"leaseId": leaseID}, nil); err != nil {
		return fmt.Errorf("release MCP connection lease: %w", err)
	}
	return nil
}

// cancelPendingForLease writes cancellations for the chat's in-flight requests
// only, so releasing one lease never disturbs another chat.
func (c *stdioClient) cancelPendingForLease(leaseID string) {
	if c == nil || strings.TrimSpace(leaseID) == "" {
		return
	}
	c.mu.Lock()
	owner := c.transport
	order := append([]int64(nil), c.pendingOrder...)
	released := make([]*stdioPendingCall, 0, len(order))
	for _, id := range order {
		call := c.pending[id]
		if call != nil && call.Method != "tasks/cancel" && call.Options != nil && call.Options.Lease != nil && call.Options.Lease.ID() == leaseID {
			released = append(released, c.removePendingLocked(id))
		}
	}
	c.mu.Unlock()
	for _, call := range released {
		if call == nil {
			continue
		}
		c.cancelRemoteRequest(owner, call.ID, errMCPConnectionLeaseReleased)
		select {
		case call.Result <- stdioCallResult{Error: errMCPConnectionLeaseReleased}:
		default:
		}
	}
}

// mcpMethodUsesConnectionLease reports whether a request carries chat scope.
func mcpMethodUsesConnectionLease(method string) bool {
	return method == "tools/call" || method == "resources/read"
}

// errMCPConnectionLeaseReleased fails this chat's in-flight requests locally
// after their cancellations are written, so a release never waits on a helper
// that has already dropped the lease (Rust's RequestScope::cancel_and_wait).
var errMCPConnectionLeaseReleased = errors.New("MCP connection lease released")

func isMCPRemoteError(err error) bool {
	var remoteErr *MCPRemoteError
	return errors.As(err, &remoteErr)
}

// taskRequestTimeout is the follow-up request budget for an accepted task.
// Rust uses the configured tool timeout as the per-follow-up bound; the
// caller's own context deadline remains separate and covers the whole wait.
func (c *stdioClient) taskRequestTimeout() time.Duration {
	if c != nil && c.config != nil && c.config.ToolTimeout > 0 {
		return c.config.ToolTimeout
	}
	return defaultMCPToolTimeout
}

func (c *stdioClient) ensureInitialized(ctx context.Context, options *stdioCallOptions) error {
	for {
		c.mu.Lock()
		if c.started && c.initialized && c.transport != nil && c.stdin != nil && c.reader != nil {
			c.mu.Unlock()
			return nil
		}
		if c.initializing {
			done := c.initDone
			c.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		initDone := make(chan struct{})
		c.initializing = true
		c.initDone = initDone
		c.initErr = nil
		c.mu.Unlock()
		err := c.startAndInitialize(ctx, options)
		c.mu.Lock()
		closeInit := c.initDone == initDone
		if closeInit {
			c.initErr = err
			c.initializing = false
			c.initDone = nil
		}
		c.mu.Unlock()
		if closeInit {
			close(initDone)
		}
		return err
	}
}

// discoveryTags returns the session-level protocol discovery tags captured for
// this server before overrides (Rust #68038).
func (c *stdioClient) discoveryTags() *ProtocolDiscoveryTags {
	if c == nil || c.config == nil {
		return nil
	}
	return c.config.DiscoveryTags
}

func (c *stdioClient) startAndInitialize(ctx context.Context, options *stdioCallOptions) (err error) {
	started := time.Now()
	negotiatedModern := false
	var configuredMode MCPProtocolMode
	defer func() {
		outcome := "failure"
		if err == nil {
			if negotiatedModern {
				outcome = "modern"
			} else {
				outcome = "legacy"
			}
		}
		recordProtocolDiscoveryMetrics(mcpProtocolDiscoveryModeLabel(configuredMode), outcome, time.Since(started), c.discoveryTags())
	}()
	defer func() {
		// Start auth-change notifications only after initialization succeeds so
		// an opted-in server receives the current revisions (Rust #43428).
		if err == nil {
			c.startMCPAuthChangeWatcher()
		}
	}()
	protocolMode, launchEnv, _, err := mcpStdioLaunchConfig(c.config)
	if err != nil {
		return err
	}
	configuredMode = protocolMode
	if err := c.startProcess(protocolMode, launchEnv, modernMCPMessageLimit(protocolMode)); err != nil {
		return err
	}
	stderr := c.currentStderr()
	discoveryFellBack := false
	var discoveryErr error
	if protocolMode.usesModernMCPLifecycle() {
		response, discoverErr := c.discoverModernProtocol(ctx, options)
		switch {
		case discoverErr == nil:
			c.finishModernInitialization(response)
			negotiatedModern = true
			return nil
		case isMCPAuthenticationFailure(discoverErr):
			// Authentication failures are reported as such; neither the legacy
			// handshake nor a fresh helper can recover them (Rust #57210).
			_ = c.Close()
			return decorateMCPStdioError(discoverErr, stderr)
		case isMCPDiscoveryFallbackError(discoverErr):
			// A well-behaved legacy helper answers the fallback initialize on the
			// same pipe, so the working helper is kept (Rust #57210).
			discoveryFellBack = true
			discoveryErr = discoverErr
			c.mu.Lock()
			c.protocolMode = MCPProtocolLegacy
			c.mu.Unlock()
		case shouldRestartLegacyHandshake(discoverErr):
			// Failed or silent discovery leaves the helper unusable; only a fresh
			// process can run the legacy handshake.
			return c.restartLegacyHandshake(ctx, options, launchEnv)
		default:
			_ = c.Close()
			return decorateMCPStdioError(discoverErr, stderr)
		}
	}

	initErr := c.initializeLegacyHandshake(ctx, options)
	if initErr != nil && discoveryFellBack && shouldRestartLegacyHandshake(initErr) {
		// The legacy helper rejected the in-place initialize because discovery
		// already consumed its first request.
		fallbackErr := c.restartLegacyHandshake(ctx, options, launchEnv)
		if fallbackErr != nil {
			return &mcpLegacyFallbackError{Discovery: discoveryErr, Fallback: fallbackErr}
		}
		return nil
	}
	if initErr != nil {
		_ = c.Close()
		initErr = decorateMCPStdioError(initErr, stderr)
		if discoveryFellBack {
			return &mcpLegacyFallbackError{Discovery: discoveryErr, Fallback: initErr}
		}
		return initErr
	}
	return nil
}

// startProcess launches the local helper and installs its transport state. The
// framing limit is chosen by the launch policy, so a restarted legacy handshake
// keeps the bounded framing of the original discovery attempt.
func (c *stdioClient) startProcess(protocolMode MCPProtocolMode, launchEnv map[string]string, messageLimit int64) error {
	if socket := c.config.parentMCPSocket; socket != nil {
		return c.startParentSocket(socket, protocolMode, messageLimit)
	}
	// Rust create_env_for_mcp_server: a local stdio server receives only the
	// default variables, the config's env_vars, the custom CA settings, and the
	// explicit env overrides - never the whole parent environment.
	childEnv, err := createEnvForMCPServer(launchEnv, c.config.EnvVars)
	if err != nil {
		return err
	}
	command := resolveMCPStdioCommand(c.config.Command, childEnv)
	cmd := newMCPStdioCommand(command, c.config.Args...)
	preserveMCPStdioArgv0(cmd, c.config.Command, command)
	// Rust #43870: an escaped descendant can keep the stderr pipe open after the
	// server exits. Drain queued diagnostics briefly, then let Wait close the
	// pipes so descriptors are released.
	cmd.WaitDelay = mcpStdioStderrDrainGrace
	if cwd := strings.TrimSpace(c.config.CWD); cwd != "" {
		cmd.Dir = cwd
	}
	// A non-nil empty slice clears the environment; a nil slice would inherit it.
	cmd.Env = append([]string{}, envPairs(childEnv)...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr := &stdioOutputBuffer{}
	cmd.Stderr = stderr
	c.mu.Lock()
	process, err := startMCPStdioProcess(cmd)
	if err != nil {
		c.mu.Unlock()
		return err
	}
	c.transport = &stdioTransport{cmd: cmd}
	c.process = process
	c.stdin = stdin
	c.reader = bufio.NewReader(stdout)
	c.stderr = stderr
	c.started = true
	c.initialized = false
	c.negotiatedModern = false
	c.startupInputReceived = false
	c.capabilitiesMu.Lock()
	c.serverCapabilities = nil
	c.capabilitiesMu.Unlock()
	c.protocolMode = protocolMode
	c.messageLimit = messageLimit
	c.pending = map[int64]*stdioPendingCall{}
	c.pendingOrder = nil
	c.connectionClosed = make(chan struct{})
	// Cancellation state belongs to one connection attempt (Rust #44238).
	c.elicitationCancellations.reset()
	c.mu.Unlock()
	go c.readLoop(c.transport, stdout)
	return nil
}

// startParentSocket connects to a launcher-hosted server instead of spawning
// the declared command. The stdio wire protocol runs over the socket, and the
// declaration still governs policy because the client is built from it.
func (c *stdioClient) startParentSocket(socket *parentSocket, protocolMode MCPProtocolMode, messageLimit int64) error {
	conn, err := socket.connect()
	if err != nil {
		return err
	}
	transport := &stdioTransport{conn: conn}
	c.mu.Lock()
	c.transport = transport
	c.process = nil
	c.stdin = conn
	c.reader = bufio.NewReader(conn)
	c.stderr = nil
	c.started = true
	c.initialized = false
	// A launcher connection is not a discoverable local helper launch.
	c.negotiatedModern = false
	c.startupInputReceived = false
	c.capabilitiesMu.Lock()
	c.serverCapabilities = nil
	c.capabilitiesMu.Unlock()
	c.protocolMode = protocolMode
	c.messageLimit = messageLimit
	c.pending = map[int64]*stdioPendingCall{}
	c.pendingOrder = nil
	c.connectionClosed = make(chan struct{})
	c.elicitationCancellations.reset()
	c.mu.Unlock()
	go c.readLoop(transport, conn)
	return nil
}

// discoverModernProtocol probes `server/discover` with the probe budget Rust
// reserves so a fresh handshake can still run afterwards.
func (c *stdioClient) discoverModernProtocol(ctx context.Context, options *stdioCallOptions) (*stdioRPCResponse, error) {
	probeCtx, cancel := context.WithTimeout(ctx, mcpDiscoveryProbeTimeout(c.startupBudget()))
	defer cancel()
	response, err := c.doRequest(probeCtx, options, "server/discover", map[string]any{})
	if err != nil {
		return nil, err
	}
	if response != nil && response.Error != nil {
		return nil, classifyMCPDiscoveryRPCError(response.Error)
	}
	if toolText, isToolError, isToolResult := mcpDiscoveryToolResult(response.Result); isToolResult {
		if isToolError {
			// Rust #65734: some legacy helpers reject the pre-initialize probe
			// with an error tool result, so the same pipe can run the legacy
			// initialize instead of failing the handshake.
			return nil, errMCPModernProtocolUnsupported
		}
		// A successful tool result is not a discovery reply at all: report the
		// helper's own text instead of falling back as if it had answered.
		if toolText == "" {
			toolText = "empty tool result"
		}
		return nil, fmt.Errorf("MCP server/discover probe returned a tool result: %s", toolText)
	}
	if isEmptyMCPDiscoveryResult(response.Result) {
		// Rust #62552: some legacy helpers answer unknown methods with {}. Treat
		// that as an unsupported method so the same pipe can run the legacy
		// initialize instead of failing the whole handshake.
		return nil, errMCPModernProtocolUnsupported
	}
	if err := validateMCPModernDiscovery(response.Result); err != nil {
		if isMCPLegacyInitializeResult(response.Result) {
			// A helper that treats its first request as initialize has already
			// spent its startup budget.
			return nil, errMCPModernProtocolUnsupported
		}
		return nil, err
	}
	return response, nil
}

func (c *stdioClient) finishModernInitialization(response *stdioRPCResponse) {
	c.supportsSandboxStateMetaCapability = checkSandboxStateMetaCapability(response.Result)
	c.mu.Lock()
	c.protocolMode = MCPProtocol20260728
	c.negotiatedModern = true
	c.initialized = true
	c.capabilitiesMu.Lock()
	c.serverCapabilities = mcpServerCapabilitiesFromInitializeResult(response.Result)
	c.capabilitiesMu.Unlock()
	c.mu.Unlock()
}

func (c *stdioClient) initializeLegacyHandshake(ctx context.Context, options *stdioCallOptions) error {
	response, err := c.doRequest(ctx, options, "initialize", mcpClientInitializeParamsForFeatures(c.clientFeatures()))
	if err != nil {
		return err
	}
	if response != nil && response.Error != nil {
		return newMCPRemoteError("initialize", response.Error)
	}
	c.supportsSandboxStateMetaCapability = checkSandboxStateMetaCapability(response.Result)
	if err := c.writeFrame(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
		"params":  map[string]any{},
	}); err != nil {
		return err
	}
	c.mu.Lock()
	c.initialized = true
	c.capabilitiesMu.Lock()
	c.serverCapabilities = mcpServerCapabilitiesFromInitializeResult(response.Result)
	c.capabilitiesMu.Unlock()
	c.mu.Unlock()
	return nil
}

// restartLegacyHandshake replaces a helper whose discovery attempt could not be
// completed, waiting for the previous process to release its resources before
// starting the legacy handshake (Rust #57210).
func (c *stdioClient) restartLegacyHandshake(ctx context.Context, options *stdioCallOptions, launchEnv map[string]string) error {
	c.stopProcessForRestart()
	if err := c.startProcess(MCPProtocolLegacy, launchEnv, c.messageLimitSnapshot()); err != nil {
		_ = c.Close()
		return err
	}
	stderr := c.currentStderr()
	// Rust #62552: a legacy restart gets the configured startup timeout again
	// instead of the remainder of the discovery attempt, so a helper that needs
	// longer than the discovery watchdog still initializes.
	retryCtx, cancelRetry := c.freshStartupContext(ctx)
	defer cancelRetry()
	if err := c.initializeLegacyHandshake(retryCtx, options); err != nil {
		_ = c.Close()
		return decorateMCPStdioError(err, stderr)
	}
	return nil
}

// freshStartupContext bounds a legacy restart with the configured startup
// timeout while still following the caller's cancellation (Rust #62552 gives
// the legacy retry a fresh timeout).
func (c *stdioClient) freshStartupContext(parent context.Context) (context.Context, context.CancelFunc) {
	limit := c.startupBudget()
	ctx, cancelTimeout := context.WithTimeout(context.WithoutCancel(parent), limit)
	// The parent's own deadline is what the retry replaces; an explicit
	// cancellation still aborts it.
	stop := context.AfterFunc(parent, func() {
		if errors.Is(parent.Err(), context.Canceled) {
			cancelTimeout()
		}
	})
	return ctx, func() {
		stop()
		cancelTimeout()
	}
}

// startupBudget reports the configured startup budget for this server. Rust's
// rmcp-client uses a 30 second default when the server config omits one.
func (c *stdioClient) startupBudget() time.Duration {
	if c != nil && c.config != nil && c.config.StartupTimeout > 0 {
		return c.config.StartupTimeout
	}
	return defaultMCPStartupTimeout
}

// stopProcessForRestart tears down only the current helper so this client can
// start its replacement.
func (c *stdioClient) stopProcessForRestart() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.stopAuthChangeWatcherLocked()
	transport := c.transport
	process := c.process
	stdin := c.stdin
	c.transport = nil
	c.process = nil
	c.stdin = nil
	c.reader = nil
	c.stderr = nil
	c.started = false
	c.initialized = false
	c.mu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
	if transport != nil && transport.conn != nil {
		_ = transport.conn.Close()
	}
	cmd := transport.command()
	if cmd != nil && cmd.Process != nil {
		if process != nil {
			process.terminate(cmd)
		} else {
			_ = cmd.Process.Kill()
		}
		_ = waitMCPStdioCommand(cmd)
	}
	if process != nil {
		process.release()
	}
}

// mcpDiscoveryProbeTimeout mirrors Rust's local stdio discovery budget: three
// seconds clamped between half and three quarters of the startup timeout, so a
// fresh legacy handshake still has time to run.
func mcpDiscoveryProbeTimeout(limit time.Duration) time.Duration {
	const preferred = 3 * time.Second
	if limit <= 0 {
		return preferred
	}
	lower := limit / 2
	upper := limit - limit/4
	if preferred < lower {
		return lower
	}
	if preferred > upper {
		return upper
	}
	return preferred
}

// shouldRestartLegacyHandshake reports whether a discovery or fallback failure
// left the helper unusable. Authentication failures never restart: a second
// process cannot fix them, and callers must see the auth error (Rust #57210).
func shouldRestartLegacyHandshake(err error) bool {
	if err == nil || isMCPAuthenticationFailure(err) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe) {
		return true
	}
	// Rust's LegacyFallbackFailed arm restarts the helper when the fallback
	// initialize fails with a broken pipe or connection reset (a helper that
	// already exited while the client was writing). Windows surfaces that as
	// ERROR_NO_DATA/ERROR_BROKEN_PIPE instead of Go's io.ErrClosedPipe.
	if isMCPClosedTransportError(err) {
		return true
	}
	if errors.Is(err, errMCPModernProtocolUnsupported) {
		return false
	}
	var remoteErr *MCPRemoteError
	return errors.As(err, &remoteErr) && remoteErr.Code != 0
}

// isMCPAuthenticationFailure recognizes failures that must not be retried
// against a fresh helper.
func isMCPAuthenticationFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errMCPAuthenticationRequired) || mcpErrAuthenticationRequired(err) {
		return true
	}
	var remoteErr *MCPRemoteError
	return errors.As(err, &remoteErr) && (remoteErr.Code == 401 || remoteErr.Code == 407)
}

func resolveMCPStdioCommand(command string, env map[string]string) string {
	command = strings.TrimSpace(command)
	if command == "" || hasPathSeparator(command) {
		return command
	}
	if runtime.GOOS != "windows" {
		return resolveBareCommandInChildPath(command, env)
	}
	if filepath.Ext(command) != "" {
		return command
	}
	pathValue := ""
	if env != nil {
		pathValue = firstNonEmptyMCP(env["PATH"], env["Path"], env["path"])
	}
	if pathValue == "" {
		pathValue = os.Getenv("PATH")
	}
	for _, dir := range filepath.SplitList(pathValue) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		for _, ext := range []string{".exe", ".cmd", ".bat", ".com"} {
			candidate := filepath.Join(dir, command+ext)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate
			}
		}
	}
	return command
}

// resolveBareCommandInChildPath mirrors Rust #42192's macOS PATH search: a bare
// command is looked up in the child's configured PATH rather than the parent's,
// an empty entry means the current directory, and an unset PATH uses Apple's
// default. A failed search keeps the bare spelling so the regular launcher and
// its error behavior remain unchanged.
func resolveBareCommandInChildPath(command string, env map[string]string) string {
	pathValue := "/usr/bin:/bin"
	if env != nil {
		if value := firstNonEmptyMCP(env["PATH"], env["Path"], env["path"]); value != "" {
			pathValue = value
		}
	}
	for _, dir := range filepath.SplitList(pathValue) {
		if dir == "" {
			dir = "."
		}
		candidate := filepath.Join(dir, command)
		info, err := os.Stat(candidate)
		if err != nil || !isExecutableMCPCandidate(info) {
			continue
		}
		return candidate
	}
	return command
}

// isExecutableMCPCandidate reports whether a PATH candidate can be executed.
// Windows has no execute bit, so every regular file is a candidate there.
func isExecutableMCPCandidate(info os.FileInfo) bool {
	if info == nil || info.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode().Perm()&0o111 != 0
}

// preserveMCPStdioArgv0 keeps the configured spelling as argv[0] when a bare
// command was resolved to an executor path (Rust #42192 preserves argv[0] and
// script spelling). Windows builds the command line for a batch shim itself, so
// only the POSIX launcher rewrites argv[0].
func preserveMCPStdioArgv0(cmd *exec.Cmd, configured string, resolved string) {
	if runtime.GOOS == "windows" || cmd == nil || len(cmd.Args) == 0 {
		return
	}
	configured = strings.TrimSpace(configured)
	if configured == "" || configured == resolved {
		return
	}
	cmd.Args[0] = configured
}

func hasPathSeparator(value string) bool {
	return strings.ContainsAny(value, `/\`)
}

// callTimeout reports the per-tool-call budget. It intentionally does not fall
// back to StartupTimeout: Rust keeps those two deadlines independent and uses
// a 300 second default tool timeout.
func (c *stdioClient) callTimeout() time.Duration {
	if c != nil && c.config != nil && c.config.ToolTimeout > 0 {
		return c.config.ToolTimeout
	}
	return defaultMCPToolTimeout
}

// serverCapabilitiesRaw returns the advertised capabilities captured during
// initialization (Rust #44826), or nil when unavailable.
func (c *stdioClient) serverCapabilitiesRaw() json.RawMessage {
	if c == nil {
		return nil
	}
	if delegate := c.legacyDelegate(); delegate != nil {
		return delegate.serverCapabilitiesRaw()
	}
	c.capabilitiesMu.Lock()
	defer c.capabilitiesMu.Unlock()
	return cloneMCPRawMessage(c.serverCapabilities)
}

func (c *stdioClient) currentStderr() *stdioOutputBuffer {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stderr
}

func (c *stdioClient) currentTransport() *stdioTransport {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.transport
}

func (c *stdioClient) isCurrentTransport(transport *stdioTransport) bool {
	if c == nil || transport == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.transport == transport
}

func (c *stdioClient) readLoop(transport *stdioTransport, reader io.Reader) {
	buffered := bufio.NewReader(reader)
	for {
		maxBytes := c.messageLimitSnapshot()
		data, oversized, err := readMCPStdioFrame(buffered, maxBytes)
		if err != nil {
			c.failTransportFor(transport, err)
			return
		}
		if !c.isCurrentTransport(transport) {
			return
		}
		if oversized != nil {
			// Rust #70628: fail only the call whose reply exceeded the limit.
			errorLine, recoverErr := oversized.intoErrorLine(maxBytes)
			if recoverErr != nil {
				slog.Warn("cannot recover oversized MCP reply; closing transport", "error", recoverErr)
				c.failTransportFor(transport, recoverErr)
				return
			}
			data = errorLine
		}
		if err := c.handleReadFrame(data); err != nil {
			c.failTransportFor(transport, err)
			return
		}
	}
}

func (c *stdioClient) handleReadFrame(data []byte) error {
	var envelope stdioRPCEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	if strings.TrimSpace(envelope.Method) != "" {
		pending := c.activePendingCall()
		ctx, serverName, elicitation, progress := pendingStdioHandlers(pending)
		if len(envelope.ID) == 0 {
			return c.handleClientNotification(ctx, serverName, progress, envelope.Method, envelope.Params)
		}
		if isMCPElicitationMethod(envelope.Method) {
			// Handle elicitations off the read loop so a server
			// `notifications/cancelled` frame still reaches the pending
			// elicitation instead of waiting behind it (Rust #44238).
			c.dispatchElicitationRequest(ctx, serverName, elicitation, envelope.Method, envelope.ID, envelope.Params)
			return nil
		}
		result, rpcErr := mcpClientRequestResult(ctx, serverName, elicitation, envelope.Method, envelope.ID, envelope.Params)
		response := map[string]any{
			"jsonrpc": "2.0",
			"id":      envelope.ID,
		}
		if rpcErr != nil {
			response["error"] = rpcErr
		} else {
			response["result"] = result
		}
		return c.writeFrame(response)
	}
	var response stdioRPCResponse
	if err := json.Unmarshal(data, &response); err != nil {
		return err
	}
	if !response.idPresent || !response.idNumeric {
		return nil
	}
	c.deliverResponse(&response)
	return nil
}

// handleClientNotification routes server notifications, remembering
// cancellations that belong to an elicitation before delegating to the shared
// progress handler.
func (c *stdioClient) handleClientNotification(ctx context.Context, serverName string, progress MCPProgressHandler, method string, params json.RawMessage) error {
	// Rust #54656: count a tools/list_changed notification in transport order,
	// before this read loop can deliver any later response.
	recordMCPToolListChangedNotification(&c.toolListChanges, method)
	if strings.TrimSpace(method) == "notifications/cancelled" {

		if id := mcpCancelledNotificationRequestID(params); len(id) > 0 {
			c.elicitationCancellations.remember(id)
		}
		return nil
	}
	return handleMCPClientNotification(ctx, serverName, progress, method, params)
}

// toolsListRevision reports this connection's tool catalog invalidation
// sequence (Rust #54656).
func (c *stdioClient) toolsListRevision() uint64 {
	if c == nil {
		return 0
	}
	if delegate := c.legacyDelegate(); delegate != nil {
		return delegate.toolsListRevision()
	}
	return c.toolListChanges.current()
}

// dispatchElicitationRequest answers a server elicitation on its own goroutine
// so the read loop can keep observing cancellation notifications.
func (c *stdioClient) dispatchElicitationRequest(ctx context.Context, serverName string, elicitation MCPElicitationHandler, method string, id json.RawMessage, params json.RawMessage) {
	if !c.isInitialized() {
		// Client input during startup binds this helper to the chat that
		// answered it, so it must stay private (Rust #57211).
		c.mu.Lock()
		c.startupInputReceived = true
		c.mu.Unlock()
	}
	transport := c.currentTransport()
	requestID := append(json.RawMessage(nil), id...)
	go func() {
		result := c.elicitationRequestResult(ctx, serverName, elicitation, method, requestID, params)
		if err := c.writeFrame(map[string]any{
			"jsonrpc": "2.0",
			"id":      requestID,
			"result":  result,
		}); err != nil {
			c.failTransportFor(transport, err)
		}
	}()
}

// elicitationRequestResult returns `cancel` when the elicitation was cancelled
// by its client (ctx) or by a server `notifications/cancelled` for its request
// id, for every elicitation kind rather than only user verification
// (Rust #44238). Remembered cancellations are consumed so a reused request id
// starts fresh.
func (c *stdioClient) elicitationRequestResult(ctx context.Context, serverName string, elicitation MCPElicitationHandler, method string, id json.RawMessage, params json.RawMessage) any {
	userVerification := IsUserVerificationElicitation(parseMCPElicitationRequest(serverName, method, id, params))
	if cancelled, saturated := c.elicitationCancellations.takeWithSaturation(id); cancelled {
		if userVerification {
			reason := UserVerificationReasonInterrupted
			if saturated {
				reason = UserVerificationReasonApprovalUnavailable
			}
			return mcpUserVerificationCancel(reason)
		}
		return &MCPElicitationResponse{Action: MCPElicitationActionCancel}
	}
	if mcpContextCancelled(ctx) {
		if userVerification {
			return mcpUserVerificationCancel(UserVerificationReasonInterrupted)
		}
		return &MCPElicitationResponse{Action: MCPElicitationActionCancel}
	}
	result := mcpElicitationResult(ctx, serverName, elicitation, method, id, params)
	if c.elicitationCancellations.cancelled(id) || mcpContextCancelled(ctx) {
		c.elicitationCancellations.forget(id)
		if userVerification {
			return mcpUserVerificationCancel(UserVerificationReasonInterrupted)
		}
		return &MCPElicitationResponse{Action: MCPElicitationActionCancel}
	}
	return result
}

func (c *stdioClient) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeLocked()
}

func (c *stdioClient) isClosed() bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// connectionAlive reports whether the currently accepted transport is still
// usable. A broken transport sets transport=nil and initialized=false even
// before Close is called, so task waiters must not rely on closed alone.
func (c *stdioClient) connectionAlive() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && c.transport != nil && c.initialized
}

func (c *stdioClient) connectionCloseWaiter() <-chan struct{} {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connectionClosed
}

// isInitialized reports whether the MCP handshake completed for this
// connection (Rust #40636 startup_complete). A ready connection can be reused
// across a startup-timeout config change; a pending startup cannot.
// isShareable reports whether another chat may join this connection: it must
// have negotiated MCP 2026-07-28 and must not depend on the chat that started
// it (Rust #57211).
func (c *stdioClient) isShareable() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && c.initialized && c.delegate == nil && !c.startupInputReceived &&
		c.protocolMode == MCPProtocol20260728
}

func (c *stdioClient) isInitialized() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	delegate := c.delegate
	initialized := c.initialized
	c.mu.Unlock()
	if delegate != nil {
		return delegate.isInitialized()
	}
	return initialized
}

func (c *stdioClient) closeLocked() error {
	c.closed = true
	c.stopAuthChangeWatcherLocked()
	pending := c.pendingCallsLocked()
	stderr := c.stderr
	var waitErr error
	if c.stdin != nil {
		_ = c.stdin.Close()
	}
	if c.transport != nil && c.transport.conn != nil {
		_ = c.transport.conn.Close()
	}
	cmd := c.transport.command()
	if cmd != nil && cmd.Process != nil {
		if c.process != nil {
			c.process.terminate(cmd)
		} else {
			_ = cmd.Process.Kill()
		}
		waitErr = waitMCPStdioCommand(cmd)
	}
	if c.process != nil {
		c.process.release()
	}
	if message := strings.TrimSpace(stderr.String()); waitErr != nil && message != "" {
		waitErr = fmt.Errorf("%w: %s", waitErr, message)
	}
	c.transport = nil
	c.process = nil
	c.stdin = nil
	c.reader = nil
	c.stderr = nil
	c.started = false
	c.initialized = false
	c.initializing = false
	if c.connectionClosed != nil {
		close(c.connectionClosed)
		c.connectionClosed = nil
	}
	c.startupInputReceived = false
	c.pending = map[int64]*stdioPendingCall{}
	c.pendingOrder = nil
	if c.initDone != nil {
		close(c.initDone)
		c.initDone = nil
	}
	for _, call := range pending {
		call.Result <- stdioCallResult{Error: io.ErrClosedPipe}
	}
	return waitErr
}

func (c *stdioClient) nextRequestID() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.nextID <= 0 {
		c.nextID = 1
	}
	id := c.nextID
	c.nextID++
	return id
}

func (c *stdioClient) registerPending(call *stdioPendingCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == nil {
		c.pending = map[int64]*stdioPendingCall{}
	}
	c.pending[call.ID] = call
	c.pendingOrder = append(c.pendingOrder, call.ID)
}

func (c *stdioClient) unregisterPending(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removePendingLocked(id)
}

func (c *stdioClient) deliverResponse(response *stdioRPCResponse) {
	c.mu.Lock()
	call := c.removePendingLocked(response.ID)
	c.mu.Unlock()
	if call != nil {
		call.Result <- stdioCallResult{Response: response}
	}
}

func (c *stdioClient) removePendingLocked(id int64) *stdioPendingCall {
	call := c.pending[id]
	delete(c.pending, id)
	if call != nil {
		for index, pendingID := range c.pendingOrder {
			if pendingID == id {
				c.pendingOrder = append(c.pendingOrder[:index], c.pendingOrder[index+1:]...)
				break
			}
		}
	}
	return call
}

func (c *stdioClient) activePendingCall() *stdioPendingCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := len(c.pendingOrder) - 1; i >= 0; i-- {
		if call := c.pending[c.pendingOrder[i]]; call != nil {
			return call
		}
	}
	return nil
}

func (c *stdioClient) pendingCallsLocked() []*stdioPendingCall {
	if len(c.pending) == 0 {
		return nil
	}
	calls := make([]*stdioPendingCall, 0, len(c.pending))
	for _, call := range c.pending {
		calls = append(calls, call)
	}
	return calls
}

func (c *stdioClient) failTransportFor(owner *stdioTransport, err error) {
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	c.mu.Lock()
	if owner != nil && c.transport != owner {
		c.mu.Unlock()
		return
	}
	pending := c.pendingCallsLocked()
	c.pending = map[int64]*stdioPendingCall{}
	c.pendingOrder = nil
	transport := c.transport
	process := c.process
	stdin := c.stdin
	c.transport = nil
	c.process = nil
	c.stdin = nil
	c.reader = nil
	c.started = false
	c.initialized = false
	c.initializing = false
	if c.connectionClosed != nil {
		close(c.connectionClosed)
		c.connectionClosed = nil
	}
	c.stopAuthChangeWatcherLocked()
	if c.initDone != nil {
		close(c.initDone)
		c.initDone = nil
	}
	c.mu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
	if transport != nil && transport.conn != nil {
		_ = transport.conn.Close()
	}
	cmd := transport.command()
	if cmd != nil && cmd.Process != nil {
		if process != nil {
			process.terminate(cmd)
		} else {
			_ = cmd.Process.Kill()
		}
		_ = waitMCPStdioCommand(cmd)
	}
	if process != nil {
		process.release()
	}
	for _, call := range pending {
		call.Result <- stdioCallResult{Error: err}
	}
}

func waitMCPStdioCommand(cmd *exec.Cmd) error {
	if cmd == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()
	select {
	case err := <-done:
		// WaitDelay closing the pipes after the grace period is not a shutdown
		// failure (Rust #43870).
		if errors.Is(err, exec.ErrWaitDelay) {
			return nil
		}
		return err
	case <-time.After(time.Second):
		return context.DeadlineExceeded
	}
}

func (c *stdioClient) writeFrame(value any) error {
	c.mu.Lock()
	writer := c.stdin
	c.mu.Unlock()
	if writer == nil {
		return io.ErrClosedPipe
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return writeMCPFrame(writer, value)
}

func cloneStdioCallOptions(options *stdioCallOptions) *stdioCallOptions {
	if options == nil {
		return nil
	}
	clone := *options
	clone.Roots = cloneMCPRoots(options.Roots)
	return &clone
}

func pendingStdioHandlers(call *stdioPendingCall) (context.Context, string, MCPElicitationHandler, MCPProgressHandler) {
	if call == nil {
		return context.Background(), "", nil, nil
	}
	ctx := call.Context
	if ctx == nil {
		ctx = context.Background()
	}
	serverName, elicitation, progress := stdioClientHandlers(call.Options)
	return ctx, serverName, elicitation, progress
}

func stdioClientHandlers(options *stdioCallOptions) (string, MCPElicitationHandler, MCPProgressHandler) {
	if options == nil {
		return "", nil, nil
	}
	return options.ServerName, options.Elicitation, options.Progress
}

func serverNameFromStdioOptions(options *stdioCallOptions) string {
	serverName, _, _ := stdioClientHandlers(options)
	return serverName
}

func elicitationFromStdioOptions(options *stdioCallOptions) MCPElicitationHandler {
	_, elicitation, _ := stdioClientHandlers(options)
	return elicitation
}

func (c *stdioClient) protocolModeSnapshot() MCPProtocolMode {
	if c == nil {
		return MCPProtocolLegacy
	}
	c.mu.Lock()
	delegate := c.delegate
	mode := c.protocolMode
	c.mu.Unlock()
	if delegate != nil {
		return delegate.protocolModeSnapshot()
	}
	return mode
}

func (c *stdioClient) messageLimitSnapshot() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.messageLimit
}

// legacyDelegate returns the retained legacy connection once an upgrade failed.
func (c *stdioClient) legacyDelegate() *stdioClient {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.delegate
}

// tryLegacyFallback keeps a working legacy connection when the upgrade attempt
// fails for the same account, except on authentication errors (Rust #57210).
func (c *stdioClient) tryLegacyFallback(ctx context.Context, options *stdioCallOptions, err error) *stdioClient {
	if c == nil || err == nil || isMCPAuthenticationFailure(err) {
		return nil
	}
	c.mu.Lock()
	fallback := c.legacyFallback
	c.mu.Unlock()
	if fallback == nil || fallback == c || fallback.isClosed() {
		return nil
	}
	if fallbackErr := fallback.ensureInitialized(ctx, options); fallbackErr != nil {
		return nil
	}
	c.mu.Lock()
	if c.delegate == nil {
		c.delegate = fallback
	}
	delegate := c.delegate
	c.mu.Unlock()
	return delegate
}

// takeLegacyFallback detaches the retained legacy connection for shutdown.
func (c *stdioClient) takeLegacyFallback() *stdioClient {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	fallback := c.legacyFallback
	c.legacyFallback = nil
	return fallback
}

func mcpClientInitializeParams(openAIForm bool) map[string]any {
	return mcpClientInitializeParamsWithAuthChange(openAIForm, false)
}

func mcpClientInitializeParamsWithAuthChange(openAIForm bool, advertiseAuthChange bool) map[string]any {
	return mcpClientInitializeParamsWithFeatures(openAIForm, advertiseAuthChange, false)
}

func mcpClientInitializeParamsWithFeatures(openAIForm bool, advertiseAuthChange bool, userVerification bool) map[string]any {
	return mcpClientInitializeParamsForFeatures(mcpClientFeatures{
		OpenAIForm:       openAIForm,
		AuthChange:       advertiseAuthChange,
		UserVerification: userVerification,
	})
}

func mcpClientInitializeParamsForFeatures(features mcpClientFeatures) map[string]any {
	return map[string]any{
		"protocolVersion": defaultMCPProtocol,
		"capabilities":    mcpClientCapabilitiesForFeatures(features),
		"clientInfo": map[string]string{
			"name":    "codex-go",
			"version": "go-port",
		},
	}
}

func writeMCPFrame(writer io.Writer, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	// MCP stdio transports use one JSON-RPC message per line. Accepting the
	// legacy Content-Length form on reads is useful for older local servers, but
	// emitting it prevents standards-compliant SDKs from seeing initialize.
	_, err = writer.Write(append(data, '\n'))
	return err
}

func readMCPResult(ctx context.Context, reader *bufio.Reader, writer io.Writer, id int64, method string, serverName string, elicitation MCPElicitationHandler, progress MCPProgressHandler, out any) error {
	for {
		data, err := readMCPFrame(reader)
		if err != nil {
			return err
		}
		if handled, err := handleMCPClientRequestFrame(ctx, writer, serverName, elicitation, progress, data); handled || err != nil {
			if err != nil {
				return err
			}
			continue
		}
		var response stdioRPCResponse
		if err := json.Unmarshal(data, &response); err != nil {
			return err
		}
		if !response.matchesID(id) {
			continue
		}
		if response.Error != nil {
			return newMCPRemoteError(method, response.Error)
		}
		if out == nil || response.Result == nil {
			return nil
		}
		return json.Unmarshal(*response.Result, out)
	}
}

func handleMCPClientRequestFrame(ctx context.Context, writer io.Writer, serverName string, elicitation MCPElicitationHandler, progress MCPProgressHandler, data []byte) (bool, error) {
	var envelope stdioRPCEnvelope
	if err := json.Unmarshal(data, &envelope); err != nil {
		return false, err
	}
	if strings.TrimSpace(envelope.Method) == "" {
		return false, nil
	}
	if len(envelope.ID) == 0 {
		return true, handleMCPClientNotification(ctx, serverName, progress, envelope.Method, envelope.Params)
	}
	result, rpcErr := mcpClientRequestResult(ctx, serverName, elicitation, envelope.Method, envelope.ID, envelope.Params)
	response := map[string]any{
		"jsonrpc": "2.0",
		"id":      envelope.ID,
	}
	if rpcErr != nil {
		response["error"] = rpcErr
	} else {
		response["result"] = result
	}
	return true, writeMCPFrame(writer, response)
}

func mcpClientRequestResult(ctx context.Context, serverName string, elicitation MCPElicitationHandler, method string, id json.RawMessage, params json.RawMessage) (any, *stdioRPCError) {
	switch method {
	case "roots/list":
		return map[string]any{"roots": mcpRootsFromContext(ctx)}, nil
	case "elicitation/create", "openai/form":
		return mcpElicitationResult(ctx, serverName, elicitation, method, id, params), nil
	case "openai/elicitation/create":
		// Rust dispatches the OpenAI elicitation by its payload mode: the form
		// mode elicits, while a mode this client cannot serve falls through to the
		// default handler (rmcp-client's capability-gated arms).
		if mcpElicitationRequestMode(params) != "form" {
			return nil, &stdioRPCError{Code: -32601, Message: "method not found: " + method}
		}
		return mcpElicitationResult(ctx, serverName, elicitation, method, id, params), nil
	default:
		return nil, &stdioRPCError{Code: -32601, Message: "method not found: " + method}
	}
}

// mcpElicitationRequestMode reads an elicitation payload's `mode`, or "".
func mcpElicitationRequestMode(params json.RawMessage) string {
	var payload struct {
		Mode string `json:"mode"`
	}
	if len(params) == 0 || json.Unmarshal(params, &payload) != nil {
		return ""
	}
	return strings.TrimSpace(payload.Mode)
}

func readMCPFrame(reader *bufio.Reader) ([]byte, error) {
	return readMCPFrameWithLimit(reader, 0)
}

func readMCPFrameWithLimit(reader *bufio.Reader, maxBytes int64) ([]byte, error) {
	contentLength := -1
	line, err := reader.ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && len(line) > 0) {
		return nil, err
	}
	if maxBytes > 0 && int64(len(line)) > maxBytes {
		return nil, fmt.Errorf("MCP stdio message exceeds %d bytes", maxBytes)
	}
	line = strings.TrimRight(line, "\r\n")
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return []byte(trimmed), nil
	}
	for {
		if line == "" {
			break
		}
		key, value, ok := strings.Cut(line, ":")
		if ok && strings.EqualFold(strings.TrimSpace(key), "content-length") {
			parsed, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil {
				return nil, err
			}
			contentLength = parsed
		}
		line, err = reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		if maxBytes > 0 && int64(len(line)) > maxBytes {
			return nil, fmt.Errorf("MCP stdio header exceeds %d bytes", maxBytes)
		}
		line = strings.TrimRight(line, "\r\n")
	}
	if contentLength < 0 {
		return nil, errors.New("MCP response missing Content-Length")
	}
	if maxBytes > 0 && int64(contentLength) > maxBytes {
		return nil, fmt.Errorf("MCP stdio message exceeds %d bytes", maxBytes)
	}
	data := make([]byte, contentLength)
	_, err = io.ReadFull(reader, data)
	return data, err
}

// readMCPStdioFrame reads one MCP frame. When a newline-delimited reply (or a
// Content-Length body) exceeds maxBytes, its payload is drained through a
// bounded oversizedReply so the shared transport stays alive (Rust #70628).
func readMCPStdioFrame(reader *bufio.Reader, maxBytes int64) ([]byte, *oversizedReply, error) {
	if maxBytes <= 0 {
		data, err := readMCPFrame(reader)
		return data, nil, err
	}
	lineBytes, oversized, err := readMCPBoundedLine(reader, maxBytes)
	if err != nil || oversized != nil {
		return nil, oversized, err
	}
	line := string(lineBytes)
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return []byte(trimmed), nil, nil
	}
	contentLength := -1
	for {
		if line == "" {
			break
		}
		key, value, ok := strings.Cut(line, ":")
		if ok && strings.EqualFold(strings.TrimSpace(key), "content-length") {
			parsed, parseErr := strconv.Atoi(strings.TrimSpace(value))
			if parseErr != nil {
				return nil, nil, parseErr
			}
			contentLength = parsed
		}
		nextBytes, nextOversized, nextErr := readMCPBoundedLine(reader, maxBytes)
		if nextErr != nil {
			return nil, nil, nextErr
		}
		if nextOversized != nil {
			// A header line is not a JSON-RPC response, so it cannot be
			// recovered into a per-call error.
			return nil, nil, errInvalidOversizedMCPReply
		}
		line = string(nextBytes)
	}
	if contentLength < 0 {
		return nil, nil, errors.New("MCP response missing Content-Length")
	}
	if int64(contentLength) > maxBytes {
		reply, drainErr := drainOversizedMCPBody(reader, contentLength)
		return nil, reply, drainErr
	}
	data := make([]byte, contentLength)
	_, err = io.ReadFull(reader, data)
	return data, nil, err
}

// readMCPBoundedLine reads one newline-terminated line and strips its line
// ending. Lines over maxBytes are drained without retaining their payload and
// returned as an oversizedReply.
func readMCPBoundedLine(reader *bufio.Reader, maxBytes int64) ([]byte, *oversizedReply, error) {
	var line []byte
	for {
		fragment, err := reader.ReadSlice('\n')
		if err == nil {
			if int64(len(line))+int64(len(fragment)) > maxBytes {
				reply, drainErr := drainOversizedMCPLine(reader, append(line, fragment...), true)
				return nil, reply, drainErr
			}
			line = append(line, fragment...)
			return bytes.TrimRight(line, "\r\n"), nil, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			if int64(len(line))+int64(len(fragment)) > maxBytes {
				reply, drainErr := drainOversizedMCPLine(reader, append(line, fragment...), false)
				return nil, reply, drainErr
			}
			line = append(line, fragment...)
			continue
		}
		if errors.Is(err, io.EOF) {
			line = append(line, fragment...)
			if len(line) == 0 {
				return nil, nil, io.EOF
			}
			if int64(len(line)) > maxBytes {
				// A truncated oversized line cannot be identified.
				return nil, nil, errInvalidOversizedMCPReply
			}
			return bytes.TrimRight(line, "\r\n"), nil, nil
		}
		return nil, nil, err
	}
}

// drainOversizedMCPLine finishes draining the rest of one oversized line.
func drainOversizedMCPLine(reader *bufio.Reader, initial []byte, complete bool) (*oversizedReply, error) {
	if complete && len(initial) > 0 && initial[len(initial)-1] == '\n' {
		initial = initial[:len(initial)-1]
	}
	reply := &oversizedReply{remaining: maxOversizedMCPReplyBytes}
	if err := reply.push(initial); err != nil {
		return nil, err
	}
	for !complete {
		fragment, err := reader.ReadSlice('\n')
		if err == nil {
			if len(fragment) > 0 && fragment[len(fragment)-1] == '\n' {
				fragment = fragment[:len(fragment)-1]
			}
			if err := reply.push(fragment); err != nil {
				return nil, err
			}
			return reply, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			if err := reply.push(fragment); err != nil {
				return nil, err
			}
			continue
		}
		return nil, errInvalidOversizedMCPReply
	}
	return reply, nil
}

// drainOversizedMCPBody consumes a Content-Length body whose length exceeds the
// message limit so its ID can still be recovered.
func drainOversizedMCPBody(reader *bufio.Reader, length int) (*oversizedReply, error) {
	reply := &oversizedReply{remaining: maxOversizedMCPReplyBytes}
	buf := make([]byte, 32*1024)
	remaining := length
	for remaining > 0 {
		chunk := remaining
		if chunk > len(buf) {
			chunk = len(buf)
		}
		if _, err := io.ReadFull(reader, buf[:chunk]); err != nil {
			return nil, err
		}
		if err := reply.push(buf[:chunk]); err != nil {
			return nil, err
		}
		remaining -= chunk
	}
	return reply, nil
}

func mcpStdioLaunchConfig(config *ServerConfig) (MCPProtocolMode, map[string]string, bool, error) {
	if config == nil {
		return MCPProtocolLegacy, nil, false, nil
	}
	env := cloneStringMap(config.Env)
	mode := config.ProtocolMode
	declared, configured := env[mcpProtocolVersionEnvVar]
	handshake, valid := mcpStdioHandshakeMode(mode, env)
	if !valid {
		return MCPProtocolLegacy, nil, true, fmt.Errorf("unsupported %s `%s` for stdio MCP server; expected `%s`", mcpProtocolVersionEnvVar, declared, modernMCPProtocol)
	}
	if configured {
		delete(env, mcpProtocolVersionEnvVar)
	}
	if mode != MCPProtocol20260728 && mode != MCPProtocolDiscoverLocalStdio {
		return MCPProtocolLegacy, env, false, nil
	}
	return handshake, env, true, nil
}

// mcpCustomCAEnvKeys mirrors Rust codex_network_proxy::CUSTOM_CA_ENV_KEYS: the
// curated set of CA-bundle environment variables forwarded to child toolchains.
var mcpCustomCAEnvKeys = []string{
	"CODEX_CA_CERTIFICATE",
	"SSL_CERT_FILE",
	"REQUESTS_CA_BUNDLE",
	"CURL_CA_BUNDLE",
	"NODE_EXTRA_CA_CERTS",
	"GIT_SSL_CAINFO",
	"CARGO_HTTP_CAINFO",
	"PIP_CERT",
	"BUNDLE_SSL_CA_CERT",
	"npm_config_cafile",
	"NPM_CONFIG_CAFILE",
}

// mcpCustomCAEnvPairs forwards inherited custom CA settings to local stdio MCP
// servers, converting non-empty relative paths to absolute paths (the server
// may start in a different working directory). Explicit MCP environment
// overrides take precedence and suppress the inherited entry
// (Rust b2543af02b).
func mcpCustomCAEnvPairs(launchEnv map[string]string) []string {
	var pairs []string
	for _, key := range mcpCustomCAEnvKeys {
		if mcpEnvHasKey(launchEnv, key) {
			continue
		}
		value, ok := os.LookupEnv(key)
		if !ok || value == "" {
			continue
		}
		if absolute, err := filepath.Abs(value); err == nil {
			value = absolute
		}
		pairs = append(pairs, key+"="+value)
	}
	return pairs
}

func mcpEnvHasKey(env map[string]string, key string) bool {
	for name := range env {
		if sameMCPEnvKey(name, key) {
			return true
		}
	}
	return false
}

func sameMCPEnvKey(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func envPairs(values map[string]string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for key, value := range values {
		out = append(out, key+"="+value)
	}
	return out
}

func decorateMCPStdioError(err error, stderr *stdioOutputBuffer) error {
	if stderr == nil || strings.TrimSpace(stderr.String()) == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
}
