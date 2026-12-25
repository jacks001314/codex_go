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

old_discover = go("""
func discover(root SkillsRoot, override ...SkillFileSystem) ([]SkillsListEntry, []SkillErrorInfo, error) {
    access := root.FileSystem
    if len(override) > 0 && override[0] != nil {
        access = override[0]
    }
    access = skillFileSystemOrHost(access)
    root.Path = strings.TrimSpace(root.Path)
    if root.Scope == "" {
        root.Scope = "local"
    }
    if root.Path == "" {
        return nil, nil, nil
    }
    rootPath := root.Path
    info, err := access.Stat(rootPath)
    if os.IsNotExist(err) {
        return nil, nil, nil
    }
    if err != nil {
        // Rust #59280: a root the captured permissions hide is reported as a
        // warning and skipped, never read through another authority.
        if errors.Is(err, fs.ErrPermission) {
            return nil, []SkillErrorInfo{*skillParseErrorInfo(rootPath, root.Scope, "failed to read file: "+err.Error())}, nil
        }
        return nil, nil, err
    }
    if !info.IsDir() && filepath.Base(rootPath) == SkillFilename {
        if root.AgentPlugin {
            return nil, nil, nil
        }
        entry, skillErr, ok := entryFromPath(access, rootPath, root.Scope, root.PluginID, root.RemotePluginID, root.PluginRoot, root.AgentPlugin)
        if skillErr != nil {
            skillErr.ApplicableCWDs = append([]string(nil), root.CWDs...)
            return nil, []SkillErrorInfo{*skillErr}, nil
        }
        if !ok {
            return nil, nil, nil
        }
        if !skillMatchesCodexProductRestriction(&entry) {
            return nil, nil, nil
        }
        entry.Root = canonicalSkillRootForIdentity(filepath.Dir(rootPath))
        entry.ApplicableCWDs = append([]string(nil), root.CWDs...)
        return []SkillsListEntry{entry}, nil, nil
    }
    if !info.IsDir() {
        return nil, nil, nil
    }
    entries, skillErrors, err := walkSkillRoot(access, rootPath, root.Scope, root.PluginID, root.RemotePluginID, root.PluginRoot, root.AgentPlugin, root.CWDs)
    return entries, skillErrors, err
}""")

new_discover = go("""
// skillRootDiscoveryOutcome carries what the host merge needs to know about a
// scanned root beyond its skills: the canonical root path and whether resolving
// it timed out (Rust #70175/#70337 HostSkillRootSnapshot.root/root_timed_out).
type skillRootDiscoveryOutcome struct {
    canonicalRoot string
    timedOut      bool
}

// discover scans one skill root. Tests and non-merging callers use it; it
// drops the root-level timeout outcome.
func discover(root SkillsRoot, override ...SkillFileSystem) ([]SkillsListEntry, []SkillErrorInfo, error) {
    entries, skillErrors, _, err := discoverSkillRoot(root, override...)
    return entries, skillErrors, err
}

func discoverSkillRoot(root SkillsRoot, override ...SkillFileSystem) ([]SkillsListEntry, []SkillErrorInfo, skillRootDiscoveryOutcome, error) {
    access := root.FileSystem
    if len(override) > 0 && override[0] != nil {
        access = override[0]
    }
    access = skillFileSystemOrHost(access)
    root.Path = strings.TrimSpace(root.Path)
    if root.Scope == "" {
        root.Scope = "local"
    }
    if root.Path == "" {
        return nil, nil, skillRootDiscoveryOutcome{}, nil
    }
    rootPath := root.Path
    // Rust #70337 canonicalize_skill_root: a timed-out lookup is reported as a
    // load error and the root is skipped, so an unresolved symlink can never
    // bypass a path-based opt-out. Other failures keep the configured path.
    canonicalRoot, canonicalErr := canonicalizeSkillRoot(access, rootPath)
    outcome := skillRootDiscoveryOutcome{canonicalRoot: canonicalRoot}
    if canonicalErr != nil {
        outcome.canonicalRoot = rootPath
        outcome.timedOut = true
        return nil, []SkillErrorInfo{skillRootTimeoutError(rootPath, root.CWDs, canonicalErr)}, outcome, nil
    }
    info, err := skillDiscoveryStat(access, rootPath)
    if os.IsNotExist(err) {
        return nil, nil, outcome, nil
    }
    if err != nil {
        // Rust #59280: a root the captured permissions hide is reported as a
        // warning and skipped, never read through another authority.
        if errors.Is(err, fs.ErrPermission) {
            return nil, []SkillErrorInfo{*skillParseErrorInfo(rootPath, root.Scope, "failed to read file: "+err.Error())}, outcome, nil
        }
        if errors.Is(err, errSkillDiscoveryTimeout) {
            outcome.timedOut = true
            return nil, []SkillErrorInfo{skillRootTimeoutError(rootPath, root.CWDs, errors.New("timed out reading skill root"))}, outcome, nil
        }
        return nil, nil, outcome, err
    }
    if !info.IsDir() && filepath.Base(rootPath) == SkillFilename {
        if root.AgentPlugin {
            return nil, nil, outcome, nil
        }
        entry, skillErr, ok := entryFromPath(access, rootPath, root.Scope, root.PluginID, root.RemotePluginID, root.PluginRoot, root.AgentPlugin)
        if skillErr != nil {
            skillErr.ApplicableCWDs = append([]string(nil), root.CWDs...)
            return nil, []SkillErrorInfo{*skillErr}, outcome, nil
        }
        if !ok {
            return nil, nil, outcome, nil
        }
        if !skillMatchesCodexProductRestriction(&entry) {
            return nil, nil, outcome, nil
        }
        entry.Root = canonicalSkillRoot
        entry.ApplicableCWDs = append([]string(nil), root.CWDs...)
        return []SkillsListEntry{entry}, nil, outcome, nil
    }
    if !info.IsDir() {
        return nil, nil, outcome, nil
    }
    entries, skillErrors, err := walkSkillRoot(access, rootPath, canonicalRoot, root.Scope, root.PluginID, root.RemotePluginID, root.PluginRoot, root.AgentPlugin, root.CWDs)
    return entries, skillErrors, outcome, err
}""")

replace_once("appserver/skills.go", old_discover, new_discover)
print("discover ok")
