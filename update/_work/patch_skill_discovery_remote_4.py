import sys
sys.path.insert(0, "update/_work")
from patchlib import replace_once

P = "appserver/skills_remote.go"

replace_once(
    P,
    """\tif client := remoteEnvironmentStreamingClient(caller); client != nil {
\t\treturn readBoundedClientEnvironmentTextStream(ctx, client, path, metadata.Size)
\t}
""",
    """\tif client, bounded := remoteEnvironmentStreamingClient(caller); client != nil {
\t\tif bounded {
\t\t\treturn readBoundedClientEnvironmentTextStream(ctx, client, path, metadata.Size)
\t\t}
\t\treturn readClientEnvironmentTextStream(ctx, client, path, metadata.Size)
\t}
""",
)

replace_once(
    P,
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
""",
    """// remoteEnvironmentStreamingClient finds the multiplexed exec-server client
// behind the skill discovery wrappers, so executor reads keep streaming through
// fs/open and fs/readBlock (Rust #39620). bounded reports that the caller chain
// carries the discovery timeout wrapper, which also bounds the streamed read;
// resource reads outside discovery keep Rust's unbounded read_file_stream.
func remoteEnvironmentStreamingClient(caller remoteEnvironmentFSCaller) (*execserverclient.Client, bool) {
\tswitch typed := caller.(type) {
\tcase clientRemoteEnvironmentFSCaller:
\t\tif typed.client != nil {
\t\t\treturn typed.client, false
\t\t}
\tcase sandboxedEnvironmentFSCaller:
\t\treturn remoteEnvironmentStreamingClient(typed.inner)
\tcase skillDiscoveryTimeoutCaller:
\t\tclient, _ := remoteEnvironmentStreamingClient(typed.inner)
\t\treturn client, client != nil
\t}
\treturn nil, false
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
""",
)
print("done")
