import sys
sys.path.insert(0, "update/_work")
from patchlib import replace_once

P = "appserver/skills_remote.go"

# 1. websocket caller: retire the socket on transport failure and redial.
replace_once(
    P,
    """type websocketRemoteEnvironmentFSCaller struct {
\tconn *websocket.Conn
}

func (c websocketRemoteEnvironmentFSCaller) Call(ctx context.Context, id int, method string, params any) (json.RawMessage, error) {
\treturn callRemoteEnvironmentFS(ctx, c.conn, id, method, params)
}
""",
    """// websocketRemoteEnvironmentFSCaller speaks the exec-server filesystem methods
// over one websocket. Rust #70175/#70337: a stalled call retires the socket so
// later lookups reconnect instead of reading a dead connection, which keeps the
// healthy skills of the same root loading.
type websocketRemoteEnvironmentFSCaller struct {
\tconn *websocket.Conn
\tdial func(ctx context.Context) (*websocket.Conn, error)
}

func (c *websocketRemoteEnvironmentFSCaller) Call(ctx context.Context, id int, method string, params any) (json.RawMessage, error) {
\tif c.conn == nil {
\t\tif c.dial == nil {
\t\t\treturn nil, errors.New("websocket exec-server connection is unavailable")
\t\t}
\t\tconn, err := c.dial(ctx)
\t\tif err != nil {
\t\t\treturn nil, err
\t\t}
\t\tc.conn = conn
\t}
\traw, err := callRemoteEnvironmentFS(ctx, c.conn, id, method, params)
\tif err != nil {
\t\tvar rpcErr *execServerRPCError
\t\tif !errors.As(err, &rpcErr) {
\t\t\t// Transport failures, including a per-call deadline that closed the
\t\t\t// socket, leave the connection unusable for the next lookup.
\t\t\t_ = c.conn.CloseNow()
\t\t\tc.conn = nil
\t\t}
\t\treturn nil, err
\t}
\treturn raw, nil
}

func (c *websocketRemoteEnvironmentFSCaller) Close() {
\tif c == nil || c.conn == nil {
\t\treturn
\t}
\t_ = c.conn.Close(websocket.StatusNormalClosure, "")
\tc.conn = nil
}
""",
)

# 2. dial helper + caller construction.
replace_once(
    P,
    """\t} else {
\t\tconn, _, err := websocket.Dial(ctx, record.ExecServerURL, execServerDialOptions(record))
\t\tif err != nil {
\t\t\treturn nil, nil, err
\t\t}
\t\tdefer conn.Close(websocket.StatusNormalClosure, "")
\t\tif err := writeExecServerJSON(ctx, conn, &execServerJSONRPCRequest{
\t\t\tJSONRPC: "2.0",
\t\t\tID:      1,
\t\t\tMethod:  "initialize",
\t\t\tParams: map[string]any{
\t\t\t\t"clientName": "codex-go",
\t\t\t},
\t\t}); err != nil {
\t\t\treturn nil, nil, err
\t\t}
\t\tif _, err := readExecServerResponse(ctx, conn, 1); err != nil {
\t\t\treturn nil, nil, err
\t\t}
\t\tif err := writeExecServerJSON(ctx, conn, &execServerJSONRPCRequest{
\t\t\tJSONRPC: "2.0",
\t\t\tMethod:  "initialized",
\t\t}); err != nil {
\t\t\treturn nil, nil, err
\t\t}
\t\tcaller = websocketRemoteEnvironmentFSCaller{conn: conn}
\t}
\treturn discoverEnvironmentSkillsWithCaller(ctx, record.EnvironmentID, rootPath, caller, sandboxContext)
}
""",
    """\t} else {
\t\tdial := func(dialCtx context.Context) (*websocket.Conn, error) {
\t\t\treturn dialRemoteSkillWebsocket(dialCtx, record)
\t\t}
\t\tconn, err := dial(ctx)
\t\tif err != nil {
\t\t\treturn nil, nil, err
\t\t}
\t\twsCaller := &websocketRemoteEnvironmentFSCaller{conn: conn, dial: dial}
\t\tdefer wsCaller.Close()
\t\tcaller = wsCaller
\t}
\treturn discoverEnvironmentSkillsWithCaller(ctx, record.EnvironmentID, rootPath, caller, sandboxContext)
}

// dialRemoteSkillWebsocket opens the exec-server socket and completes the
// initialize handshake used by the executor skill filesystem calls.
func dialRemoteSkillWebsocket(ctx context.Context, record *EnvironmentRecord) (*websocket.Conn, error) {
\tconn, _, err := websocket.Dial(ctx, record.ExecServerURL, execServerDialOptions(record))
\tif err != nil {
\t\treturn nil, err
\t}
\tif err := writeExecServerJSON(ctx, conn, &execServerJSONRPCRequest{
\t\tJSONRPC: "2.0",
\t\tID:      1,
\t\tMethod:  "initialize",
\t\tParams: map[string]any{
\t\t\t"clientName": "codex-go",
\t\t},
\t}); err != nil {
\t\t_ = conn.CloseNow()
\t\treturn nil, err
\t}
\tif _, err := readExecServerResponse(ctx, conn, 1); err != nil {
\t\t_ = conn.CloseNow()
\t\treturn nil, err
\t}
\tif err := writeExecServerJSON(ctx, conn, &execServerJSONRPCRequest{
\t\tJSONRPC: "2.0",
\t\tMethod:  "initialized",
\t}); err != nil {
\t\t_ = conn.CloseNow()
\t\treturn nil, err
\t}
\treturn conn, nil
}

// skillDiscoveryTimeoutCaller bounds every executor skill filesystem call with
// the discovery deadline (Rust #70175/#70337 with_discovery_timeout), so a
// stalled lookup skips only the affected root or skill.
type skillDiscoveryTimeoutCaller struct {
\tinner remoteEnvironmentFSCaller
}

func (c skillDiscoveryTimeoutCaller) Call(ctx context.Context, id int, method string, params any) (json.RawMessage, error) {
\tif skillDiscoveryTimeout <= 0 {
\t\treturn c.inner.Call(ctx, id, method, params)
\t}
\tcallCtx, cancel := context.WithTimeout(ctx, skillDiscoveryTimeout)
\tdefer cancel()
\ttype callOutcome struct {
\t\traw json.RawMessage
\t\terr error
\t}
\tresults := make(chan callOutcome, 1)
\tgo func() {
\t\traw, err := c.inner.Call(callCtx, id, method, params)
\t\tresults <- callOutcome{raw: raw, err: err}
\t}()
\tselect {
\tcase result := <-results:
\t\tif result.err != nil && ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
\t\t\treturn nil, errSkillDiscoveryTimeout
\t\t}
\t\treturn result.raw, result.err
\tcase <-callCtx.Done():
\t\tif err := ctx.Err(); err != nil {
\t\t\treturn nil, err
\t\t}
\t\treturn nil, errSkillDiscoveryTimeout
\t}
}
""",
)

