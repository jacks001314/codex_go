package turn

import (
	"context"
	"fmt"
	"strings"

	"codex_go/skillprovider"

	"github.com/zeebo/blake3"
)

const (
	maxHostSkillNameBytes = 256
	maxHostSkillFileBytes = 1024 * 1024
)

func hostSkillReservedReadName(name string) bool {
	return strings.HasPrefix(name, "skill://") || skillAliasSource(name) != ""
}

// HostSkillReadHandle returns the normal public handle for a host skill. The
// native filesystem path is never part of the model-facing value.
func HostSkillReadHandle(name string, id string) string {
	if hostSkillReservedReadName(name) {
		return HostSkillQualifiedReadHandle(name, id)
	}
	return truncateUTF8Bytes(name, maxHostSkillNameBytes)
}

// HostSkillQualifiedReadHandle includes a short stable digest so colliding or
// reserved names remain unambiguous without revealing the native path.
func HostSkillQualifiedReadHandle(name string, id string) string {
	prefix := ""
	if hostSkillReservedReadName(name) {
		prefix = "host:"
	}
	hash := blake3.Sum256([]byte(id))
	limit := maxHostSkillNameBytes - len(prefix) - 9
	if limit < 0 {
		limit = 0
	}
	name = truncateUTF8Bytes(name, limit)
	return fmt.Sprintf("%s%s@%x", prefix, name, hash[:4])
}

func hostSkillReadLocator(entry skillprovider.CatalogEntry) string {
	return HostSkillReadHandle(entry.Name, entry.PackageID)
}

func hostSkillQualifiedReadLocator(entry skillprovider.CatalogEntry) string {
	return HostSkillQualifiedReadHandle(entry.Name, entry.PackageID)
}

// QualifiedHostSkillNames applies Rust's pre-filter collision rule: take all
// model-visible non-host names first, then walk the host catalog in order and
// qualify a host entry when its name is already taken or reserved.
func QualifiedHostSkillNames(entries []skillprovider.CatalogEntry, occupied []string) map[string]bool {
	taken := map[string]bool{}
	addName := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		taken[name] = true
		taken[truncateUTF8Bytes(name, maxHostSkillNameBytes)] = true
	}
	for _, name := range occupied {
		addName(name)
	}
	qualified := map[string]bool{}
	for _, entry := range entries {
		if !entry.Enabled || !entry.PromptVisible || entry.Authority.Kind != skillprovider.SourceHost {
			continue
		}
		if taken[entry.Name] || hostSkillReservedReadName(entry.Name) {
			qualified[entry.Name] = true
			continue
		}
		addName(entry.Name)
	}
	return qualified
}

func validHostSkillRelativePath(path string) bool {
	if path == "" || strings.ContainsAny(path, "\\:%?#\x00") {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." || strings.HasSuffix(part, " ") || strings.HasSuffix(part, ".") {
			return false
		}
	}
	return true
}

