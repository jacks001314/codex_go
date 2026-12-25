package appserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	pathpkg "path"
	"sort"
	"strings"
	"sync"

	execserverclient "codex_go/execserver"
	"codex_go/plugin"

	"github.com/coder/websocket"
	"gopkg.in/yaml.v3"
)

const (
	remoteSkillWalkMaxDepth       = skillMaxScanDepth
	remoteSkillWalkMaxDirectories = skillMaxDirsPerRoot
	remoteSkillWalkMaxEntries     = 20000
)

var remoteDiscoverablePluginManifestPaths = []string{
	".codex-plugin/plugin.json",
	".claude-plugin/plugin.json",
	".cursor-plugin/plugin.json",
}

const remoteAgentPluginManifestPath = "plugin.json"

type remoteFSWalkEntry struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

type remoteFSWalkError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

type remoteFSWalkResponse struct {
	Entries   []remoteFSWalkEntry `json:"entries"`
	Errors    []remoteFSWalkError `json:"errors"`
	Truncated bool                `json:"truncated"`
}

type remoteFSReadFileResponse struct {
	DataBase64 string `json:"dataBase64"`
}

type remoteFSGetMetadataResponse struct {
	IsFile bool  `json:"isFile"`
	Size   int64 `json:"size"`
}

type remoteEnvironmentFSCaller interface {
	Call(context.Context, int, string, any) (json.RawMessage, error)
}

// websocketRemoteEnvironmentFSCaller speaks the exec-server filesystem methods
// over one websocket. Rust #70175/#70337: a stalled call retires the socket so
// later lookups reconnect instead of reading a dead connection, which keeps the
// healthy skills of the same root loading.
type websocketRemoteEnvironmentFSCaller struct {
	mu   sync.Mutex
	conn *websocket.Conn
	dial func(ctx context.Context) (*websocket.Conn, error)
}

func (c *websocketRemoteEnvironmentFSCaller) Call(ctx context.Context, id int, method string, params any) (json.RawMessage, error) {
	conn, err := c.connection(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := callRemoteEnvironmentFS(ctx, conn, id, method, params)
	if err != nil {
		var rpcErr *execServerRPCError
		if !errors.As(err, &rpcErr) {
			// Transport failures, including a per-call deadline that closed the
			// socket, leave the connection unusable for the next lookup.
			c.drop(conn)
		}
		return nil, err
	}
	return raw, nil
}

func (c *websocketRemoteEnvironmentFSCaller) connection(ctx context.Context) (*websocket.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		return c.conn, nil
	}
	if c.dial == nil {
		return nil, errors.New("websocket exec-server connection is unavailable")
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	c.conn = conn
	return conn, nil
}

// drop retires conn after a transport failure. A call that was abandoned on a
// timeout must not clobber a connection a later lookup already redialed.
func (c *websocketRemoteEnvironmentFSCaller) drop(conn *websocket.Conn) {
	c.mu.Lock()
	if c.conn == conn {
		c.conn = nil
	}
	c.mu.Unlock()
	if conn != nil {
		_ = conn.CloseNow()
	}
}

func (c *websocketRemoteEnvironmentFSCaller) Retire() {
	c.mu.Lock()
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()
	if conn != nil {
		_ = conn.CloseNow()
	}
}

func (c *websocketRemoteEnvironmentFSCaller) Close() {
	c.mu.Lock()
	conn := c.conn
	c.conn = nil
	c.mu.Unlock()
	if conn != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}
}

type clientRemoteEnvironmentFSCaller struct {
	client *execserverclient.Client
}

