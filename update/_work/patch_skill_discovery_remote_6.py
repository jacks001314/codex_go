import sys
sys.path.insert(0, "update/_work")
from patchlib import replace_once

P = "appserver/skills_remote.go"

replace_once(
    P,
    """\t} else {
\t\tconn, err := dialRemoteSkillWebsocket(ctx, record)
\t\tif err != nil {
\t\t\treturn "", err
\t\t}
\t\twsCaller := &websocketRemoteEnvironmentFSCaller{conn: conn}
\t\tdefer wsCaller.Close()
\t\tcaller = wsCaller
\t}
""",
    """\t} else {
\t\tdial := func(dialCtx context.Context) (*websocket.Conn, error) {
\t\t\treturn dialRemoteSkillWebsocket(dialCtx, record)
\t\t}
\t\tconn, err := dial(ctx)
\t\tif err != nil {
\t\t\treturn "", err
\t\t}
\t\twsCaller := &websocketRemoteEnvironmentFSCaller{conn: conn, dial: dial}
\t\tdefer wsCaller.Close()
\t\tcaller = wsCaller
\t}
""",
)
print("done")
