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

replace_once(
    "appserver/skills.go",
    go("""
func (w *skillRootWalker) addSkill(path string) {
    if w.agentPlugin && !w.agentPluginSkillPathAllowed(path) {
        return
    }
    entry, skillErr, ok := entryFromPath(w.fs, path, w.scope, w.pluginID, w.remotePluginID, w.pluginRoot, w.agentPlugin)"""),
    go("""
func (w *skillRootWalker) addSkill(path string) {
    if w.agentPlugin {
        allowed, containmentErr := w.agentPluginSkillPathAllowed(path)
        if containmentErr != nil {
            containmentErr.ApplicableCWDs = append([]string(nil), w.applicableCWDs...)
            w.errors = append(w.errors, *containmentErr)
            return
        }
        if !allowed {
            return
        }
    }
    entry, skillErr, ok := entryFromPath(w.fs, path, w.scope, w.pluginID, w.remotePluginID, w.pluginRoot, w.agentPlugin)"""),
)

replace_once(
    "appserver/skills.go",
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
    go("""
func (w *skillRootWalker) agentPluginSkillPathAllowed(path string) (bool, *SkillErrorInfo) {
    if filepath.Clean(filepath.Dir(filepath.Dir(path))) != filepath.Clean(w.root) {
        return false, nil
    }
    resolved, err := canonicalizeSkillPath(w.fs, path)
    if err != nil {
        // Rust #70337: a timed-out resolution is a reported load error.
        return false, skillParseErrorInfo(path, w.scope, err.Error())
    }
    if w.canonicalPluginRoot == "" || !pathWithinSkillRoot(w.canonicalPluginRoot, resolved) {
        return false, nil
    }
    info, err := skillDiscoveryStat(w.fs, path)
    if err != nil {
        if errors.Is(err, errSkillDiscoveryTimeout) {
            return false, skillParseErrorInfo(path, w.scope, "timed out inspecting Agent Plugin skill")
        }
        return false, nil
    }
    return info.Mode().IsRegular(), nil
}"""),
)
print("ok")