func (c clientRemoteEnvironmentFSCaller) Call(ctx context.Context, _ int, method string, params any) (json.RawMessage, error) {
	encoded, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	var response any
	switch method {
	case execserverclient.MethodFSWalk:
		var request execserverclient.FSWalkParams
		if err := json.Unmarshal(encoded, &request); err != nil {
			return nil, err
		}
		response, err = c.client.FSWalk(ctx, &request)
	case execserverclient.MethodFSReadFile:
		var request execserverclient.FSReadFileParams
		if err := json.Unmarshal(encoded, &request); err != nil {
			return nil, err
		}
		response, err = c.client.FSReadFile(ctx, &request)
	case execserverclient.MethodFSGetMetadata:
		var request execserverclient.FSGetMetadataParams
		if err := json.Unmarshal(encoded, &request); err != nil {
			return nil, err
		}
		response, err = c.client.FSGetMetadata(ctx, &request)
	default:
		return nil, fmt.Errorf("unsupported remote filesystem method %s", method)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(response)
}

type localEnvironmentFSCaller struct {
	fileSystem execserverclient.LocalFileSystem
}

func (c localEnvironmentFSCaller) Call(_ context.Context, _ int, method string, params any) (json.RawMessage, error) {
	encoded, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	var response any
	switch method {
	case execserverclient.MethodFSWalk:
		var request execserverclient.FSWalkParams
		if err := json.Unmarshal(encoded, &request); err != nil {
			return nil, err
		}
		response, err = c.fileSystem.Walk(&request)
	case execserverclient.MethodFSReadFile:
		var request execserverclient.FSReadFileParams
		if err := json.Unmarshal(encoded, &request); err != nil {
			return nil, err
		}
		response, err = c.fileSystem.ReadFile(&request)
	case execserverclient.MethodFSGetMetadata:
		var request execserverclient.FSGetMetadataParams
		if err := json.Unmarshal(encoded, &request); err != nil {
			return nil, err
		}
		response, err = c.fileSystem.GetMetadata(&request)
	default:
		return nil, fmt.Errorf("unsupported local filesystem method %s", method)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(response)
}

type sandboxedEnvironmentFSCaller struct {
	inner   remoteEnvironmentFSCaller
	sandbox *execserverclient.FileSystemSandboxContext
}

func (c sandboxedEnvironmentFSCaller) Call(ctx context.Context, id int, method string, params any) (json.RawMessage, error) {
	if c.sandbox == nil {
		return c.inner.Call(ctx, id, method, params)
	}
	encoded, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	var values map[string]any
	if err := json.Unmarshal(encoded, &values); err != nil {
		return nil, err
	}
	values["sandbox"] = c.sandbox
	return c.inner.Call(ctx, id, method, values)
}

func discoverRemoteEnvironmentSkills(ctx context.Context, record *EnvironmentRecord, rootPath string) ([]SkillsListEntry, []string, error) {
	return discoverRemoteEnvironmentSkillsWithSandbox(ctx, record, rootPath, nil)
}

func discoverRemoteEnvironmentSkillsWithSandbox(ctx context.Context, record *EnvironmentRecord, rootPath string, sandboxContext *execserverclient.FileSystemSandboxContext) ([]SkillsListEntry, []string, error) {
	if record == nil {
		return nil, nil, nil
	}
	rootPath = strings.TrimSpace(rootPath)
	if rootPath == "" {
		return nil, nil, nil
	}
	// Rust #48575: a provisioned record's initial Noise connection gets the
	// fixed five-minute window, so the whole request is bounded by that window
	// and the dial is marked provisioned; ordinary records are unchanged.
	ctx, cancel := context.WithTimeout(ctx, environmentConnectDeadlineForRecord(record))
	defer cancel()
	var caller remoteEnvironmentFSCaller
	if record.NoiseProvider != nil {
		client, err := execserverclient.DialNoiseRendezvousClient(ctx, record.NoiseProvider, provisionedNoiseDialOptions(record, "codex-go"))
		if err != nil {
			return nil, nil, err
		}
		defer client.Close()
		caller = clientRemoteEnvironmentFSCaller{client: client}
	} else if recordUsesStdioTransport(record) {
		client, err := execserverclient.DialClientWithOptions(ctx, "", execServerClientOptions(record, "codex-go"))
		if err != nil {
			return nil, nil, err
		}
		defer client.Close()
		caller = clientRemoteEnvironmentFSCaller{client: client}
	} else {
		dial := func(dialCtx context.Context) (*websocket.Conn, error) {
			return dialRemoteSkillWebsocket(dialCtx, record)
		}
		conn, err := dial(ctx)
		if err != nil {
			return nil, nil, err
		}
		wsCaller := &websocketRemoteEnvironmentFSCaller{conn: conn, dial: dial}
		defer wsCaller.Close()
		caller = wsCaller
	}
	return discoverEnvironmentSkillsWithCaller(ctx, record.EnvironmentID, rootPath, caller, sandboxContext)
}

// dialRemoteSkillWebsocket opens the exec-server socket and completes the
// initialize handshake used by the executor skill filesystem calls.
func dialRemoteSkillWebsocket(ctx context.Context, record *EnvironmentRecord) (*websocket.Conn, error) {
	conn, _, err := websocket.Dial(ctx, record.ExecServerURL, execServerDialOptions(record))
	if err != nil {
		return nil, err
	}
	if err := writeExecServerJSON(ctx, conn, &execServerJSONRPCRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "initialize",
		Params: map[string]any{
			"clientName": "codex-go",
		},
	}); err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	if _, err := readExecServerResponse(ctx, conn, 1); err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	if err := writeExecServerJSON(ctx, conn, &execServerJSONRPCRequest{
		JSONRPC: "2.0",
		Method:  "initialized",
	}); err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	return conn, nil
}

// skillDiscoveryTimeoutCaller bounds every executor skill filesystem call with
// the discovery deadline (Rust #70175/#70337 with_discovery_timeout), so a
// stalled lookup skips only the affected root or skill.
type skillDiscoveryTimeoutCaller struct {
	inner remoteEnvironmentFSCaller
}

func (c skillDiscoveryTimeoutCaller) Call(ctx context.Context, id int, method string, params any) (json.RawMessage, error) {
	if skillDiscoveryTimeout <= 0 {
		return c.inner.Call(ctx, id, method, params)
	}
	callCtx, cancel := context.WithTimeout(ctx, skillDiscoveryTimeout)
	defer cancel()
	type callOutcome struct {
		raw json.RawMessage
		err error
	}
	results := make(chan callOutcome, 1)
	go func() {
		raw, err := c.inner.Call(callCtx, id, method, params)
		results <- callOutcome{raw: raw, err: err}
	}()
	select {
	case result := <-results:
		if result.err != nil && ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			retireEnvironmentFSCaller(c.inner)
			return nil, errSkillDiscoveryTimeout
		}
		return result.raw, result.err
	case <-callCtx.Done():
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		retireEnvironmentFSCaller(c.inner)
		return nil, errSkillDiscoveryTimeout
	}
}

