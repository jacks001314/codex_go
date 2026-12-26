package appserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"codex_go/config"
	"codex_go/features"
	"codex_go/model"
	promptctx "codex_go/prompt"
	"codex_go/skillprovider"
	"codex_go/turn"
)

const maxHostSkillProviderBytes = 1024 * 1024

// hostSkillProviderEntries converts one step's host snapshot into the provider
// catalog. PackageID is the native path and never leaves this layer.
func hostSkillProviderEntries(entries []SkillsListEntry) []skillprovider.CatalogEntry {
	out := make([]skillprovider.CatalogEntry, 0, len(entries))
	var walk func([]SkillsListEntry)
	walk = func(values []SkillsListEntry) {
		for _, entry := range values {
			if len(entry.Skills) > 0 {
				walk(entry.Skills)
				continue
			}
			if !entry.Enabled || strings.TrimSpace(entry.Name) == "" || strings.TrimSpace(entry.Path) == "" {
				continue
			}
			promptVisible := entry.Policy == nil || entry.Policy.AllowImplicitInvocation == nil || *entry.Policy.AllowImplicitInvocation
			out = append(out, skillprovider.CatalogEntry{
				PackageID: entry.Path, Authority: skillprovider.Authority{Kind: skillprovider.SourceHost, ID: "host"},
				Name: entry.Name, Description: entry.Description, ShortDescription: entry.ShortDescription,
				MainResource: "SKILL.md", DisplayPath: entry.DisplayPath, Enabled: true, PromptVisible: promptVisible,
				PluginID: entry.PluginID, RemotePluginID: entry.RemotePluginID, HostScope: entry.Scope,
			})
		}
	}
	walk(entries)
	return out
}

type hostSkillProvider struct {
	entries []skillprovider.CatalogEntry
	access  SkillFileSystem
	scoped  map[string]bool
}

func newHostSkillProvider(entries []SkillsListEntry, access SkillFileSystem) skillprovider.Provider {
	catalog := hostSkillProviderEntries(entries)
	if len(catalog) == 0 {
		return nil
	}
	scoped := map[string]bool{}
	var walk func([]SkillsListEntry)
	walk = func(values []SkillsListEntry) {
		for _, entry := range values {
			if len(entry.Skills) > 0 {
				walk(entry.Skills)
				continue
			}
			switch strings.ToLower(strings.TrimSpace(entry.Scope)) {
			case "local", "repo", "repository", "executor", "project":
				scoped[entry.Path] = true
			}
		}
	}
	walk(entries)
	return &hostSkillProvider{entries: catalog, access: access, scoped: scoped}
}

func (p *hostSkillProvider) List(context.Context, skillprovider.ListQuery) (skillprovider.Catalog, error) {
	if p == nil {
		return skillprovider.Catalog{}, nil
	}
	return skillprovider.Catalog{Entries: append([]skillprovider.CatalogEntry(nil), p.entries...)}, nil
}

func (p *hostSkillProvider) Read(_ context.Context, request skillprovider.ReadRequest) (skillprovider.ReadResult, error) {
	if p == nil || request.Authority.Kind != skillprovider.SourceHost {
		return skillprovider.ReadResult{}, errors.New("host skill provider is not configured")
	}
	resource := request.Resource
	if resource == "" {
		resource = "SKILL.md"
	}
	if resource != "SKILL.md" && !turn.ValidHostSkillRelativePath(resource) {
		return skillprovider.ReadResult{}, errors.New("invalid host skill resource")
	}
	var entry *skillprovider.CatalogEntry
	for i := range p.entries {
		if p.entries[i].PackageID == request.PackageID && p.entries[i].Enabled {
			entry = &p.entries[i]
			break
		}
	}
	if entry == nil {
		return skillprovider.ReadResult{}, errors.New("host skill package is not available")
	}
	root := filepath.Dir(entry.PackageID)
	access := p.access
	if access != nil && !p.scoped[entry.PackageID] {
		access = nil
	}
	if access != nil {
		if err := hostSkillAccessAllowed(access, root, resource); err != nil {
			return skillprovider.ReadResult{}, err
		}
	}
	data, err := readHostSkillProviderFile(root, resource, access)
	if err != nil {
		return skillprovider.ReadResult{}, err
	}
	return skillprovider.ReadResult{Resource: resource, Contents: string(data)}, nil
}

func hostSkillAccessAllowed(access SkillFileSystem, root string, relative string) error {
	target := filepath.Join(root, filepath.FromSlash(relative))
	if rel, err := filepath.Rel(root, target); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return errors.New("invalid host skill resource")
	}
	if access == nil {
		return nil
	}
	_, err := access.Stat(target)
	return err
}

func readHostSkillProviderFile(root string, relative string, access SkillFileSystem) ([]byte, error) {
	if !turn.ValidHostSkillRelativePath(relative) {
		return nil, errors.New("invalid host skill resource")
	}
	if access != nil {
		if _, err := access.Stat(filepath.Join(root, filepath.FromSlash(relative))); err != nil {
			return nil, err
		}
	}
	opened, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer opened.Close()
	current := ""
	for _, part := range strings.Split(relative, "/") {
		if current == "" {
			current = part
		} else {
			current += "/" + part
		}
		info, lstatErr := opened.Lstat(filepath.FromSlash(current))
		if lstatErr != nil || info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeIrregular != 0 {
			return nil, errors.New("invalid host skill resource")
		}
		if current == relative {
			if !info.Mode().IsRegular() || info.Size() > maxHostSkillProviderBytes {
				return nil, errors.New("invalid host skill resource")
			}
		} else if !info.IsDir() {
			return nil, errors.New("invalid host skill resource")
		}
	}
	file, err := opened.Open(filepath.FromSlash(relative))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxHostSkillProviderBytes+1))
	if err != nil || len(data) > maxHostSkillProviderBytes || !utf8.Valid(data) {
		return nil, errors.New("invalid host skill resource")
	}
	return data, nil
}

