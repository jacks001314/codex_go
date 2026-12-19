package appserver

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex_go/config"
	promptctx "codex_go/prompt"
	"codex_go/skillprovider"
	"codex_go/turn"
)

func hostProviderFixture(t *testing.T) (string, string, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "skill")
	if err := os.MkdirAll(filepath.Join(dir, "references"), 0o755); err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(main, []byte("main skill"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "references", "guide.md"), []byte("guide"), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, dir, main
}

type denyHostSkillAccess struct{}

func (denyHostSkillAccess) Key() string { return "deny" }
func (denyHostSkillAccess) ReadFile(string) ([]byte, error) {
	return nil, &fs.PathError{Op: "read", Path: "denied", Err: fs.ErrPermission}
}
func (denyHostSkillAccess) ReadDir(string) ([]os.DirEntry, error) {
	return nil, &fs.PathError{Op: "read", Path: "denied", Err: fs.ErrPermission}
}
func (denyHostSkillAccess) Stat(string) (os.FileInfo, error) {
	return nil, &fs.PathError{Op: "stat", Path: "denied", Err: fs.ErrPermission}
}
func (denyHostSkillAccess) EvalSymlinks(string) (string, error) {
	return "", &fs.PathError{Op: "eval", Path: "denied", Err: fs.ErrPermission}
}
func (denyHostSkillAccess) WatchSupported() bool { return false }

func TestHostSkillProviderReadsAndRejectsTraversalLikeRust(t *testing.T) {
	_, _, main := hostProviderFixture(t)
	entries := []SkillsListEntry{{Name: "demo", Path: LegacyAppPathString(main), Enabled: true}}
	provider := newHostSkillProvider(entries, HostSkillFileSystem{})
	if provider == nil {
		t.Fatal("newHostSkillProvider() returned nil")
	}
	result, err := provider.Read(context.Background(), skillprovider.ReadRequest{
		Authority: skillprovider.Authority{Kind: skillprovider.SourceHost, ID: "host"},
		PackageID: main, Resource: "references/guide.md",
	})
	if err != nil || result.Contents != "guide" {
		t.Fatalf("Read() = %#v, %v", result, err)
	}
	if _, err := provider.Read(context.Background(), skillprovider.ReadRequest{
		Authority: skillprovider.Authority{Kind: skillprovider.SourceHost, ID: "host"},
		PackageID: main, Resource: "../outside",
	}); err == nil {
		t.Fatal("Read() accepted traversal")
	}
}

func TestPathlessHostPromptHidesNativePathLikeRust(t *testing.T) {
	root, _, main := hostProviderFixture(t)
	entries := []SkillsListEntry{{Name: "demo", Path: LegacyAppPathString(main), Enabled: true}}
	metadata := pathlessHostSkillMetadata(entries, nil)
	if len(metadata) != 1 || metadata[0].PromptName != "demo" {
		t.Fatalf("metadata = %#v", metadata)
	}
	rendered := promptctx.RenderAvailableSkillsWithOptions(metadata, promptctx.AvailableSkillsRenderOptions{
		Budget:                   promptctx.SkillMetadataBudget{Kind: promptctx.SkillMetadataBudgetCharacters, Limit: 4000},
		IncludeUsageInstructions: true, PathlessHostSkills: true, OmitDescriptions: false,
	})
	if rendered == nil || strings.Contains(rendered.Body, root) || !strings.Contains(rendered.Body, "- demo") {
		t.Fatalf("pathless render = %#v", rendered)
	}
	if strings.Contains(rendered.Body, "### Skill roots") || strings.Contains(rendered.Body, "(file:") {
		t.Fatalf("pathless render leaked host path metadata = %#v", rendered)
	}
}

