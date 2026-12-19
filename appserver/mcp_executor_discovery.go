package appserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"codex_go/config"
	execserverclient "codex_go/execserver"
	"codex_go/mcp"
	"codex_go/turn"

	"github.com/pelletier/go-toml/v2"
)

const executorMCPDiscoveryTimeout = 10 * time.Second

const (
	executorMCPDiscoveryMetric       = "codex.mcp.executor_discovery"
	executorMCPDiscoveryServerMetric = "codex.mcp.executor_discovery.server"
)

type executorMCPDiscoveryResult struct {
	key     string
	servers []executorMCPServer
}

type executorMCPServer struct {
	name   string
	config mcp.ServerConfig
}

// discoverExecutorHTTPMCPServers reads executor-owned MCP configuration from
// each selected remote environment. Discovery itself is best effort, while an
// executor-declared required server retains that startup requirement.
func (r *RuntimeRouter) discoverExecutorHTTPMCPServers(ctx context.Context, threadID string, params *turn.TurnStartParams, cache *runtimeCapabilityDiscoveryV2Cache, timeoutStart <-chan struct{}) {
	if r == nil || r.services.Environment == nil || cache == nil || strings.TrimSpace(threadID) == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	selections := mcpRuntimeEnvironmentSelections(r, threadID, params)
	for _, selection := range selections {
		environmentID := selectionEnvironmentID(selection)
		if environmentID == "" || environmentID == execserverclient.LocalEnvironmentID {
			continue
		}
		if state, err := environmentConfigStateFromAnyMap(selection); err == nil &&
			(state.Kind == EnvironmentConfigPending || state.Kind == EnvironmentConfigFailed) {
			continue
		}
		record, ok := r.environmentRecordForSelection(selection)
		if !ok || record == nil {
			continue
		}
		cwd := executorMCPDiscoveryCWD(selection, *record)
		if !strings.HasPrefix(cwd, "file://") {
			continue
		}
		key, err := executorMCPDiscoveryKey(*record, cwd, selection)
		if err != nil {
			continue
		}
		if cache.hasExecutorMCPDiscovery(environmentID, key) {
			continue
		}
		if info, ok := r.services.Environment.CachedInfo(environmentID); ok && info != nil && !info.Capabilities.EnvironmentConfigRead {
			continue
		}
		client, deadline, err := r.executorDiscoveryClient(ctx, cache, *record)
		if err != nil {
			r.recordExecutorMCPDiscoveryMetric(executorMCPDiscoveryMetric, map[string]string{"outcome": "error"})
			slog.Warn("failed to connect for executor MCP discovery", "environment_id", environmentID, "error", err)
			continue
		}
		capabilities, err := client.EnvironmentCapabilitiesForDiscoveryUntil(ctx, deadline, execserverclient.DiscoveryMetadataTimeout)
		if err != nil {
			r.recordExecutorMCPDiscoveryMetric(executorMCPDiscoveryMetric, map[string]string{"outcome": "error"})
			continue
		}
		if capabilities == nil || !capabilities.EnvironmentConfigRead {
			continue
		}
		response, err := readExecutorMCPConfig(ctx, client, &execserverclient.EnvironmentConfigReadParams{
			CWD:               cwd,
			ConfigPaths:       [][]string{{"mcp_servers"}},
			RequirementsPaths: [][]string{{"mcp_servers"}},
		}, timeoutStart)
		if err != nil {
			r.recordExecutorMCPDiscoveryMetric(executorMCPDiscoveryMetric, map[string]string{"outcome": "error"})
			slog.Warn("failed to read executor-local MCP configuration", "environment_id", environmentID, "error", err)
			continue
		}
		servers, err := executorHTTPMCPServers(response, environmentID, executorHTTPDoer{client: client})
		if err != nil {
			r.recordExecutorMCPDiscoveryMetric(executorMCPDiscoveryMetric, map[string]string{"outcome": "error"})
			slog.Warn("failed to parse executor-local MCP configuration", "environment_id", environmentID, "error", err)
			continue
		}
		r.recordExecutorMCPDiscoveryMetric(executorMCPDiscoveryMetric, map[string]string{"outcome": "success"})
		for _, server := range servers {
			outcome := "found"
			if !server.config.Enabled {
				outcome = "unavailable"
			}
			r.recordExecutorMCPDiscoveryMetric(executorMCPDiscoveryServerMetric, map[string]string{
				"server_name": server.name,
				"outcome":     outcome,
			})
		}
		cache.storeExecutorMCPDiscovery(environmentID, executorMCPDiscoveryResult{key: key, servers: servers})
	}
}

