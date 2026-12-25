import sys
sys.path.insert(0, "update/_work")
from patchlib import replace_once

TAB = "\t"

def go(src: str) -> str:
    lines = []
    for line in src.strip("\n").split("\n"):
        stripped = line.lstrip(" ")
        indent = len(line) - len(stripped)
        lines.append(TAB * (indent // 4) + stripped)
    return "\n".join(lines)

# entryFromPath: bounded read, bounded canonicalize, metadata timeout errors
replace_once(
    "appserver/skills.go",
    go("""
func entryFromPath(access SkillFileSystem, path string, scope string, pluginID string, remotePluginID string, pluginRoot string, agentPlugin bool) (SkillsListEntry, *SkillErrorInfo, bool) {
    skillDir := filepath.Dir(path)
    name := filepath.Base(skillDir)
    data, err := skillFileSystemOrHost(access).ReadFile(path)
    if err != nil {
        if skillErr := skillParseErrorInfo(path, scope, "failed to read file: "+err.Error()); skillErr != nil {
            return SkillsListEntry{}, skillErr, false
        }
        return SkillsListEntry{}, nil, false
    }
    parsed, err := parseSkillFrontmatterResult(string(data), name)
    if err != nil {
        if skillErr := skillParseErrorInfo(path, scope, err.Error()); skillErr != nil {
            return SkillsListEntry{}, skillErr, false
        }
        return SkillsListEntry{}, nil, false
    }
    name = parsed.Name
    description := parsed.Description
    shortDescription := parsed.ShortDescription
    entry := SkillsListEntry{Name: name, Path: canonicalSkillPathForIdentity(path), Scope: firstNonEmpty(scope, "local"), Description: description, ShortDescription: shortDescription, Enabled: true, PluginID: pluginID, RemotePluginID: remotePluginID, AgentPlugin: agentPlugin}
    // Rust 72d937ed4d (#37144): keep the discovery path (which may differ
    // from the canonical identity for symlinked skills) so catalog entries
    // can advertise the path under the configured skill root while still
    // selecting the canonical skill by identity.
    entry.DiscoveryPath = filepath.ToSlash(filepath.Clean(path))
    loadSkillMetadata(skillFileSystemOrHost(access), &entry, skillDir, pluginRoot)
    return entry, nil, true
}

func canonicalSkillPathForIdentity(path string) string {
    if resolved, err := filepath.EvalSymlinks(path); err == nil {
        return filepath.Clean(resolved)
    }
    return filepath.Clean(path)
}

func canonicalSkillRootForIdentity(path string) string {
    return canonicalSkillPathForIdentity(path)
}"""),
    go("""
func entryFromPath(access SkillFileSystem, path string, scope string, pluginID string, remotePluginID string, pluginRoot string, agentPlugin bool) (SkillsListEntry, *SkillErrorInfo, bool) {
    skillDir := filepath.Dir(path)
    name := filepath.Base(skillDir)
    // Rust #70175/#70337: the SKILL.md read and the path canonicalization both
    // run under the discovery timeout, and a timeout skips the skill with an
    // error instead of falling back to an unresolved symlink.
    skillPath, canonicalErr := canonicalizeSkillPath(skillFileSystemOrHost(access), path)
    if canonicalErr != nil {
        if skillErr := skillParseErrorInfo(path, scope, canonicalErr.Error()); skillErr != nil {
            return SkillsListEntry{}, skillErr, false
        }
        return SkillsListEntry{}, nil, false
    }
    data, err := skillDiscoveryReadFile(access, path)
    if err != nil {
        if skillErr := skillParseErrorInfo(path, scope, "failed to read file: "+err.Error()); skillErr != nil {
            return SkillsListEntry{}, skillErr, false
        }
        return SkillsListEntry{}, nil, false
    }
    parsed, err := parseSkillFrontmatterResult(string(data), name)
    if err != nil {
        if skillErr := skillParseErrorInfo(path, scope, err.Error()); skillErr != nil {
            return SkillsListEntry{}, skillErr, false
        }
        return SkillsListEntry{}, nil, false
    }
    name = parsed.Name
    description := parsed.Description
    shortDescription := parsed.ShortDescription
    entry := SkillsListEntry{Name: name, Path: skillPath, Scope: firstNonEmpty(scope, "local"), Description: description, ShortDescription: shortDescription, Enabled: true, PluginID: pluginID, RemotePluginID: remotePluginID, AgentPlugin: agentPlugin}
    // Rust 72d937ed4d (#37144): keep the discovery path (which may differ
    // from the canonical identity for symlinked skills) so catalog entries
    // can advertise the path under the configured skill root while still
    // selecting the canonical skill by identity.
    entry.DiscoveryPath = filepath.ToSlash(filepath.Clean(path))
    if metadataErr := loadSkillMetadata(skillFileSystemOrHost(access), &entry, skillDir, pluginRoot); metadataErr != nil {
        if skillErr := skillParseErrorInfo(path, scope, metadataErr.Error()); skillErr != nil {
            return SkillsListEntry{}, skillErr, false
        }
        return SkillsListEntry{}, nil, false
    }
    return entry, nil, true
}

// canonicalSkillPathForIdentity resolves a host skill path for identity
// comparison under the discovery timeout (Rust canonicalize_for_skill_identity).
// A timed-out lookup keeps the unresolved path.
func canonicalSkillPathForIdentity(path string) string {
    if resolved, err := canonicalizeSkillPath(HostSkillFileSystem{}, path); err == nil {
        return resolved
    }
    return filepath.Clean(path)
}"""),
)

# loadSkillMetadata: bounded stat/read, timeout -> error
replace_once(
    "appserver/skills.go",
    go("""
func loadSkillMetadata(access SkillFileSystem, entry *SkillsListEntry, skillDir string, pluginRoot string) {
    metadataPath := filepath.Join(skillDir, SkillMetadataDir, SkillMetadataFilename)
    info, err := skillFileSystemOrHost(access).Stat(metadataPath)
    if err != nil || info.IsDir() {
        return
    }
    data, err := skillFileSystemOrHost(access).ReadFile(metadataPath)
    if err != nil {
        return
    }
    var parsed skillMetadataFile
    if err := yaml.Unmarshal(data, &parsed); err != nil {
        return
    }
    if !skillMetadataProductsValid(parsed.Policy) {
        return
    }
    entry.Interface = resolveSkillInterface(parsed.Interface, skillDir, pluginRoot)
    entry.Dependencies = resolveSkillDependencies(parsed.Dependencies)
    entry.Policy = resolveSkillPolicy(parsed.Policy)
}"""),
    go("""
// loadSkillMetadata keeps optional metadata best-effort, but a timed-out probe
// or read is an error so the skill cannot be exposed without its policy
// (Rust #70175/#70337 load_skill_metadata). Any other failure is ignored.
func loadSkillMetadata(access SkillFileSystem, entry *SkillsListEntry, skillDir string, pluginRoot string) error {
    metadataPath := filepath.Join(skillDir, SkillMetadataDir, SkillMetadataFilename)
    info, err := skillDiscoveryStat(access, metadataPath)
    if err != nil {
        if errors.Is(err, errSkillDiscoveryTimeout) {
            return errors.New("timed out reading " + SkillMetadataFilename)
        }
        return nil
    }
    if info.IsDir() {
        return nil
    }
    data, err := skillDiscoveryReadFile(access, metadataPath)
    if err != nil {
        if errors.Is(err, errSkillDiscoveryTimeout) {
            return errors.New("timed out reading " + SkillMetadataFilename)
        }
        return nil
    }
    var parsed skillMetadataFile
    if err := yaml.Unmarshal(data, &parsed); err != nil {
        return nil
    }
    if !skillMetadataProductsValid(parsed.Policy) {
        return nil
    }
    entry.Interface = resolveSkillInterface(parsed.Interface, skillDir, pluginRoot)
    entry.Dependencies = resolveSkillDependencies(parsed.Dependencies)
    entry.Policy = resolveSkillPolicy(parsed.Policy)
    return nil
}"""),
)
print("entry ok")
