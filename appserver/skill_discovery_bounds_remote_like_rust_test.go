package appserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// stallingEnvironmentFSCaller mirrors Rust #70175/#70337 RecordingFileSystem
// for the executor skill loader: named paths and methods stall until the call
// deadline, while every other lookup behaves like a small in-memory executor.
type stallingEnvironmentFSCaller struct {
	files      map[string]string
	blockRead  map[string]bool
	blockWalk  bool
	isDirPaths map[string]bool
}

func (c *stallingEnvironmentFSCaller) Call(ctx context.Context, _ int, method string, params any) (json.RawMessage, error) {
	encoded, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	var values map[string]any
	if err := json.Unmarshal(encoded, &values); err != nil {
		return nil, err
	}
	path, _ := values["path"].(string)
	switch method {
	case "fs/walk":
		if c.blockWalk {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return c.walk(path)
	case "fs/getMetadata":
		_, ok := c.files[path]
		return json.Marshal(map[string]any{"isFile": ok, "isDirectory": c.isDirPaths[path], "isSymlink": false})
	case "fs/readFile":
		if c.blockRead[path] {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		contents, ok := c.files[path]
		if !ok {
			return nil, fmt.Errorf("missing test file %s", path)
		}
		return json.Marshal(map[string]any{"dataBase64": base64.StdEncoding.EncodeToString([]byte(contents))})
	default:
		return nil, fmt.Errorf("unsupported method %s", method)
	}
}

func (c *stallingEnvironmentFSCaller) walk(root string) (json.RawMessage, error) {
	entries := make([]map[string]any, 0, len(c.files))
	for path := range c.files {
		if !strings.HasPrefix(path, root+"/") {
			continue
		}
		entries = append(entries, map[string]any{"path": path, "kind": "file"})
	}
	return json.Marshal(map[string]any{"entries": entries, "errors": []any{}, "truncated": false})
}

func newStallingEnvironmentFSCaller(files map[string]string) *stallingEnvironmentFSCaller {
	return &stallingEnvironmentFSCaller{
		files:      files,
		blockRead:  map[string]bool{},
		isDirPaths: map[string]bool{},
	}
}

// Rust #70175: a stalled executor root walk warns and skips the root instead
// of failing the whole discovery.
func TestStalledExecutorRootWalkWarnsAndSkipsRootLikeRust(t *testing.T) {
	shortenSkillDiscoveryTimeout(t)
	root := "file:///remote/skills"
	caller := newStallingEnvironmentFSCaller(map[string]string{
		root + "/demo/SKILL.md": "---\nname: demo\ndescription: Demo\n---\n",
	})
	caller.blockWalk = true

	entries, warnings, err := discoverEnvironmentSkillsWithCaller(context.Background(), "remote-env", root, caller, nil)
	if err != nil {
		t.Fatalf("discoverEnvironmentSkillsWithCaller() error = %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %#v, want the stalled root skipped", entries)
	}
	if len(warnings) != 1 || warnings[0] != "failed to walk skills root "+root+": timed out" {
		t.Fatalf("warnings = %#v, want a walk timeout warning", warnings)
	}
}

// Rust #70175: a stalled executor SKILL.md read reports that skill and keeps
// its healthy sibling.
func TestStalledExecutorSkillReadKeepsHealthySiblingLikeRust(t *testing.T) {
	shortenSkillDiscoveryTimeout(t)
	root := "file:///remote/skills"
	stalled := root + "/stalled/SKILL.md"
	healthy := root + "/healthy/SKILL.md"
	caller := newStallingEnvironmentFSCaller(map[string]string{
		stalled: "---\nname: stalled\ndescription: Stalled\n---\n",
		healthy: "---\nname: healthy\ndescription: Healthy\n---\n",
	})
	caller.blockRead[stalled] = true

	entries, warnings, err := discoverEnvironmentSkillsWithCaller(context.Background(), "remote-env", root, caller, nil)
	if err != nil {
		t.Fatalf("discoverEnvironmentSkillsWithCaller() error = %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "healthy" {
		t.Fatalf("entries = %#v, want only the healthy skill", entries)
	}
	want := fmt.Sprintf("Failed to load environment skill at %s: failed to read file: timed out", stalled)
	if len(warnings) != 1 || warnings[0] != want {
		t.Fatalf("warnings = %#v, want %q", warnings, want)
	}
}

// Rust #70175/#70337: a stalled metadata read must not expose a restricted
// executor skill without its policy.
func TestStalledExecutorMetadataReadSkipsSkillLikeRust(t *testing.T) {
	shortenSkillDiscoveryTimeout(t)
	root := "file:///remote/skills"
	skill := root + "/private/SKILL.md"
	metadata := root + "/private/agents/openai.yaml"
	caller := newStallingEnvironmentFSCaller(map[string]string{
		skill:    "---\nname: private\ndescription: Private\n---\n",
		metadata: "policy:\n  allow_implicit_invocation: false\n",
	})
	caller.blockRead[metadata] = true

	entries, warnings, err := discoverEnvironmentSkillsWithCaller(context.Background(), "remote-env", root, caller, nil)
	if err != nil {
		t.Fatalf("discoverEnvironmentSkillsWithCaller() error = %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %#v, want the restricted skill skipped", entries)
	}
	want := fmt.Sprintf("Failed to load environment skill at %s: timed out reading %s", skill, SkillMetadataFilename)
	if len(warnings) != 1 || warnings[0] != want {
		t.Fatalf("warnings = %#v, want %q", warnings, want)
	}
}

// Rust #70337: a stalled plugin manifest read must not expose an executor skill
// without its plugin namespace.
func TestStalledExecutorPluginManifestSkipsSkillLikeRust(t *testing.T) {
	shortenSkillDiscoveryTimeout(t)
	root := "file:///remote/plugin"
	manifest := root + "/.codex-plugin/plugin.json"
	skill := root + "/skills/demo/SKILL.md"
	caller := newStallingEnvironmentFSCaller(map[string]string{
		manifest: `{"name":"linked"}`,
		skill:    "---\nname: demo\ndescription: Demo\n---\n",
	})
	caller.blockRead[manifest] = true

	entries, warnings, err := discoverEnvironmentSkillsWithCaller(context.Background(), "remote-env", root, caller, nil)
	if err != nil {
		t.Fatalf("discoverEnvironmentSkillsWithCaller() error = %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %#v, want the unqualified skill skipped", entries)
	}
	want := fmt.Sprintf("Failed to load environment skill at %s: timed out reading plugin manifest", skill)
	if len(warnings) != 1 || warnings[0] != want {
		t.Fatalf("warnings = %#v, want %q", warnings, want)
	}
}

// Rust #70337: a stalled plugin manifest probe stops the ancestor namespace
// search instead of continuing to a shallower manifest.
func TestStalledExecutorManifestProbeStopsAncestorSearchLikeRust(t *testing.T) {
	shortenSkillDiscoveryTimeout(t)
	root := "file:///remote/plugin/skills"
	blockedManifest := "file:///remote/plugin/.codex-plugin/plugin.json"
	skill := root + "/demo/SKILL.md"
	caller := newStallingEnvironmentManifestCaller(map[string]string{
		skill: "---\nname: demo\ndescription: Demo\n---\n",
	})
	caller.blockedMetadata = blockedManifest

	entries, warnings, err := discoverEnvironmentSkillsWithCaller(context.Background(), "remote-env", root, caller, nil)
	if err != nil {
		t.Fatalf("discoverEnvironmentSkillsWithCaller() error = %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %#v, want the unqualified skill skipped", entries)
	}
	// The ownership classifier probes the same manifest, so it reports its own
	// timeout warning alongside the skipped skill.
	found := false
	for _, warning := range warnings {
		if strings.Contains(warning, "timed out reading plugin manifest") {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %#v, want a manifest timeout warning", warnings)
	}
}

// stallingEnvironmentManifestCaller stalls one metadata probe by path, which
// the inventory-based namespaces cannot express.
type stallingEnvironmentManifestCaller struct {
	*stallingEnvironmentFSCaller
	blockedMetadata string
}

func (c *stallingEnvironmentManifestCaller) Call(ctx context.Context, id int, method string, params any) (json.RawMessage, error) {
	if method == "fs/getMetadata" {
		encoded, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		var values map[string]any
		if err := json.Unmarshal(encoded, &values); err != nil {
			return nil, err
		}
		if path, _ := values["path"].(string); path == c.blockedMetadata {
			<-ctx.Done()
			return nil, ctx.Err()
		}
	}
	return c.stallingEnvironmentFSCaller.Call(ctx, id, method, params)
}

func newStallingEnvironmentManifestCaller(files map[string]string) *stallingEnvironmentManifestCaller {
	return &stallingEnvironmentManifestCaller{stallingEnvironmentFSCaller: newStallingEnvironmentFSCaller(files)}
}