func (p *hostSkillProvider) Search(context.Context, skillprovider.SearchRequest) (skillprovider.SearchResult, error) {
	return skillprovider.SearchResult{}, nil
}

func (r *RuntimeRouter) hostSkillEntriesForToolPlan(ctx context.Context, threadID string, cfg *config.Config, params *turn.TurnStartParams) ([]SkillsListEntry, []string, error) {
	if r == nil || r.services.Skills == nil {
		return nil, nil, nil
	}
	skipHostSkillDiscovery := cfg != nil && features.Enabled(cfg.FeatureSettings(), "skip_host_skill_discovery") &&
		!requiresHostSkillDiscovery(r.services.SkillInvocationContributors)
	if skipHostSkillDiscovery {
		return nil, nil, nil
	}
	listParams := &SkillsListParams{}
	if params != nil {
		if cwd := turnCWD(params); cwd != "" {
			listParams.CWDs = []string{cwd}
		}
		sessionConfig := &config.Config{Values: map[string]any{}}
		applyRuntimeConfigOverrides(sessionConfig, turnConfigOverrides(params))
		listParams.Config = skillConfigEntriesFromValues(sessionConfig.Values)
	}
	listParams.FileSystem = r.skillFileSystemForTurn(cfg, params)
	response, err := r.services.Skills.List(listParams)
	if err != nil {
		return nil, nil, err
	}
	entries := cloneSkills(response.Skills)
	systemRoot := response.SystemRoot
	systemRootTimedOut := response.SystemRootTimedOut
	configEntries := cloneConfigEntries(response.effectiveConfig)
	if !skipHostSkillDiscovery && (r.services.WorkspaceCodexPluginsEnabled == nil || *r.services.WorkspaceCodexPluginsEnabled) && (cfg == nil || features.Enabled(cfg.FeatureSettings(), "plugins")) {
		plugins, pluginErr := r.pluginSkillEntriesForRuntime(threadID)
		if pluginErr != nil {
			return nil, nil, pluginErr
		}
		plugins, pluginErr = r.services.Skills.applyConfigEntries(plugins, listParams.Config)
		if pluginErr != nil {
			return nil, nil, pluginErr
		}
		entries = append(entries, plugins...)
	}
	entries = dedupBundledAndHostedSkills(entries, configEntries, systemRoot, systemRootTimedOut)
	warnings := make([]string, 0, len(response.Errors))
	for _, skillErr := range response.Errors {
		warnings = append(warnings, fmt.Sprintf("Failed to load skill at %s: %s", skillErr.Path, skillErr.Message))
	}
	return entries, warnings, nil
}

func (r *RuntimeRouter) hostSkillProviderForEntries(threadID string, entries []SkillsListEntry, cfg *config.Config, params *turn.TurnStartParams) skillprovider.Provider {
	access := r.skillFileSystemForTurn(cfg, params)
	return newHostSkillProvider(entries, access)
}

func (r *RuntimeRouter) hostSkillReadFlags(cfg *config.Config, info *model.ModelInfo) (bool, bool) {
	settings := map[string]bool{}
	if cfg != nil {
		settings = cfg.FeatureSettings()
	}
	pathless := features.Enabled(settings, "pathless_host_skills")
	if info != nil && info.PathlessHostSkills != nil {
		pathless = *info.PathlessHostSkills
	}
	reads := features.Enabled(settings, "host_skills_read") || pathless
	return reads, pathless
}

// pathlessHostSkillMetadata returns the prompt rows with handles computed
// against every non-host visible skill before any plugin filter.
func pathlessHostSkillMetadata(entries []SkillsListEntry, other []promptctx.InstructionsSkillMetadata) []promptctx.InstructionsSkillMetadata {
	catalog := hostSkillProviderEntries(entries)
	occupied := make([]string, 0, len(other)+len(catalog))
	for _, skill := range other {
		if skill.AllowsImplicitInvocation() {
			occupied = append(occupied, skill.Name)
		}
	}
	qualified := turn.QualifiedHostSkillNames(catalog, occupied)
	metadata := promptHostSkillMetadataFromEntries(entries)
	for i := range metadata {
		metadata[i].AuthorityKind = "host"
		metadata[i].AuthorityID = "host"
		path := metadata[i].Path
		for _, entry := range catalog {
			if entry.PackageID != path && entry.PackageID != metadata[i].LocatorPath {
				continue
			}
			if qualified[entry.Name] {
				metadata[i].PromptName = turn.HostSkillQualifiedReadHandle(entry.Name, entry.PackageID)
			} else {
				metadata[i].PromptName = turn.HostSkillReadHandle(entry.Name, entry.PackageID)
			}
			metadata[i].PackageID = entry.PackageID
			break
		}
	}
	return metadata
}

func pathlessHostSkillDiscoveryEnabled(cfg *config.Config, info *model.ModelInfo) bool {
	if info != nil && info.PathlessHostSkills != nil {
		return *info.PathlessHostSkills
	}
	return cfg != nil && features.Enabled(cfg.FeatureSettings(), "pathless_host_skills")
}