// readExecutorMCPConfig issues the executor read. When timeoutStart is set the
// read runs immediately and its timeout only starts once host setup finishes, so
// overlapping the two never spends the read's budget on host work (Rust #65343).
func readExecutorMCPConfig(ctx context.Context, client *execserverclient.Client, params *execserverclient.EnvironmentConfigReadParams, timeoutStart <-chan struct{}) (*execserverclient.EnvironmentConfigReadResponse, error) {
	if timeoutStart == nil {
		return client.ReadEnvironmentConfigWithTimeout(ctx, params, executorMCPDiscoveryTimeout)
	}
	return client.ReadEnvironmentConfigWithDeferredTimeout(ctx, params, timeoutStart, executorMCPDiscoveryTimeout)
}

// executorMCPDiscoveryRun tracks one in-flight executor MCP discovery so the
// host projection can start it and the runtime build can join it. The read's
// timeout stays disarmed until arm runs at the end of the host projection, so
// slow host work never spends the executor read's budget (Rust #65343).
type executorMCPDiscoveryRun struct {
	done         chan struct{}
	timeoutStart chan struct{}
	armOnce      sync.Once
}

// arm starts the read's timeout budget. It is safe to call more than once, and
// waiting always arms first so a caller that never reaches the projection still
// bounds the read.
func (r *executorMCPDiscoveryRun) arm() {
	if r == nil || r.timeoutStart == nil {
		return
	}
	r.armOnce.Do(func() { close(r.timeoutStart) })
}

func (r *executorMCPDiscoveryRun) wait() {
	if r == nil || r.done == nil {
		return
	}
	r.arm()
	<-r.done
}

// executorMCPDiscoveryApplies reports whether this turn reads executor-owned MCP
// configuration at all. Guardian turns and prediction forks with MCP disabled
// never do (Rust #57287).
func (r *RuntimeRouter) executorMCPDiscoveryApplies(threadID string, params *turn.TurnStartParams) bool {
	if r == nil || r.services.Environment == nil || guardianTurnStart(params) || r.threadMCPServersDisabled(threadID) {
		return false
	}
	// Rust's project_selected_environment_mcp_servers keeps the host projection
	// alone unless a remote environment is selected, so an all-local turn never
	// starts the read.
	for _, selection := range mcpRuntimeEnvironmentSelections(r, threadID, params) {
		if environmentID := selectionEnvironmentID(selection); environmentID != "" && environmentID != execserverclient.LocalEnvironmentID {
			return true
		}
	}
	return false
}

// startExecutorMCPDiscovery begins executor MCP discovery off the caller's path
// so it overlaps the host projection that follows, and returns the run that
// ensureExecutorMCPDiscovery joins after that projection (Rust #65343).
func (r *RuntimeRouter) startExecutorMCPDiscovery(ctx context.Context, threadID string, params *turn.TurnStartParams, cache *runtimeCapabilityDiscoveryV2Cache) *executorMCPDiscoveryRun {
	if r == nil || cache == nil || !r.executorMCPDiscoveryApplies(threadID, params) {
		return nil
	}
	cache.executorMCPMu.Lock()
	if existing := cache.executorMCPPending; existing != nil {
		cache.executorMCPMu.Unlock()
		return existing
	}
	run := &executorMCPDiscoveryRun{done: make(chan struct{}), timeoutStart: make(chan struct{})}
	cache.executorMCPPending = run
	cache.executorMCPMu.Unlock()
	// Rust always awaits this read inside the refresh. A Go turn that never reaches
	// the runtime build would leave it unjoined, so arm the timeout on our own after
	// a generous grace and keep a pending request from outliving its turn.
	orphanArm := time.AfterFunc(2*executorMCPDiscoveryTimeout, run.arm)
	go func() {
		defer func() {
			orphanArm.Stop()
			cache.executorMCPMu.Lock()
			if cache.executorMCPPending == run {
				cache.executorMCPPending = nil
			}
			cache.executorMCPMu.Unlock()
			close(run.done)
		}()
		r.discoverExecutorHTTPMCPServers(ctx, threadID, params, cache, run.timeoutStart)
	}()
	return run
}