// environmentFSCallerRetirer is implemented by transports that must drop a
// connection a stalled lookup left unusable.
type environmentFSCallerRetirer interface {
	Retire()
}

func retireEnvironmentFSCaller(caller remoteEnvironmentFSCaller) {
	switch typed := caller.(type) {
	case environmentFSCallerRetirer:
		typed.Retire()
	case sandboxedEnvironmentFSCaller:
		retireEnvironmentFSCaller(typed.inner)
	}
}

func discoverLocalEnvironmentSkillsWithSandbox(ctx context.Context, rootPath string, sandboxContext *execserverclient.FileSystemSandboxContext) ([]SkillsListEntry, []string, error) {
	return discoverEnvironmentSkillsWithCaller(ctx, "local", rootPath, localEnvironmentFSCaller{}, sandboxContext)
}

func discoverEnvironmentSkillsWithCaller(ctx context.Context, environmentID string, rootPath string, caller remoteEnvironmentFSCaller, sandboxContext *execserverclient.FileSystemSandboxContext) ([]SkillsListEntry, []string, error) {
	caller = skillDiscoveryTimeoutCaller{inner: sandboxedEnvironmentFSCaller{inner: caller, sandbox: sandboxContext}}
	walkRaw, err := caller.Call(ctx, 2, "fs/walk", map[string]any{
		"path": rootPath,
		"options": map[string]any{
			"maxDepth":                remoteSkillWalkMaxDepth,
			"maxDirectories":          remoteSkillWalkMaxDirectories,
			"maxEntries":              remoteSkillWalkMaxEntries,
			"followDirectorySymlinks": true,
		},
	})
	if err != nil {
		if errors.Is(err, errSkillDiscoveryTimeout) {
			// Rust #70175: a stalled root walk warns and skips the root.
			return nil, []string{fmt.Sprintf("failed to walk skills root %s: %s", rootPath, err.Error())}, nil
		}
		return nil, nil, err
	}
	var walk remoteFSWalkResponse
	if err := json.Unmarshal(walkRaw, &walk); err != nil {
		return nil, nil, err
	}
	warnings := remoteEnvironmentSkillWalkWarnings(rootPath, walk)
	sort.SliceStable(walk.Entries, func(i int, j int) bool {
		return walk.Entries[i].Path < walk.Entries[j].Path
	})
	remoteFiles := map[string]bool{}
	for _, entry := range walk.Entries {
		if entry.Kind == "file" {
			remoteFiles[remoteNormalizePathKey(entry.Path)] = true
		}
	}
	nextID := 3
	pluginNamespaces := remotePluginNamespacesFromInventory(ctx, caller, &nextID, remoteFiles)
	pluginNamespaces = remotePluginNamespacesFromRootAncestors(ctx, caller, &nextID, rootPath, pluginNamespaces)
	// Rust #51491: classify the root's ownership independently of parsing. A
	// failed probe must not be read as "standalone", so it is surfaced as a
	// warning instead of being silently ignored.
	if _, ownershipErr := executorPluginRootOwnership(rootPath, rootPath, nil, remotePluginManifestProbe(ctx, caller, &nextID)); ownershipErr != nil {
		warnings = append(warnings, fmt.Sprintf("failed to classify plugin ownership for %s: %v", rootPath, ownershipErr))
	}
	entries := make([]SkillsListEntry, 0)
	for _, entry := range walk.Entries {
		if entry.Kind != "file" || remotePathBase(entry.Path) != SkillFilename {
			continue
		}
		pluginDescriptor, _ := remotePluginDescriptorForSkill(entry.Path, pluginNamespaces)
		if pluginDescriptor.TimedOut {
			// Rust #70337: a timed-out manifest lookup skips the skill instead
			// of exposing it without its plugin namespace.
			warnings = append(warnings, fmt.Sprintf("Failed to load environment skill at %s: %s", entry.Path, "timed out reading plugin manifest"))
			continue
		}
		if pluginDescriptor.Agent && !remoteAgentPluginDirectChildSkill(pluginDescriptor.Root, entry.Path) {
			continue
		}
		contents, err := readRemoteEnvironmentText(ctx, caller, &nextID, entry.Path)
		if err != nil {
			// Rust #70175: a stalled or unreadable SKILL.md reports the skill
			// and lets its healthy siblings keep loading.
			warnings = append(warnings, fmt.Sprintf("Failed to load environment skill at %s: %s", entry.Path, "failed to read file: "+err.Error()))
			continue
		}
		metadataPath := remoteSkillMetadataPath(entry.Path)
		metadataContents := ""
		if remoteFiles[remoteNormalizePathKey(metadataPath)] {
			metadataContents, err = readRemoteEnvironmentText(ctx, caller, &nextID, metadataPath)
			if err != nil {
				if errors.Is(err, errSkillDiscoveryTimeout) {
					// Rust #70175/#70337: never expose a skill whose policy never
					// loaded.
					warnings = append(warnings, fmt.Sprintf("Failed to load environment skill at %s: %s", entry.Path, "timed out reading "+SkillMetadataFilename))
					continue
				}
				metadataContents = ""
			}
		}
		pluginNamespace := pluginDescriptor.Name
		if skillEntry, warning, ok := remoteSkillEntryFromContents(environmentID, entry.Path, contents, metadataContents, pluginNamespace); ok {
			if !skillMatchesCodexProductRestriction(&skillEntry) {
				continue
			}
			entries = append(entries, skillEntry)
		} else if strings.TrimSpace(warning) != "" {
			warnings = append(warnings, warning)
		}
	}
	sort.SliceStable(entries, func(i int, j int) bool {
		if entries[i].Name != entries[j].Name {
			return entries[i].Name < entries[j].Name
		}
		return entries[i].Path < entries[j].Path
	})
	return entries, warnings, nil
}

