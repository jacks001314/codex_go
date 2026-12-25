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

# walker struct: keep the canonical root
replace_once(
    "appserver/skills.go",
    go("""
type skillRootWalker struct {
    fs             SkillFileSystem
    root           string
    scope          string"""),
    go("""
type skillRootWalker struct {
    fs             SkillFileSystem
    root           string
    canonicalRoot  string
    scope          string"""),
)

# walkSkillRoot signature and init
replace_once(
    "appserver/skills.go",
    go("""
func walkSkillRoot(access SkillFileSystem, rootPath string, scope string, pluginID string, remotePluginID string, pluginRoot string, agentPlugin bool, applicableCWDs []string) ([]SkillsListEntry, []SkillErrorInfo, error) {
    walker := &skillRootWalker{
        fs:             skillFileSystemOrHost(access),
        root:           rootPath,
        scope:          scope,"""),
    go("""
func walkSkillRoot(access SkillFileSystem, rootPath string, canonicalRoot string, scope string, pluginID string, remotePluginID string, pluginRoot string, agentPlugin bool, applicableCWDs []string) ([]SkillsListEntry, []SkillErrorInfo, error) {
    if canonicalRoot == "" {
        canonicalRoot = rootPath
    }
    walker := &skillRootWalker{
        fs:             skillFileSystemOrHost(access),
        root:           rootPath,
        canonicalRoot:  canonicalRoot,
        scope:          scope,"""),
)

# agent plugin canonical plugin root: bounded lookup, error on timeout
replace_once(
    "appserver/skills.go",
    go("""
    walker.maxChildDirDepth = skillMaxScanDepth
    if agentPlugin {
        walker.maxChildDirDepth = 1
        if resolved, err := walker.fs.EvalSymlinks(strings.TrimSpace(walker.pluginRoot)); err == nil {
            walker.canonicalPluginRoot = filepath.Clean(resolved)
        } else if strings.TrimSpace(walker.pluginRoot) != "" {
            walker.canonicalPluginRoot = filepath.Clean(walker.pluginRoot)
        }
    }
    walker.markSeen(rootPath)
    if err := walker.walkDir(rootPath, 0); err != nil {
        return nil, nil, err
    }
    return walker.entries, walker.errors, nil
}"""),
    go("""
    walker.maxChildDirDepth = skillMaxScanDepth
    if agentPlugin {
        walker.maxChildDirDepth = 1
        pluginRoot := strings.TrimSpace(walker.pluginRoot)
        if pluginRoot != "" {
            // Rust #70337: a timed-out plugin root lookup fails the scan instead
            // of silently disabling the containment check.
            resolved, err := canonicalizeSkillRoot(walker.fs, pluginRoot)
            if err != nil {
                return nil, []SkillErrorInfo{skillRootTimeoutError(pluginRoot, applicableCWDs, err)}, errors.New("failed to resolve plugin root: " + err.Error())
            }
            walker.canonicalPluginRoot = resolved
        }
    }
    walker.markSeen(rootPath)
    if err := walker.walkDir(rootPath, 0); err != nil {
        if errors.Is(err, errSkillDiscoveryTimeout) {
            // Rust #70175: a stalled root walk warns and skips the root.
            return nil, []SkillErrorInfo{skillRootTimeoutError(rootPath, applicableCWDs, errors.New("failed to walk skills root "+rootPath+": "+err.Error()))}, nil
        }
        return nil, nil, err
    }
    return walker.entries, walker.errors, nil
}"""),
)