func TestPathlessHostPromptOmitsRootsAndNativePathsLikeRust(t *testing.T) {
	root, _, main := hostProviderFixture(t)
	entries := []SkillsListEntry{{Name: "demo", Path: LegacyAppPathString(main), Enabled: true}}
	metadata := pathlessHostSkillMetadata(entries, []promptctx.InstructionsSkillMetadata{
		{Name: "shared", Path: "C:/executor/shared/SKILL.md", AuthorityKind: "executor", LocatorKind: "executor package", PackageID: "e0/shared"},
	})
	rendered := promptctx.RenderAvailableSkillsWithOptions(metadata, promptctx.AvailableSkillsRenderOptions{
		Budget:                   promptctx.SkillMetadataBudget{Kind: promptctx.SkillMetadataBudgetCharacters, Limit: 4000},
		IncludeUsageInstructions: true, PathlessHostSkills: true,
		CompressSkillPaths: true, AliasScope: "pathless-test",
	})
	if rendered == nil {
		t.Fatal("RenderAvailableSkillsWithOptions() returned nil")
	}
	body := rendered.Body
	for _, forbidden := range []string{root, filepath.ToSlash(root), "### Skill roots", "(file:", "skill://", "C:/executor"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("pathless prompt leaked %q: %s", forbidden, body)
		}
	}
	if !strings.Contains(body, "- demo") || len(rendered.SkillRootLines) != 0 {
		t.Fatalf("pathless prompt = %#v, roots = %#v", rendered, rendered.SkillRootLines)
	}
}

func TestHostSkillProviderAppliesTurnPermissionsOnlyToRepositorySkills(t *testing.T) {
	_, _, main := hostProviderFixture(t)
	repo := []SkillsListEntry{{Name: "repo", Path: LegacyAppPathString(main), Scope: "repo", Enabled: true}}
	provider := newHostSkillProvider(repo, denyHostSkillAccess{})
	if _, err := provider.Read(context.Background(), skillprovider.ReadRequest{
		Authority: skillprovider.Authority{Kind: skillprovider.SourceHost, ID: "host"},
		PackageID: main,
	}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("repository read error = %v, want permission denial", err)
	}
	user := []SkillsListEntry{{Name: "user", Path: LegacyAppPathString(main), Scope: "user", Enabled: true}}
	provider = newHostSkillProvider(user, denyHostSkillAccess{})
	if _, err := provider.Read(context.Background(), skillprovider.ReadRequest{
		Authority: skillprovider.Authority{Kind: skillprovider.SourceHost, ID: "host"},
		PackageID: main,
	}); err != nil {
		t.Fatalf("user skill should retain host authority: %v", err)
	}
}

func TestHostSkillProviderRejectsSymlinkTraversalSizeAndInvalidUTF8(t *testing.T) {
	root, dir, main := hostProviderFixture(t)
	entries := []SkillsListEntry{{Name: "demo", Path: LegacyAppPathString(main), Enabled: true}}
	provider := newHostSkillProvider(entries, HostSkillFileSystem{})
	request := func(resource string) error {
		_, err := provider.Read(context.Background(), skillprovider.ReadRequest{
			Authority: skillprovider.Authority{Kind: skillprovider.SourceHost, ID: "host"},
			PackageID: main, Resource: resource,
		})
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "oversize"), make([]byte, maxHostSkillProviderBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "binary"), []byte{0xff}, 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(outside, link); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "privilege") || strings.Contains(strings.ToLower(err.Error()), "privileged") {
			t.Skipf("symlink unavailable: %v", err)
		}
		t.Fatal(err)
	}
	for _, resource := range []string{"../outside", "/etc/passwd", `..\outside`, "C:/absolute", "skill://other/secret", "a//b", "%2e%2e/outside", "oversize", "binary", "link"} {
		if err := request(resource); err == nil {
			t.Fatalf("Read() accepted %q", resource)
		}
	}
}

func TestHostSkillReadFeatureFlagsFollowConfig(t *testing.T) {
	cfg := &config.Config{Values: map[string]any{"features": map[string]any{"pathless_host_skills": true}}}
	reads, pathless := (&RuntimeRouter{}).hostSkillReadFlags(cfg, nil)
	if !reads || !pathless {
		t.Fatalf("hostSkillReadFlags = %v, %v", reads, pathless)
	}
	if _, ok := turn.QualifiedHostSkillNames(nil, []string{"demo"})["demo"]; ok {
		t.Fatal("empty host catalog qualified a name")
	}
}