# 3. apply the timeout wrapper and handle a stalled walk like Rust.
replace_once(
    P,
    """\tcaller = sandboxedEnvironmentFSCaller{inner: caller, sandbox: sandboxContext}
\twalkRaw, err := caller.Call(ctx, 2, "fs/walk", map[string]any{""",
    """\tcaller = skillDiscoveryTimeoutCaller{inner: sandboxedEnvironmentFSCaller{inner: caller, sandbox: sandboxContext}}
\twalkRaw, err := caller.Call(ctx, 2, "fs/walk", map[string]any{""",
)

replace_once(
    P,
    """\tif err != nil {
\t\treturn nil, nil, err
\t}
\tvar walk remoteFSWalkResponse
""",
    """\tif err != nil {
\t\tif errors.Is(err, errSkillDiscoveryTimeout) {
\t\t\t// Rust #70175: a stalled root walk warns and skips the root.
\t\t\treturn nil, []string{fmt.Sprintf("failed to walk skills root %s: %s", rootPath, err.Error())}, nil
\t\t}
\t\treturn nil, nil, err
\t}
\tvar walk remoteFSWalkResponse
""",
)

# 4. namespace timeout: skip skills that would otherwise lose their namespace.
replace_once(
    P,
    """type remotePluginDescriptor struct {
\tRoot  string
\tName  string
\tAgent bool
}
""",
    """type remotePluginDescriptor struct {
\tRoot  string
\tName  string
\tAgent bool
\t// TimedOut records a stalled plugin manifest lookup. Falling back to an
\t// unqualified name could bypass a name-based opt-out (Rust #70337).
\tTimedOut bool
}
""",
)

