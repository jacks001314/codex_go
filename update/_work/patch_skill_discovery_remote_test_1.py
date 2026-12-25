import pathlib

content = '''package appserver

import (
\t"context"
\t"encoding/base64"
\t"encoding/json"
\t"fmt"
\t"strings"
\t"testing"
)

// stallingEnvironmentFSCaller mirrors Rust #70175/#70337 RecordingFileSystem
// for the executor skill loader: named paths and methods stall until the call
// deadline, while every other lookup behaves like a small in-memory executor.
type stallingEnvironmentFSCaller struct {
\tfiles      map[string]string
\tblockRead  map[string]bool
\tblockWalk  bool
\tisDirPaths map[string]bool
}

func (c *stallingEnvironmentFSCaller) Call(ctx context.Context, _ int, method string, params any) (json.RawMessage, error) {
\tencoded, err := json.Marshal(params)
\tif err != nil {
\t\treturn nil, err
\t}
\tvar values map[string]any
\tif err := json.Unmarshal(encoded, &values); err != nil {
\t\treturn nil, err
\t}
\tpath, _ := values["path"].(string)
\tswitch method {
\tcase "fs/walk":
\t\tif c.blockWalk {
\t\t\t<-ctx.Done()
\t\t\treturn nil, ctx.Err()
\t\t}
\t\treturn c.walk(path)
\tcase "fs/getMetadata":
\t\t_, ok := c.files[path]
\t\treturn json.Marshal(map[string]any{"isFile": ok, "isDirectory": c.isDirPaths[path], "isSymlink": false})
\tcase "fs/readFile":
\t\tif c.blockRead[path] {
\t\t\t<-ctx.Done()
\t\t\treturn nil, ctx.Err()
\t\t}
\t\tcontents, ok := c.files[path]
\t\tif !ok {
\t\t\treturn nil, fmt.Errorf("missing test file %s", path)
\t\t}
\t\treturn json.Marshal(map[string]any{"dataBase64": base64.StdEncoding.EncodeToString([]byte(contents))})
\tdefault:
\t\treturn nil, fmt.Errorf("unsupported method %s", method)
\t}
}

func (c *stallingEnvironmentFSCaller) walk(root string) (json.RawMessage, error) {
\tentries := make([]map[string]any, 0, len(c.files))
\tfor path := range c.files {
\t\tif !strings.HasPrefix(path, root+"/") {
\t\t\tcontinue
\t\t}
\t\tentries = append(entries, map[string]any{"path": path, "kind": "file"})
\t}
\treturn json.Marshal(map[string]any{"entries": entries, "errors": []any{}, "truncated": false})
}

func newStallingEnvironmentFSCaller(files map[string]string) *stallingEnvironmentFSCaller {
\treturn &stallingEnvironmentFSCaller{
\t\tfiles:      files,
\t\tblockRead:  map[string]bool{},
\t\tisDirPaths: map[string]bool{},
\t}
}

// Rust #70175: a stalled executor root walk warns and skips the root instead
// of failing the whole discovery.
func TestStalledExecutorRootWalkWarnsAndSkipsRootLikeRust(t *testing.T) {
\tshortenSkillDiscoveryTimeout(t)
\troot := "file:///remote/skills"
\tcaller := newStallingEnvironmentFSCaller(map[string]string{
\t\troot + "/demo/SKILL.md": "---\\nname: demo\\ndescription: Demo\\n---\\n",
\t})
\tcaller.blockWalk = true

\tentries, warnings, err := discoverEnvironmentSkillsWithCaller(context.Background(), "remote-env", root, caller, nil)
\tif err != nil {
\t\tt.Fatalf("discoverEnvironmentSkillsWithCaller() error = %v", err)
\t}
\tif len(entries) != 0 {
\t\tt.Fatalf("entries = %#v, want the stalled root skipped", entries)
\t}
\tif len(warnings) != 1 || warnings[0] != "failed to walk skills root "+root+": timed out" {
\t\tt.Fatalf("warnings = %#v, want a walk timeout warning", warnings)
\t}
}

// Rust #70175: a stalled executor SKILL.md read reports that skill and keeps
// its healthy sibling.
func TestStalledExecutorSkillReadKeepsHealthySiblingLikeRust(t *testing.T) {
\tshortenSkillDiscoveryTimeout(t)
\troot := "file:///remote/skills"
\tstalled := root + "/stalled/SKILL.md"
\thealthy := root + "/healthy/SKILL.md"
\tcaller := newStallingEnvironmentFSCaller(map[string]string{
\t\tstalled: "---\\nname: stalled\\ndescription: Stalled\\n---\\n",
\t\thealthy: "---\\nname: healthy\\ndescription: Healthy\\n---\\n",
\t})
\tcaller.blockRead[stalled] = true

\tentries, warnings, err := discoverEnvironmentSkillsWithCaller(context.Background(), "remote-env", root, caller, nil)
\tif err != nil {
\t\tt.Fatalf("discoverEnvironmentSkillsWithCaller() error = %v", err)
\t}
\tif len(entries) != 1 || entries[0].Name != "healthy" {
\t\tt.Fatalf("entries = %#v, want only the healthy skill", entries)
\t}
\twant := fmt.Sprintf("Failed to load environment skill at %s: failed to read file: timed out", stalled)
\tif len(warnings) != 1 || warnings[0] != want {
\t\tt.Fatalf("warnings = %#v, want %q", warnings, want)
\t}
}

// Rust #70175/#70337: a stalled metadata read must not expose a restricted
// executor skill without its policy.
func TestStalledExecutorMetadataReadSkipsSkillLikeRust(t *testing.T) {
\tshortenSkillDiscoveryTimeout(t)
\troot := "file:///remote/skills"
\tskill := root + "/private/SKILL.md"
\tmetadata := root + "/private/agents/openai.yaml"
\tcaller := newStallingEnvironmentFSCaller(map[string]string{
\t\tskill:    "---\\nname: private\\ndescription: Private\\n---\\n",
\t\tmetadata: "policy:\\n  allow_implicit_invocation: false\\n",
\t})
\tcaller.blockRead[metadata] = true

\tentries, warnings, err := discoverEnvironmentSkillsWithCaller(context.Background(), "remote-env", root, caller, nil)
\tif err != nil {
\t\tt.Fatalf("discoverEnvironmentSkillsWithCaller() error = %v", err)
\t}
\tif len(entries) != 0 {
\t\tt.Fatalf("entries = %#v, want the restricted skill skipped", entries)
\t}
\twant := fmt.Sprintf("Failed to load environment skill at %s: timed out reading %s", skill, SkillMetadataFilename)
\tif len(warnings) != 1 || warnings[0] != want {
\t\tt.Fatalf("warnings = %#v, want %q", warnings, want)
\t}
}

// Rust #70337: a stalled plugin manifest read must not expose an executor skill
// without its plugin namespace.
func TestStalledExecutorPluginManifestSkipsSkillLikeRust(t *testing.T) {
\tshortenSkillDiscoveryTimeout(t)
\troot := "file:///remote/plugin"
\tmanifest := root + "/.codex-plugin/plugin.json"
\tskill := root + "/skills/demo/SKILL.md"
\tcaller := newStallingEnvironmentFSCaller(map[string]string{
\t\tmanifest: `{"name":"linked"}`,
\t\tskill:    "---\\nname: demo\\ndescription: Demo\\n---\\n",
\t})
\tcaller.blockRead[manifest] = true

\tentries, warnings, err := discoverEnvironmentSkillsWithCaller(context.Background(), "remote-env", root, caller, nil)
\tif err != nil {
\t\tt.Fatalf("discoverEnvironmentSkillsWithCaller() error = %v", err)
\t}
\tif len(entries) != 0 {
\t\tt.Fatalf("entries = %#v, want the unqualified skill skipped", entries)
\t}
\twant := fmt.Sprintf("Failed to load environment skill at %s: timed out reading plugin manifest", skill)
\tif len(warnings) != 1 || warnings[0] != want {
\t\tt.Fatalf("warnings = %#v, want %q", warnings, want)
\t}
}

// Rust #70337: a stalled plugin manifest probe stops the ancestor namespace
// search instead of continuing to a shallower manifest.
func TestStalledExecutorManifestProbeStopsAncestorSearchLikeRust(t *testing.T) {
\tshortenSkillDiscoveryTimeout(t)
\troot := "file:///remote/plugin/skills"
\tblockedManifest := "file:///remote/plugin/.codex-plugin/plugin.json"
\tskill := root + "/demo/SKILL.md"
\tcaller := newStallingEnvironmentManifestCaller(map[string]string{
\t\tskill: "---\\nname: demo\\ndescription: Demo\\n---\\n",
\t})
\tcaller.blockedMetadata = blockedManifest

\tentries, warnings, err := discoverEnvironmentSkillsWithCaller(context.Background(), "remote-env", root, caller, nil)
\tif err != nil {
\t\tt.Fatalf("discoverEnvironmentSkillsWithCaller() error = %v", err)
\t}
\tif len(entries) != 0 {
\t\tt.Fatalf("entries = %#v, want the unqualified skill skipped", entries)
\t}
\tif len(warnings) != 1 || !strings.Contains(warnings[0], "timed out reading plugin manifest") {
\t\tt.Fatalf("warnings = %#v, want a manifest timeout warning", warnings)
\t}
}

// stallingEnvironmentManifestCaller stalls one metadata probe by path, which
// the inventory-based namespaces cannot express.
type stallingEnvironmentManifestCaller struct {
\t*stallingEnvironmentFSCaller
\tblockedMetadata string
}

func (c *stallingEnvironmentManifestCaller) Call(ctx context.Context, id int, method string, params any) (json.RawMessage, error) {
\tif method == "fs/getMetadata" {
\t\tencoded, err := json.Marshal(params)
\t\tif err != nil {
\t\t\treturn nil, err
\t\t}
\t\tvar values map[string]any
\t\tif err := json.Unmarshal(encoded, &values); err != nil {
\t\t\treturn nil, err
\t\t}
\t\tif path, _ := values["path"].(string); path == c.blockedMetadata {
\t\t\t<-ctx.Done()
\t\t\treturn nil, ctx.Err()
\t\t}
\t}
\treturn c.stallingEnvironmentFSCaller.Call(ctx, id, method, params)
}

func newStallingEnvironmentManifestCaller(files map[string]string) *stallingEnvironmentManifestCaller {
\treturn &stallingEnvironmentManifestCaller{stallingEnvironmentFSCaller: newStallingEnvironmentFSCaller(files)}
}
'''

path = pathlib.Path("appserver/skill_discovery_bounds_remote_like_rust_test.go")
path.write_text(content, encoding="utf-8")
print("written")