func readRemoteEnvironmentSkillText(ctx context.Context, record *EnvironmentRecord, resourcePath string) (string, error) {
	return readRemoteEnvironmentSkillTextWithSandbox(ctx, record, resourcePath, nil)
}

func readRemoteEnvironmentSkillTextWithSandbox(ctx context.Context, record *EnvironmentRecord, resourcePath string, sandboxContext *execserverclient.FileSystemSandboxContext) (string, error) {
	if record == nil {
		return "", errors.New("remote environment is unavailable")
	}
	// Rust #48575: a provisioned record's initial Noise connection gets the
	// fixed five-minute window, so the whole request is bounded by that window
	// and the dial is marked provisioned; ordinary records are unchanged.
	ctx, cancel := context.WithTimeout(ctx, environmentConnectDeadlineForRecord(record))
	defer cancel()
	var caller remoteEnvironmentFSCaller
	if record.NoiseProvider != nil {
		client, err := execserverclient.DialNoiseRendezvousClient(ctx, record.NoiseProvider, provisionedNoiseDialOptions(record, "codex-go"))
		if err != nil {
			return "", err
		}
		defer client.Close()
		caller = clientRemoteEnvironmentFSCaller{client: client}
	} else if recordUsesStdioTransport(record) {
		client, err := execserverclient.DialClientWithOptions(ctx, "", execServerClientOptions(record, "codex-go"))
		if err != nil {
			return "", err
		}
		defer client.Close()
		caller = clientRemoteEnvironmentFSCaller{client: client}
	} else {
		dial := func(dialCtx context.Context) (*websocket.Conn, error) {
			return dialRemoteSkillWebsocket(dialCtx, record)
		}
		conn, err := dial(ctx)
		if err != nil {
			return "", err
		}
		wsCaller := &websocketRemoteEnvironmentFSCaller{conn: conn, dial: dial}
		defer wsCaller.Close()
		caller = wsCaller
	}
	caller = sandboxedEnvironmentFSCaller{inner: caller, sandbox: sandboxContext}
	nextID := 2
	return readRemoteEnvironmentText(ctx, caller, &nextID, resourcePath)
}

func readLocalEnvironmentSkillTextWithSandbox(ctx context.Context, resourcePath string, sandboxContext *execserverclient.FileSystemSandboxContext) (string, error) {
	caller := sandboxedEnvironmentFSCaller{inner: localEnvironmentFSCaller{}, sandbox: sandboxContext}
	nextID := 1
	return readRemoteEnvironmentText(ctx, caller, &nextID, resourcePath)
}

func remoteEnvironmentSkillWalkWarnings(rootPath string, walk remoteFSWalkResponse) []string {
	warnings := make([]string, 0, len(walk.Errors)+1)
	for _, walkErr := range walk.Errors {
		path := strings.TrimSpace(walkErr.Path)
		if path == "" {
			path = rootPath
		}
		warnings = append(warnings, fmt.Sprintf("failed to scan skill path %s: %s", path, walkErr.Message))
	}
	if walk.Truncated {
		warnings = append(warnings, fmt.Sprintf("skills scan reached its traversal limit (root: %s)", rootPath))
	}
	return warnings
}