replace_once(
    P,
    """\t\tpluginDescriptor, _ := remotePluginDescriptorForSkill(entry.Path, pluginNamespaces)
\t\tif pluginDescriptor.Agent && !remoteAgentPluginDirectChildSkill(pluginDescriptor.Root, entry.Path) {
\t\t\tcontinue
\t\t}
\t\tcontents, err := readRemoteEnvironmentText(ctx, caller, &nextID, entry.Path)
\t\tif err != nil {
\t\t\treturn nil, warnings, err
\t\t}
\t\tmetadataPath := remoteSkillMetadataPath(entry.Path)
\t\tmetadataContents := ""
\t\tif remoteFiles[remoteNormalizePathKey(metadataPath)] {
\t\t\tmetadataContents, _ = readRemoteEnvironmentText(ctx, caller, &nextID, metadataPath)
\t\t}
""",
    """\t\tpluginDescriptor, _ := remotePluginDescriptorForSkill(entry.Path, pluginNamespaces)
\t\tif pluginDescriptor.TimedOut {
\t\t\t// Rust #70337: a timed-out manifest lookup skips the skill instead
\t\t\t// of exposing it without its plugin namespace.
\t\t\twarnings = append(warnings, fmt.Sprintf("Failed to load environment skill at %s: %s", entry.Path, "timed out reading plugin manifest"))
\t\t\tcontinue
\t\t}
\t\tif pluginDescriptor.Agent && !remoteAgentPluginDirectChildSkill(pluginDescriptor.Root, entry.Path) {
\t\t\tcontinue
\t\t}
\t\tcontents, err := readRemoteEnvironmentText(ctx, caller, &nextID, entry.Path)
\t\tif err != nil {
\t\t\t// Rust #70175: a stalled or unreadable SKILL.md reports the skill
\t\t\t// and lets its healthy siblings keep loading.
\t\t\twarnings = append(warnings, fmt.Sprintf("Failed to load environment skill at %s: %s", entry.Path, "failed to read file: "+err.Error()))
\t\t\tcontinue
\t\t}
\t\tmetadataPath := remoteSkillMetadataPath(entry.Path)
\t\tmetadataContents := ""
\t\tif remoteFiles[remoteNormalizePathKey(metadataPath)] {
\t\t\tmetadataContents, err = readRemoteEnvironmentText(ctx, caller, &nextID, metadataPath)
\t\t\tif err != nil {
\t\t\t\tif errors.Is(err, errSkillDiscoveryTimeout) {
\t\t\t\t\t// Rust #70175/#70337: never expose a skill whose policy never
\t\t\t\t\t// loaded.
\t\t\t\t\twarnings = append(warnings, fmt.Sprintf("Failed to load environment skill at %s: %s", entry.Path, "timed out reading "+SkillMetadataFilename))
\t\t\t\t\tcontinue
\t\t\t\t}
\t\t\t\tmetadataContents = ""
\t\t\t}
\t\t}
""",
)

# 5. namespace probes/reads report a timeout instead of falling back.
replace_once(
    P,
    """\tfor priority, relativePath := range append([]string{remoteAgentPluginManifestPath}, remoteDiscoverablePluginManifestPaths...) {
\t\tmanifestPath := remoteJoin(pluginRoot, relativePath)
\t\texists, err := probe(manifestPath)
\t\tif err != nil || !exists {
\t\t\tcontinue
\t\t}
""",
    """\tfor priority, relativePath := range append([]string{remoteAgentPluginManifestPath}, remoteDiscoverablePluginManifestPaths...) {
\t\tmanifestPath := remoteJoin(pluginRoot, relativePath)
\t\texists, err := probe(manifestPath)
\t\tif err != nil {
\t\t\tif errors.Is(err, errSkillDiscoveryTimeout) {
\t\t\t\t// Rust #70337: a timed-out probe stops the ancestor search.
\t\t\t\treturn remotePluginDescriptor{Root: remoteNormalizePathKey(pluginRoot), TimedOut: true}, true
\t\t\t}
\t\t\tcontinue
\t\t}
\t\tif !exists {
\t\t\tcontinue
\t\t}
""",
)

replace_once(
    P,
    """\tfor _, candidate := range candidates {
\t\tcontents, err := readRemoteEnvironmentText(ctx, caller, nextID, candidate.path)
\t\tif err != nil {
\t\t\tcontinue
\t\t}
""",
    """\tfor _, candidate := range candidates {
\t\tcontents, err := readRemoteEnvironmentText(ctx, caller, nextID, candidate.path)
\t\tif err != nil {
\t\t\tif errors.Is(err, errSkillDiscoveryTimeout) {
\t\t\t\treturn remotePluginDescriptor{Root: remoteNormalizePathKey(pluginRoot), TimedOut: true}, true
\t\t\t}
\t\t\tcontinue
\t\t}
""",
)

replace_once(
    P,
    """\tcurrent := remoteNormalizePathKey(remoteSkillDir(skillPath))
\tfor {
\t\tif descriptor, ok := pluginNamespaces[current]; ok && descriptor.Name != "" {
\t\t\treturn descriptor, true
\t\t}
""",
    """\tcurrent := remoteNormalizePathKey(remoteSkillDir(skillPath))
\tfor {
\t\tif descriptor, ok := pluginNamespaces[current]; ok {
\t\t\tif descriptor.TimedOut || descriptor.Name != "" {
\t\t\t\treturn descriptor, true
\t\t\t}
\t\t}
""",
)
print("done")