// ensureExecutorMCPDiscovery joins the discovery started alongside the host
// projection, or runs one inline when nothing was started, so the discovered
// servers are in the cache before the runtime projects them. Joining arms the
// read's timeout because the host projection has finished by then (Rust #65343).
func (r *RuntimeRouter) ensureExecutorMCPDiscovery(ctx context.Context, threadID string, params *turn.TurnStartParams, cache *runtimeCapabilityDiscoveryV2Cache) {
	if r == nil || cache == nil || !r.executorMCPDiscoveryApplies(threadID, params) {
		return
	}
	cache.executorMCPMu.Lock()
	pending := cache.executorMCPPending
	cache.executorMCPMu.Unlock()
	if pending != nil {
		pending.wait()
		return
	}
	r.discoverExecutorHTTPMCPServers(ctx, threadID, params, cache, nil)
}

func (r *RuntimeRouter) recordExecutorMCPDiscoveryMetric(name string, tags map[string]string) {
	if r == nil || r.services.TurnMetrics == nil {
		return
	}
	r.services.TurnMetrics.Counter(name, 1, tags)
}

func mcpRuntimeEnvironmentSelections(r *RuntimeRouter, threadID string, params *turn.TurnStartParams) []map[string]any {
	if params != nil && params.Environments != nil {
		return params.Environments
	}
	if r == nil {
		return nil
	}
	return r.threadEnvironmentSelections(threadID)
}

func executorMCPDiscoveryCWD(selection map[string]any, record EnvironmentRecord) string {
	if cwd := environmentSelectionCWD(selection); cwd != "" {
		return cwd
	}
	if record.CWD != nil {
		return strings.TrimSpace(*record.CWD)
	}
	return ""
}

func executorMCPDiscoveryKey(record EnvironmentRecord, cwd string, selection map[string]any) (string, error) {
	selectionJSON, err := json.Marshal(selection)
	if err != nil {
		return "", err
	}
	return strings.Join([]string{
		strings.TrimSpace(record.InstanceID),
		strings.TrimSpace(record.EnvironmentID),
		strings.TrimSpace(cwd),
		string(selectionJSON),
	}, "\x00"), nil
}

func (s *runtimeCapabilityDiscoveryV2Cache) hasExecutorMCPDiscovery(environmentID, key string) bool {
	if s == nil {
		return false
	}
	s.executorMCPMu.Lock()
	defer s.executorMCPMu.Unlock()
	result, ok := s.executorMCPDiscovery[environmentID]
	return ok && result.key == key
}

func (s *runtimeCapabilityDiscoveryV2Cache) storeExecutorMCPDiscovery(environmentID string, result executorMCPDiscoveryResult) {
	if s == nil {
		return
	}
	s.executorMCPMu.Lock()
	defer s.executorMCPMu.Unlock()
	if s.executorMCPDiscovery == nil {
		s.executorMCPDiscovery = map[string]executorMCPDiscoveryResult{}
	}
	s.executorMCPDiscovery[environmentID] = result
}

// applyExecutorMCPServers projects discovered executor declarations into the
// thread runtime. Existing non-plugin servers and servers owned by another
// environment win, while a same-environment plugin registration may be
// supplemented by the executor's effective config (Rust #39941).
func (s *runtimeCapabilityDiscoveryV2Cache) applyExecutorMCPServers(router *RuntimeRouter, runtimeConfig *mcp.RuntimeConfig, selections []map[string]any, requirements *config.ConfigRequirements) {
	if s == nil || runtimeConfig == nil {
		return
	}
	if runtimeConfig.Servers == nil {
		runtimeConfig.Servers = map[string]mcp.ServerRegistration{}
	}
	registered := map[string]struct{}{}
	for _, selection := range selections {
		environmentID := selectionEnvironmentID(selection)
		if environmentID == "" || environmentID == execserverclient.LocalEnvironmentID {
			continue
		}
		if router == nil || router.services.Environment == nil {
			continue
		}
		record, ok := router.environmentRecordForSelection(selection)
		if !ok || record == nil {
			continue
		}
		key, err := executorMCPDiscoveryKey(*record, executorMCPDiscoveryCWD(selection, *record), selection)
		if err != nil {
			continue
		}
		s.executorMCPMu.Lock()
		result, ok := s.executorMCPDiscovery[environmentID]
		s.executorMCPMu.Unlock()
		if !ok || result.key != key {
			continue
		}
		for _, discovered := range result.servers {
			name := strings.TrimSpace(discovered.name)
			if name == "" || name == mcp.CodexAppsServerName {
				continue
			}
			// Rust #61257 keeps registrations keyed by scope, so a server that
			// another environment already registered stays available under its
			// own key instead of being dropped.
			key := mcp.ServerRegistrationKey(name, environmentID)
			if !executorMCPRuntimeHasServerNamed(runtimeConfig, name) {
				// A lone registration keeps its bare name so legacy name-only
				// routing and persisted identities keep working (Rust #61257).
				key = name
			}
			if _, duplicate := registered[key]; duplicate {
				continue
			}
			if existingKey, existing, ok := runtimeConfig.ServerRegistrationFor(name, environmentID); ok {
				source := mcp.SourceFromRegistration(&existing)
				key = existingKey
				if source != mcp.CatalogSourcePlugin && source != mcp.CatalogSourceSelectedPlugin {
					continue
				}
			} else if executorMCPRuntimeHasServerNamed(runtimeConfig, name) {
				key = mcp.ServerRegistrationKey(name, environmentID)
			}
			serverConfig := discovered.config
			serverConfig.EnvironmentID = environmentID
			serverConfig.CredentialPolicy = mcp.CredentialPolicyExecutorOnly
			applyExecutorMCPRequirements(name, &serverConfig, requirements)
			runtimeConfig.Servers[key] = mcp.ServerRegistration{
				Name:             name,
				Config:           serverConfig,
				Source:           string(mcp.CatalogSourceConfig),
				CredentialPolicy: mcp.CredentialPolicyExecutorOnly,
			}
			registered[key] = struct{}{}
		}
	}
}