func firstNonEmptySkill(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (e *skillsToolExecutor) hostSkillCatalog(ctx context.Context) skillprovider.Catalog {
	if e == nil || e.providers == nil {
		return skillprovider.Catalog{}
	}
	return e.providers.ListKind(ctx, skillprovider.SourceHost, skillprovider.ListQuery{})
}

func selectedPluginIDForFilter(skills []listedSkill, plugin string) (string, bool) {
	id := ""
	for _, skill := range skills {
		if skill.filterPluginID() == "" || !strings.HasPrefix(skill.Name, plugin+":") {
			continue
		}
		if id == "" {
			id = skill.filterPluginID()
			continue
		}
		if id != skill.filterPluginID() {
			return "", true
		}
	}
	return id, false
}

func filterListedSkillsByPlugin(skills []listedSkill, plugin string) []listedSkill {
	id, ambiguous := selectedPluginIDForFilter(skills, plugin)
	if id == "" || ambiguous {
		return []listedSkill{}
	}
	out := make([]listedSkill, 0, len(skills))
	for _, skill := range skills {
		if skill.filterPluginID() == id {
			out = append(out, skill)
		}
	}
	return out
}

func skillPluginFilterAmbiguous(skills []listedSkill, plugin string) bool {
	_, ambiguous := selectedPluginIDForFilter(skills, plugin)
	return ambiguous
}

func (e *skillsToolExecutor) availableHostSkillPackage(ctx context.Context, pkg string) (listedSkill, bool, error) {
	if e == nil || (!e.hostSkillsRead && !e.pathlessHost) {
		return listedSkill{}, false, nil
	}
	catalog := e.hostSkillCatalog(ctx)
	qualified := e.hostQualifiedNames(ctx, catalog.Entries)
	all := make([]listedSkill, 0, len(catalog.Entries))
	byName := map[string][]listedSkill{}
	for _, entry := range catalog.Entries {
		if !entry.Enabled || entry.Authority.Kind != skillprovider.SourceHost {
			continue
		}
		handle := hostSkillReadLocator(entry)
		if qualified[entry.Name] {
			handle = hostSkillQualifiedReadLocator(entry)
		}
		candidate := listedSkill{
			Authority: skillsToolAuthority{Kind: "host"}, Package: handle,
			Name:        truncateUTF8Bytes(entry.Name, maxHostSkillNameBytes),
			Description: entry.Description, MainResource: "SKILL.md",
			PluginID: entry.PluginID, RemotePluginID: entry.RemotePluginID,
			HostNativePath: entry.PackageID, HostScope: entry.HostScope, PromptVisible: entry.PromptVisible,
		}
		all = append(all, candidate)
		byName[entry.Name] = append(byName[entry.Name], candidate)
	}
	for _, candidate := range all {
		if candidate.Package == pkg {
			return candidate, true, nil
		}
	}
	matches := byName[pkg]
	if len(matches) > 1 {
		visible := make([]listedSkill, 0, len(matches))
		for _, match := range matches {
			if match.PromptVisible {
				visible = append(visible, match)
			}
		}
		if len(visible) > 0 {
			matches = visible
		}
	}
	if len(matches) == 1 {
		return matches[0], true, nil
	}
	if len(matches) > 1 {
		choices := make([]string, 0, len(matches))
		seen := map[string]bool{}
		for _, match := range matches {
			if seen[match.HostNativePath] {
				continue
			}
			seen[match.HostNativePath] = true
			choices = append(choices, match.Package+" (host)")
			if len(choices) == 10 {
				break
			}
		}
		return listedSkill{}, false, fmt.Errorf("Ambiguous skill name. Retry skills.read with one of these package values: %s", strings.Join(choices, ", "))
	}
	return listedSkill{}, false, nil
}

func (e *skillsToolExecutor) hostQualifiedNames(ctx context.Context, entries []skillprovider.CatalogEntry) map[string]bool {
	occupied := make([]string, 0)
	for _, skill := range e.orchestratorSkillCatalog().Skills {
		if skill.PromptVisible {
			occupied = append(occupied, skill.Name)
		}
	}
	for _, entry := range e.executorSkillCatalog(ctx).Entries {
		if entry.Enabled && entry.PromptVisible {
			occupied = append(occupied, entry.Name)
		}
	}
	return QualifiedHostSkillNames(entries, occupied)
}

// ResolveHostSkillAuthority joins host names to the normal read lookup while
// preserving exact Cloud/executor package precedence. Host handles are never
// native paths, and ambiguous results expose only public package values.
func (e *skillsToolExecutor) resolveHostSkillAuthority(ctx context.Context, packageArg string, current skillsToolAuthority, ok bool) (skillsToolAuthority, bool, error) {
	if packageArg == "" || strings.HasPrefix(packageArg, "skill://") {
		return current, ok, nil
	}
	hosted, found, err := e.availableHostSkillPackage(ctx, packageArg)
	if err != nil {
		return skillsToolAuthority{}, false, err
	}
	if !found {
		return current, ok, nil
	}
	if !ok {
		return hosted.Authority, true, nil
	}
	if e.exactProviderReadPackage(ctx, current, packageArg) {
		return current, true, nil
	}
	if hosted.PromptVisible && !e.readAuthorityIsVisible(ctx, current, packageArg) {
		return hosted.Authority, true, nil
	}
	if !hosted.PromptVisible {
		return current, true, nil
	}
	return skillsToolAuthority{}, false, fmt.Errorf("Ambiguous skill name. Retry skills.read with one of these package values: %s, %s (host)", packageArg, hosted.Package)
}

func (e *skillsToolExecutor) exactProviderReadPackage(ctx context.Context, authority skillsToolAuthority, packageArg string) bool {
	switch authority.Kind {
	case "orchestrator":
		for _, skill := range e.orchestratorSkillCatalog().Skills {
			if skill.Package == packageArg {
				return true
			}
		}
	case "executor":
		for _, entry := range e.executorSkillCatalog(ctx).Entries {
			if entry.Authority.ID == authority.ID && entry.PackageID == packageArg {
				return true
			}
		}
	}
	return false
}

func (e *skillsToolExecutor) readAuthorityIsVisible(ctx context.Context, authority skillsToolAuthority, packageArg string) bool {
	switch authority.Kind {
	case "orchestrator":
		for _, skill := range e.orchestratorSkillCatalog().Skills {
			if skill.Package == packageArg || skill.Name == packageArg {
				if skill.PromptVisible {
					return true
				}
			}
		}
	case "executor":
		for _, entry := range e.executorSkillCatalog(ctx).Entries {
			if entry.Authority.ID == authority.ID && (entry.PackageID == packageArg || entry.Name == packageArg) && entry.PromptVisible {
				return true
			}
		}
	}
	return false
}

// ValidHostSkillRelativePath validates a portable relative resource path.
func ValidHostSkillRelativePath(path string) bool {
	return validHostSkillRelativePath(path)
}
