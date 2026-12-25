import sys
sys.path.insert(0, "update/_work")
from patchlib import replace_once

P = "appserver/skills_remote.go"

replace_once(
    P,
    """\tif streamCaller, ok := caller.(clientRemoteEnvironmentFSCaller); ok && streamCaller.client != nil {
\t\treturn readClientEnvironmentTextStream(ctx, streamCaller.client, path, metadata.Size)
\t}
""",
    """\tif client := remoteEnvironmentStreamingClient(caller); client != nil {
\t\treturn readBoundedClientEnvironmentTextStream(ctx, client, path, metadata.Size)
\t}
""",
)

replace_once(
    P,
    """// readClientEnvironmentTextStream reads a remote environment file through the
""",
    """// remoteEnvironmentStreamingClient finds the multiplexed exec-server client
// behind the skill discovery wrappers, so executor reads keep streaming through
// fs/open and fs/readBlock (Rust #39620) while staying bounded.
func remoteEnvironmentStreamingClient(caller remoteEnvironmentFSCaller) *execserverclient.Client {
\tswitch typed := caller.(type) {
\tcase clientRemoteEnvironmentFSCaller:
\t\tif typed.client != nil {
\t\t\treturn typed.client
\t\t}
\tcase sandboxedEnvironmentFSCaller:
\t\treturn remoteEnvironmentStreamingClient(typed.inner)
\tcase skillDiscoveryTimeoutCaller:
\t\treturn remoteEnvironmentStreamingClient(typed.inner)
\t}
\treturn nil
}

// readBoundedClientEnvironmentTextStream applies the discovery deadline to the
// streaming read (Rust #70175/#70337 read_discovery_file).
func readBoundedClientEnvironmentTextStream(ctx context.Context, client *execserverclient.Client, path string, size int64) (string, error) {
\tif skillDiscoveryTimeout <= 0 {
\t\treturn readClientEnvironmentTextStream(ctx, client, path, size)
\t}
\treadCtx, cancel := context.WithTimeout(ctx, skillDiscoveryTimeout)
\tdefer cancel()
\tcontents, err := readClientEnvironmentTextStream(readCtx, client, path, size)
\tif err != nil && ctx.Err() == nil && errors.Is(readCtx.Err(), context.DeadlineExceeded) {
\t\treturn "", errSkillDiscoveryTimeout
\t}
\treturn contents, err
}

// readClientEnvironmentTextStream reads a remote environment file through the
""",
)
print("done")