// executorMCPRuntimeHasServerNamed reports whether any scope already holds a
// server with this name.
func executorMCPRuntimeHasServerNamed(runtime *mcp.RuntimeConfig, name string) bool {
	if runtime == nil {
		return false
	}
	name = strings.TrimSpace(name)
	for key, registration := range runtime.Servers {
		registrationName := strings.TrimSpace(registration.Name)
		if registrationName == "" {
			registrationName, _ = mcp.SplitServerRegistrationKey(key)
		}
		if registrationName == name {
			return true
		}
	}
	return false
}

func executorHTTPMCPServers(response *execserverclient.EnvironmentConfigReadResponse, environmentID string, httpClient executorHTTPDoer) ([]executorMCPServer, error) {
	if response == nil {
		return nil, nil
	}
	configValues, err := mergeExecutorTOMLayers(response.Config.Layers)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	requirementValues, err := mergeExecutorTOMLayers(response.Requirements.Layers)
	if err != nil {
		return nil, fmt.Errorf("requirements: %w", err)
	}
	hostname := ""
	if response.Hostname != nil {
		hostname = strings.TrimSpace(*response.Hostname)
	}
	requirements, err := config.ConfigRequirementsFromMapWithHostname(requirementValues, hostname)
	if err != nil {
		return nil, fmt.Errorf("requirements: %w", err)
	}
	rawServers, _ := configValues["mcp_servers"].(map[string]any)
	servers := make([]executorMCPServer, 0, len(rawServers))
	for name, raw := range rawServers {
		name = strings.TrimSpace(name)
		table, ok := raw.(map[string]any)
		if name == "" || !ok {
			continue
		}
		serverConfig := mcp.ServerConfigFromValues(table)
		if serverConfig == nil || strings.TrimSpace(serverConfig.URL) == "" || strings.TrimSpace(serverConfig.Command) != "" {
			continue
		}
		// Stdio is executor-local and is intentionally not projectable. Generic
		// HTTP environment headers and helper commands remain unsupported; bearer
		// environment references are resolved by the executor per request.
		if !serverConfig.IsLocalEnvironment() ||
			strings.TrimSpace(serverConfig.HTTPHeadersHelper) != "" ||
			len(serverConfig.EnvHTTPHeaders) > 0 {
			continue
		}
		serverConfig.EnvironmentID = environmentID
		serverConfig.CredentialPolicy = mcp.CredentialPolicyExecutorOnly
		httpClient.bearerTokenEnvVar = serverConfig.BearerTokenEnvVar
		serverConfig.HTTPClient = httpClient
		applyExecutorMCPRequirements(name, serverConfig, requirements)
		servers = append(servers, executorMCPServer{name: name, config: *serverConfig})
	}
	return servers, nil
}

func applyExecutorMCPRequirements(name string, serverConfig *mcp.ServerConfig, requirements *config.ConfigRequirements) {
	if serverConfig == nil || requirements == nil || requirements.MCPServers == nil {
		return
	}
	requirement, ok := requirements.MCPServers[strings.TrimSpace(name)]
	if !ok || !requirement.Matches(strings.TrimSpace(serverConfig.Command), serverConfig.Args, strings.TrimSpace(serverConfig.URL)) {
		serverConfig.Enabled = false
		serverConfig.DisabledReason = config.MCPDisabledByRequirements
	}
}

