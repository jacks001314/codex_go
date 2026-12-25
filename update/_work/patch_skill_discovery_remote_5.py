import sys
sys.path.insert(0, "update/_work")
from patchlib import replace_once

P = "appserver/skills_remote.go"

replace_once(
    P,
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
    """// websocketRemoteEnvironmentFSCaller speaks the exec-server filesystem methods
// over one websocket. Rust #70175/#70337: a stalled call retires the socket so
// later lookups reconnect instead of reading a dead connection, which keeps the
// healthy skills of the same root loading.
type websocketRemoteEnvironmentFSCaller struct {
\tmu   sync.Mutex
\tconn *websocket.Conn
\tdial func(ctx context.Context) (*websocket.Conn, error)
}

func (c *websocketRemoteEnvironmentFSCaller) Call(ctx context.Context, id int, method string, params any) (json.RawMessage, error) {
\tconn, err := c.connection(ctx)
\tif err != nil {
\t\treturn nil, err
\t}
\traw, err := callRemoteEnvironmentFS(ctx, conn, id, method, params)
\tif err != nil {
\t\tvar rpcErr *execServerRPCError
\t\tif !errors.As(err, &rpcErr) {
\t\t\t// Transport failures, including a per-call deadline that closed the
\t\t\t// socket, leave the connection unusable for the next lookup.
\t\t\tc.drop(conn)
\t\t}
\t\treturn nil, err
\t}
\treturn raw, nil
}

func (c *websocketRemoteEnvironmentFSCaller) connection(ctx context.Context) (*websocket.Conn, error) {
\tc.mu.Lock()
\tdefer c.mu.Unlock()
\tif c.conn != nil {
\t\treturn c.conn, nil
\t}
\tif c.dial == nil {
\t\treturn nil, errors.New("websocket exec-server connection is unavailable")
\t}
\tconn, err := c.dial(ctx)
\tif err != nil {
\t\treturn nil, err
\t}
\tc.conn = conn
\treturn conn, nil
}

// drop retires conn after a transport failure. A call that was abandoned on a
// timeout must not clobber a connection a later lookup already redialed.
func (c *websocketRemoteEnvironmentFSCaller) drop(conn *websocket.Conn) {
\tc.mu.Lock()
\tif c.conn == conn {
\t\tc.conn = nil
\t}
\tc.mu.Unlock()
\tif conn != nil {
\t\t_ = conn.CloseNow()
\t}
}

func (c *websocketRemoteEnvironmentFSCaller) Retire() {
\tc.mu.Lock()
\tconn := c.conn
\tc.conn = nil
\tc.mu.Unlock()
\tif conn != nil {
\t\t_ = conn.CloseNow()
\t}
}

func (c *websocketRemoteEnvironmentFSCaller) Close() {
\tc.mu.Lock()
\tconn := c.conn
\tc.conn = nil
\tc.mu.Unlock()
\tif conn != nil {
\t\t_ = conn.Close(websocket.StatusNormalClosure, "")
\t}
}
""",
)

# timeout wrapper must retire a stalled transport so the next call redials.
replace_once(
    P,
    """\tselect {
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
    """\tselect {
\tcase result := <-results:
\t\tif result.err != nil && ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
\t\t\tretireEnvironmentFSCaller(c.inner)
\t\t\treturn nil, errSkillDiscoveryTimeout
\t\t}
\t\treturn result.raw, result.err
\tcase <-callCtx.Done():
\t\tif err := ctx.Err(); err != nil {
\t\t\treturn nil, err
\t\t}
\t\tretireEnvironmentFSCaller(c.inner)
\t\treturn nil, errSkillDiscoveryTimeout
\t}
}

// environmentFSCallerRetirer is implemented by transports that must drop a
// connection a stalled lookup left unusable.
type environmentFSCallerRetirer interface {
\tRetire()
}

func retireEnvironmentFSCaller(caller remoteEnvironmentFSCaller) {
\tswitch typed := caller.(type) {
\tcase environmentFSCallerRetirer:
\t\ttyped.Retire()
\tcase sandboxedEnvironmentFSCaller:
\t\tretireEnvironmentFSCaller(typed.inner)
\t}
}
""",
)

replace_once(
    P,
    """\t"sort"
\t"strings"
""",
    """\t"sort"
\t"strings"
\t"sync"
""",
)
print("done")