type remotePluginManifestCandidate struct {
	path     string
	priority int
	agent    bool
}

type remotePluginManifestName struct {
	Name string `json:"name"`
}

type remotePluginDescriptor struct {
	Root  string
	Name  string
	Agent bool
	// TimedOut records a stalled plugin manifest lookup. Falling back to an
	// unqualified name could bypass a name-based opt-out (Rust #70337).
	TimedOut bool
}

func remotePluginNamespacesFromInventory(ctx context.Context, caller remoteEnvironmentFSCaller, nextID *int, remoteFiles map[string]bool) map[string]remotePluginDescriptor {
	if len(remoteFiles) == 0 {
		return nil
	}
	candidates := map[string][]remotePluginManifestCandidate{}
	for path := range remoteFiles {
		root, priority, agentManifest, ok := remotePluginRootFromManifestPath(path)
		if !ok {
			continue
		}
		key := remoteNormalizePathKey(root)
		candidates[key] = append(candidates[key], remotePluginManifestCandidate{path: path, priority: priority, agent: agentManifest})
	}
	if len(candidates) == 0 {
		return nil
	}
	roots := make([]string, 0, len(candidates))
	for root := range candidates {
		roots = append(roots, root)
	}
	sort.Strings(roots)
	namespaces := make(map[string]remotePluginDescriptor, len(roots))
	for _, root := range roots {
		sort.SliceStable(candidates[root], func(i, j int) bool { return candidates[root][i].priority < candidates[root][j].priority })
		if descriptor, ok := remotePluginDescriptorFromCandidates(ctx, caller, nextID, root, candidates[root]); ok {
			namespaces[root] = descriptor
		}
	}
	if len(namespaces) == 0 {
		return nil
	}
	return namespaces
}

func remotePluginNamespacesFromRootAncestors(ctx context.Context, caller remoteEnvironmentFSCaller, nextID *int, rootPath string, existing map[string]remotePluginDescriptor) map[string]remotePluginDescriptor {
	current := remoteNormalizePathKey(rootPath)
	for i := 0; current != "" && i < 64; i++ {
		if _, ok := existing[current]; !ok {
			if descriptor, ok := remotePluginNamespaceForRoot(ctx, caller, nextID, current); ok {
				if existing == nil {
					existing = map[string]remotePluginDescriptor{}
				}
				existing[current] = descriptor
			}
		}
		parent := remoteNormalizePathKey(remoteSkillDir(current))
		if parent == "" || parent == current {
			break
		}
		current = parent
	}
	return existing
}

func remotePluginNamespaceForRoot(ctx context.Context, caller remoteEnvironmentFSCaller, nextID *int, pluginRoot string) (remotePluginDescriptor, bool) {
	candidates := make([]remotePluginManifestCandidate, 0, len(remoteDiscoverablePluginManifestPaths)+1)
	// Share the manifest lookup with the ownership classifier rather than
	// duplicating the metadata probe (Rust #51491 find_manifest).
	probe := remotePluginManifestProbe(ctx, caller, nextID)
	for priority, relativePath := range append([]string{remoteAgentPluginManifestPath}, remoteDiscoverablePluginManifestPaths...) {
		manifestPath := remoteJoin(pluginRoot, relativePath)
		exists, err := probe(manifestPath)
		if err != nil {
			if errors.Is(err, errSkillDiscoveryTimeout) {
				// Rust #70337: a timed-out probe stops the ancestor search.
				return remotePluginDescriptor{Root: remoteNormalizePathKey(pluginRoot), TimedOut: true}, true
			}
			continue
		}
		if !exists {
			continue
		}
		candidates = append(candidates, remotePluginManifestCandidate{path: manifestPath, priority: priority, agent: relativePath == remoteAgentPluginManifestPath})
	}
	return remotePluginDescriptorFromCandidates(ctx, caller, nextID, pluginRoot, candidates)
}