# walkDir: bounded ReadDir and timeout warning
replace_once(
    "appserver/skills.go",
    go("""
func (w *skillRootWalker) walkDir(dir string, depth int) error {
    children, err := w.fs.ReadDir(dir)
    if err != nil {
        if errors.Is(err, fs.ErrPermission) {
            // A hidden subtree is skipped with a warning, exactly like a read
            // failure of one skill file (Rust #59280).
            if skillErr := skillParseErrorInfo(dir, w.scope, "failed to read file: "+err.Error()); skillErr != nil {
                skillErr.ApplicableCWDs = append([]string(nil), w.applicableCWDs...)
                w.errors = append(w.errors, *skillErr)
            }
            return nil
        }
        return err
    }"""),
    go("""
func (w *skillRootWalker) walkDir(dir string, depth int) error {
    children, err := withSkillDiscoveryTimeout(func() ([]os.DirEntry, error) {
        return w.fs.ReadDir(dir)
    })
    if err != nil {
        if errors.Is(err, fs.ErrPermission) {
            // A hidden subtree is skipped with a warning, exactly like a read
            // failure of one skill file (Rust #59280).
            if skillErr := skillParseErrorInfo(dir, w.scope, "failed to read file: "+err.Error()); skillErr != nil {
                skillErr.ApplicableCWDs = append([]string(nil), w.applicableCWDs...)
                w.errors = append(w.errors, *skillErr)
            }
            return nil
        }
        // Rust #70175: each directory walk has its own deadline; a timeout
        // follows the usual I/O error path and skips the subtree.
        return err
    }"""),
)

# walkSymlink: bounded stat
replace_once(
    "appserver/skills.go",
    go("""
    info, err := w.fs.Stat(path)
    if err != nil || !info.IsDir() {
        return nil
    }
    return w.walkChildDir(path, parentDepth+1)
}"""),
    go("""
    info, err := skillDiscoveryStat(w.fs, path)
    if err != nil || !info.IsDir() {
        return nil
    }
    return w.walkChildDir(path, parentDepth+1)
}"""),
)

# dirIdentity: bounded canonicalize, no unresolved fallback on timeout
replace_once(
    "appserver/skills.go",
    go("""
func (w *skillRootWalker) dirIdentity(path string) string {
    if w.followSymlinks {
        if resolved, err := w.fs.EvalSymlinks(path); err == nil {
            return filepath.Clean(resolved)
        }
    }
    return filepath.Clean(path)
}"""),
    go("""
func (w *skillRootWalker) dirIdentity(path string) string {
    if w.followSymlinks {
        if resolved, err := canonicalizeSkillPath(w.fs, path); err == nil {
            return resolved
        }
    }
    return filepath.Clean(path)
}"""),
)

# addSkill: use canonical root instead of re-canonicalizing
replace_once(
    "appserver/skills.go",
    go("""
    if ok && skillMatchesCodexProductRestriction(&entry) {
        entry.Root = canonicalSkillRootForIdentity(w.root)
        entry.ApplicableCWDs = append([]string(nil), w.applicableCWDs...)
        w.entries = append(w.entries, entry)
    }
}"""),
    go("""
    if ok && skillMatchesCodexProductRestriction(&entry) {
        entry.Root = w.canonicalRoot
        entry.ApplicableCWDs = append([]string(nil), w.applicableCWDs...)
        w.entries = append(w.entries, entry)
    }
}"""),
)

# agentPluginSkillPathAllowed: bounded lookups
replace_once(
    "appserver/skills.go",
    go("""
func (w *skillRootWalker) agentPluginSkillPathAllowed(path string) bool {
    if filepath.Clean(filepath.Dir(filepath.Dir(path))) != filepath.Clean(w.root) {
        return false
    }
    resolved, err := w.fs.EvalSymlinks(path)
    if err != nil {
        return false
    }
    if w.canonicalPluginRoot == "" || !pathWithinSkillRoot(w.canonicalPluginRoot, filepath.Clean(resolved)) {
        return false
    }
    info, err := w.fs.Stat(path)
    return err == nil && info.Mode().IsRegular()
}"""),
    go("""
func (w *skillRootWalker) agentPluginSkillPathAllowed(path string) bool {
    if filepath.Clean(filepath.Dir(filepath.Dir(path))) != filepath.Clean(w.root) {
        return false
    }
    resolved, err := canonicalizeSkillPath(w.fs, path)
    if err != nil {
        return false
    }
    if w.canonicalPluginRoot == "" || !pathWithinSkillRoot(w.canonicalPluginRoot, resolved) {
        return false
    }
    info, err := skillDiscoveryStat(w.fs, path)
    return err == nil && info.Mode().IsRegular()
}"""),
)
print("walker ok")
