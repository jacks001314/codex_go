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
            // Rust #70337: a timed-out plugin root lookup fails the scan instead
            // of silently disabling the containment check.
            resolved, err := canonicalizeSkillRoot(walker.fs, pluginRoot)
            if err != nil {
                return nil, []SkillErrorInfo{skillRootTimeoutError(pluginRoot, applicableCWDs, err)}, errors.New("failed to resolve plugin root: " + err.Error())
            }
            walker.canonicalPluginRoot = resolved"""),
    go("""
            // Rust #70337: a timed-out plugin root lookup skips the root instead
            // of silently disabling the containment check.
            resolved, err := canonicalizeSkillRoot(walker.fs, pluginRoot)
            if err != nil {
                return nil, []SkillErrorInfo{skillRootTimeoutError(pluginRoot, applicableCWDs, err)}, nil
            }
            walker.canonicalPluginRoot = resolved"""),
)
print("ok")