func remotePluginRootFromManifestPath(manifestPath string) (string, int, bool, bool) {
	normalized := remoteNormalizePathKey(manifestPath)
	parsed, err := url.Parse(normalized)
	// Match the longer legacy paths before the root plugin.json suffix. The
	// latter is otherwise also a suffix of .codex-plugin/plugin.json.
	paths := append([]string(nil), remoteDiscoverablePluginManifestPaths...)
	paths = append(paths, remoteAgentPluginManifestPath)
	for index, relativePath := range paths {
		priority := index + 1
		if relativePath == remoteAgentPluginManifestPath {
			priority = 0
		}
		suffix := "/" + relativePath
		if err == nil && parsed.Scheme != "" {
			cleanPath := "/" + strings.TrimPrefix(pathpkg.Clean(parsed.Path), "/")
			if !strings.HasSuffix(cleanPath, suffix) {
				continue
			}
			rootPath := strings.TrimSuffix(cleanPath, suffix)
			if rootPath == "" {
				rootPath = "/"
			}
			root := *parsed
			root.Path = rootPath
			root.RawPath = ""
			return root.String(), priority, relativePath == remoteAgentPluginManifestPath, true
		}
		cleanPath := strings.TrimPrefix(pathpkg.Clean(strings.ReplaceAll(normalized, "\\", "/")), "/")
		if cleanPath == relativePath {
			return ".", priority, relativePath == remoteAgentPluginManifestPath, true
		}
		if strings.HasSuffix(cleanPath, suffix) {
			root := strings.TrimSuffix(cleanPath, suffix)
			if root == "" {
				root = "."
			}
			return root, priority, relativePath == remoteAgentPluginManifestPath, true
		}
	}
	return "", 0, false, false
}

func remotePluginDescriptorFromCandidates(ctx context.Context, caller remoteEnvironmentFSCaller, nextID *int, pluginRoot string, candidates []remotePluginManifestCandidate) (remotePluginDescriptor, bool) {
	for _, candidate := range candidates {
		contents, err := readRemoteEnvironmentText(ctx, caller, nextID, candidate.path)
		if err != nil {
			if errors.Is(err, errSkillDiscoveryTimeout) {
				return remotePluginDescriptor{Root: remoteNormalizePathKey(pluginRoot), TimedOut: true}, true
			}
			continue
		}
		if candidate.agent {
			status, _ := plugin.AgentPluginSchemaStatusForContents([]byte(contents))
			switch status {
			case plugin.AgentPluginSchemaUnsupported:
				return remotePluginDescriptor{}, false
			case plugin.AgentPluginSchemaUnrelated:
				continue
			}
		}
		var manifest remotePluginManifestName
		if err := json.Unmarshal([]byte(contents), &manifest); err != nil {
			continue
		}
		name := strings.TrimSpace(manifest.Name)
		if name == "" {
			name = remotePluginNamespaceFallbackName(pluginRoot)
		}
		if name != "" {
			return remotePluginDescriptor{Root: remoteNormalizePathKey(pluginRoot), Name: name, Agent: candidate.agent}, true
		}
	}
	return remotePluginDescriptor{}, false
}

func remotePluginDescriptorForSkill(skillPath string, pluginNamespaces map[string]remotePluginDescriptor) (remotePluginDescriptor, bool) {
	if len(pluginNamespaces) == 0 {
		return remotePluginDescriptor{}, false
	}
	current := remoteNormalizePathKey(remoteSkillDir(skillPath))
	for {
		if descriptor, ok := pluginNamespaces[current]; ok {
			if descriptor.TimedOut || descriptor.Name != "" {
				return descriptor, true
			}
		}
		parent := remoteNormalizePathKey(remoteSkillDir(current))
		if parent == "" || parent == current {
			return remotePluginDescriptor{}, false
		}
		current = parent
	}
}

func remotePluginNamespaceForSkill(skillPath string, pluginNamespaces map[string]remotePluginDescriptor) string {
	descriptor, _ := remotePluginDescriptorForSkill(skillPath, pluginNamespaces)
	return descriptor.Name
}

func remoteAgentPluginDirectChildSkill(pluginRoot string, skillPath string) bool {
	root := strings.TrimSuffix(remoteNormalizePathKey(pluginRoot), "/")
	path := remoteNormalizePathKey(skillPath)
	prefix := root + "/"
	if root == "." {
		prefix = ""
	}
	if !strings.HasPrefix(path, prefix) {
		return false
	}
	relative := strings.TrimPrefix(path, prefix)
	parts := strings.Split(relative, "/")
	return len(parts) == 3 && parts[0] == "skills" && parts[1] != "" && parts[2] == SkillFilename
}

func remotePluginNamespaceFallbackName(pluginRoot string) string {
	name := remotePathBase(pluginRoot)
	if unescaped, err := url.PathUnescape(name); err == nil {
		name = unescaped
	}
	return firstNonEmpty(name, "plugin")
}

func callRemoteEnvironmentFS(ctx context.Context, conn *websocket.Conn, id int, method string, params any) (json.RawMessage, error) {
	if err := writeExecServerJSON(ctx, conn, &execServerJSONRPCRequest{
		JSONRPC: "2.0",
		ID:      id,
		Method:  method,
		Params:  params,
	}); err != nil {
		return nil, err
	}
	return readExecServerResponse(ctx, conn, id)
}