func mergeExecutorTOMLayers(layers []execserverclient.EnvironmentConfigLayer) (map[string]any, error) {
	merged := map[string]any{}
	for _, layer := range layers {
		if strings.TrimSpace(layer.TOML) == "" {
			continue
		}
		values := map[string]any{}
		if err := toml.Unmarshal([]byte(layer.TOML), &values); err != nil {
			return nil, err
		}
		mergeExecutorTOMLValues(merged, values)
	}
	return merged, nil
}

func mergeExecutorTOMLValues(dst, src map[string]any) {
	for key, value := range src {
		if sourceTable, ok := value.(map[string]any); ok {
			if destinationTable, ok := dst[key].(map[string]any); ok {
				mergeExecutorTOMLValues(destinationTable, sourceTable)
				continue
			}
			destinationTable := make(map[string]any, len(sourceTable))
			mergeExecutorTOMLValues(destinationTable, sourceTable)
			dst[key] = destinationTable
			continue
		}
		dst[key] = value
	}
}

type executorHTTPDoer struct {
	client            *execserverclient.Client
	bearerTokenEnvVar string
}

func (d executorHTTPDoer) Do(request *http.Request) (*http.Response, error) {
	if d.client == nil {
		return nil, fmt.Errorf("executor HTTP client is unavailable")
	}
	if request == nil {
		return nil, fmt.Errorf("HTTP request is required")
	}
	if request.URL == nil {
		return nil, fmt.Errorf("HTTP request URL is required")
	}
	var body []byte
	var err error
	if request.Body != nil {
		body, err = io.ReadAll(request.Body)
		_ = request.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	headers := make([]execserverclient.HTTPHeader, 0, len(request.Header))
	for name, values := range request.Header {
		if d.bearerTokenEnvVar != "" && strings.EqualFold(name, "Authorization") {
			continue
		}
		for _, value := range values {
			headers = append(headers, execserverclient.HTTPHeader{Name: name, Value: value})
		}
	}
	if d.bearerTokenEnvVar != "" {
		envVar := d.bearerTokenEnvVar
		headers = append(headers, execserverclient.HTTPHeader{
			Name:        "Authorization",
			Value:       "Bearer ",
			ValueEnvVar: &envVar,
		})
	}
	params := &execserverclient.HTTPRequestParams{
		Method:         request.Method,
		URL:            request.URL.String(),
		Headers:        headers,
		RedirectPolicy: "stop",
		StreamResponse: true,
	}
	if len(body) > 0 {
		encoded := base64.StdEncoding.EncodeToString(body)
		params.BodyBase64 = &encoded
	}
	response, stream, err := d.client.HTTPRequest(request.Context(), params)
	if err != nil {
		return nil, err
	}
	if response == nil || stream == nil {
		return nil, fmt.Errorf("executor HTTP request returned no response stream")
	}
	headersOut := make(http.Header, len(response.Headers))
	for _, header := range response.Headers {
		headersOut.Add(header.Name, header.Value)
	}
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", response.Status, http.StatusText(response.Status)),
		StatusCode:    response.Status,
		Header:        headersOut,
		Body:          &executorHTTPBody{ctx: request.Context(), stream: stream},
		ContentLength: -1,
		Request:       request,
	}, nil
}

type executorHTTPBody struct {
	ctx     context.Context
	stream  *execserverclient.HTTPBodyStream
	pending []byte
	done    bool
}

func (b *executorHTTPBody) Read(target []byte) (int, error) {
	if b == nil || b.stream == nil {
		return 0, io.EOF
	}
	for len(b.pending) == 0 {
		if b.done {
			return 0, io.EOF
		}
		data, done, err := b.stream.Next(b.ctx)
		if err != nil {
			return 0, err
		}
		b.pending = data
		b.done = done
		if len(data) == 0 && done {
			return 0, io.EOF
		}
	}
	n := copy(target, b.pending)
	b.pending = b.pending[n:]
	return n, nil
}

func (b *executorHTTPBody) Close() error {
	if b != nil && b.stream != nil {
		b.stream.Close()
	}
	return nil
}

var _ io.ReadCloser = (*executorHTTPBody)(nil)
var _ mcp.HTTPDoer = executorHTTPDoer{}
