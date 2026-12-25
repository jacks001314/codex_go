import sys
sys.path.insert(0, "update/_work")
from patchlib import replace_once

P = "appserver/skills_remote.go"

replace_once(
    P,
    """\t} else {
\t\tconn, _, err := websocket.Dial(ctx, record.ExecServerURL, execServerDialOptions(record))
\t\tif err != nil {
\t\t\treturn "", err
\t\t}
\t\tdefer conn.Close(websocket.StatusNormalClosure, "")
\t\tif err := writeExecServerJSON(ctx, conn, &execServerJSONRPCRequest{JSONRPC: "2.0", ID: 1, Method: "initialize", Params: map[string]any{"clientName": "codex-go"}}); err != nil {
\t\t\treturn "", err
\t\t}
\t\tif _, err := readExecServerResponse(ctx, conn, 1); err != nil {
\t\t\treturn "", err
\t\t}
\t\tif err := writeExecServerJSON(ctx, conn, &execServerJSONRPCRequest{JSONRPC: "2.0", Method: "initialized"}); err != nil {
\t\t\treturn "", err
\t\t}
\t\tcaller = websocketRemoteEnvironmentFSCaller{conn: conn}
\t}
""",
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
)
print("done")