func readRemoteEnvironmentText(ctx context.Context, caller remoteEnvironmentFSCaller, nextID *int, path string) (string, error) {
	if nextID == nil {
		return "", fmt.Errorf("remote fs request id is nil")
	}
	metadata, err := getRemoteEnvironmentMetadata(ctx, caller, nextID, path)
	if err != nil {
		return "", err
	}
	if metadata == nil || !metadata.IsFile {
		return "", fmt.Errorf("environment skill resource is not a file: %s", path)
	}
	if metadata.Size > maxExecutorSkillResourceBytes {
		return "", fmt.Errorf("environment skill resource %s exceeds %d bytes", path, maxExecutorSkillResourceBytes)
	}
	if client, bounded := remoteEnvironmentStreamingClient(caller); client != nil {
		if bounded {
			return readBoundedClientEnvironmentTextStream(ctx, client, path, metadata.Size)
		}
		return readClientEnvironmentTextStream(ctx, client, path, metadata.Size)
	}
	id := *nextID
	*nextID = *nextID + 1
	raw, err := caller.Call(ctx, id, "fs/readFile", map[string]any{"path": path})
	if err != nil {
		return "", err
	}
	var response remoteFSReadFileResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		return "", err
	}
	data, err := base64.StdEncoding.DecodeString(response.DataBase64)
	if err != nil {
		return "", err
	}
	if len(data) > maxExecutorSkillResourceBytes {
		return "", fmt.Errorf("environment skill resource %s exceeds %d bytes", path, maxExecutorSkillResourceBytes)
	}
	return string(data), nil
}

// remoteEnvironmentStreamingClient finds the multiplexed exec-server client
// behind the skill discovery wrappers, so executor reads keep streaming through
// fs/open and fs/readBlock (Rust #39620). bounded reports that the caller chain
// carries the discovery timeout wrapper, which also bounds the streamed read;
// resource reads outside discovery keep Rust's unbounded read_file_stream.
func remoteEnvironmentStreamingClient(caller remoteEnvironmentFSCaller) (*execserverclient.Client, bool) {
	switch typed := caller.(type) {
	case clientRemoteEnvironmentFSCaller:
		if typed.client != nil {
			return typed.client, false
		}
	case sandboxedEnvironmentFSCaller:
		return remoteEnvironmentStreamingClient(typed.inner)
	case skillDiscoveryTimeoutCaller:
		client, _ := remoteEnvironmentStreamingClient(typed.inner)
		return client, client != nil
	}
	return nil, false
}

// readBoundedClientEnvironmentTextStream applies the discovery deadline to the
// streaming read (Rust #70175/#70337 read_discovery_file).
func readBoundedClientEnvironmentTextStream(ctx context.Context, client *execserverclient.Client, path string, size int64) (string, error) {
	if skillDiscoveryTimeout <= 0 {
		return readClientEnvironmentTextStream(ctx, client, path, size)
	}
	readCtx, cancel := context.WithTimeout(ctx, skillDiscoveryTimeout)
	defer cancel()
	contents, err := readClientEnvironmentTextStream(readCtx, client, path, size)
	if err != nil && ctx.Err() == nil && errors.Is(readCtx.Err(), context.DeadlineExceeded) {
		return "", errSkillDiscoveryTimeout
	}
	return contents, err
}

// readClientEnvironmentTextStream reads a remote environment file through the
// streaming fs/open + fs/readBlock path (Rust #39620), enforcing the per-file
// limit incrementally as chunks arrive so oversized files stop early.
func readClientEnvironmentTextStream(ctx context.Context, client *execserverclient.Client, path string, size int64) (string, error) {
	if client == nil || strings.TrimSpace(path) == "" {
		return "", errors.New("environment skill streaming read requires a client and path")
	}
	if size > maxExecutorSkillResourceBytes {
		return "", fmt.Errorf("environment skill resource %s exceeds %d bytes", path, maxExecutorSkillResourceBytes)
	}
	stream, err := client.FSReadFileStream(ctx, &execserverclient.FSReadFileParams{Path: path})
	if err != nil {
		return "", err
	}
	defer stream.Close(ctx)
	var builder strings.Builder
	for {
		chunk, done, err := stream.Next(ctx)
		if err != nil {
			return "", err
		}
		if len(chunk) > 0 {
			if builder.Len()+len(chunk) > maxExecutorSkillResourceBytes {
				return "", fmt.Errorf("environment skill resource %s exceeds %d bytes", path, maxExecutorSkillResourceBytes)
			}
			builder.Write(chunk)
		}
		if done {
			break
		}
	}
	if builder.Len() > maxExecutorSkillResourceBytes {
		return "", fmt.Errorf("environment skill resource %s exceeds %d bytes", path, maxExecutorSkillResourceBytes)
	}
	return builder.String(), nil
}

func getRemoteEnvironmentMetadata(ctx context.Context, caller remoteEnvironmentFSCaller, nextID *int, path string) (*remoteFSGetMetadataResponse, error) {
	if nextID == nil {
		return nil, fmt.Errorf("remote fs request id is nil")
	}
	id := *nextID
	*nextID = *nextID + 1
	raw, err := caller.Call(ctx, id, "fs/getMetadata", map[string]any{"path": path})
	if err != nil {
		return nil, err
	}
	var response remoteFSGetMetadataResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

func remoteSkillEntryFromContents(environmentID string, skillPath string, contents string, metadataContents string, pluginNamespace string) (SkillsListEntry, string, bool) {
	defaultName := remoteSkillDefaultName(skillPath)
	parsed, err := parseSkillFrontmatterResult(contents, defaultName)
	if err != nil {
		return SkillsListEntry{}, fmt.Sprintf("Failed to load environment skill at %s: %s", skillPath, err), false
	}
	name := parsed.Name
	if pluginNamespace != "" {
		name = pluginNamespace + ":" + name
	}
	if len([]rune(name)) > skillMaxQualifiedNameLen {
		return SkillsListEntry{}, fmt.Sprintf("Failed to load environment skill at %s: %s", skillPath, invalidSkillFieldError("qualified name", skillMaxQualifiedNameLen)), false
	}
	entry := SkillsListEntry{
		Name:             name,
		Path:             remoteSkillSourcePath(environmentID, skillPath),
		Scope:            "environment",
		Description:      parsed.Description,
		ShortDescription: parsed.ShortDescription,
		Enabled:          true,
		Contents:         contents,
		EnvironmentID:    environmentID,
		SourcePath:       skillPath,
	}
	if strings.TrimSpace(metadataContents) != "" {
		var parsed skillMetadataFile
		if err := yaml.Unmarshal([]byte(metadataContents), &parsed); err == nil && skillMetadataProductsValid(parsed.Policy) {
			entry.Dependencies = resolveSkillDependencies(parsed.Dependencies)
			entry.Policy = resolveSkillPolicy(parsed.Policy)
		}
	}
	return entry, "", true
}

func remoteSkillMetadataPath(skillPath string) string {
	return remoteJoin(remoteSkillDir(skillPath), SkillMetadataDir, SkillMetadataFilename)
}

func remoteSkillSourcePath(environmentID string, skillPath string) string {
	environmentID = strings.TrimSpace(environmentID)
	if environmentID == "" {
		return skillPath
	}
	parsed, err := url.Parse(skillPath)
	if err == nil && parsed.Scheme != "" {
		path := parsed.EscapedPath()
		if path == "" {
			path = "/" + strings.TrimPrefix(parsed.Opaque, "/")
		}
		return "environment://" + url.PathEscape(environmentID) + path
	}
	cleaned := pathpkg.Clean(strings.ReplaceAll(skillPath, "\\", "/"))
	pathURL := url.URL{Path: "/" + strings.TrimPrefix(cleaned, "/")}
	return "environment://" + url.PathEscape(environmentID) + pathURL.EscapedPath()
}

func remoteSkillDir(path string) string {
	parsed, err := url.Parse(path)
	if err == nil && parsed.Scheme != "" {
		parsed.Path = pathpkg.Dir(parsed.Path)
		parsed.RawPath = ""
		return parsed.String()
	}
	return pathpkg.Dir(strings.ReplaceAll(path, "\\", "/"))
}

func remotePathBase(path string) string {
	parsed, err := url.Parse(path)
	if err == nil && parsed.Scheme != "" {
		return pathpkg.Base(parsed.Path)
	}
	return pathpkg.Base(strings.ReplaceAll(path, "\\", "/"))
}

func remoteSkillDefaultName(skillPath string) string {
	dir := remoteSkillDir(skillPath)
	name := remotePathBase(dir)
	if unescaped, err := url.PathUnescape(name); err == nil {
		name = unescaped
	}
	return firstNonEmpty(name, "skill")
}

func remoteNormalizePathKey(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	parsed, err := url.Parse(path)
	if err == nil && parsed.Scheme != "" {
		cleaned := pathpkg.Clean(parsed.Path)
		if cleaned == "." {
			cleaned = "/"
		}
		if !strings.HasPrefix(cleaned, "/") {
			cleaned = "/" + cleaned
		}
		parsed.Path = cleaned
		parsed.RawPath = ""
		return parsed.String()
	}
	return pathpkg.Clean(strings.ReplaceAll(path, "\\", "/"))
}

func remoteJoin(base string, parts ...string) string {
	parsed, err := url.Parse(base)
	if err == nil && parsed.Scheme != "" {
		segments := []string{parsed.Path}
		segments = append(segments, parts...)
		parsed.Path = pathpkg.Join(segments...)
		parsed.RawPath = ""
		return parsed.String()
	}
	segments := []string{strings.ReplaceAll(base, "\\", "/")}
	segments = append(segments, parts...)
	return pathpkg.Join(segments...)
}
