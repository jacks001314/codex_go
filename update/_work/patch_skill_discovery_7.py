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

# dedupBundledAndHostedSkills: accept system root info
replace_once(
    "appserver/skills.go",
    go("""
// dedupBundledAndHostedSkills collapses a bundled system skill and its curated
// hosted copy into one entry. The hosted copy wins only when it loaded, carries
// the expected remote plugin identity, does not broaden implicit invocation
// beyond the bundled skill, and the bundled skill was not disabled by config.
// A disabled hosted copy stays disabled without restoring the bundled one, and
// skills from other marketplaces are untouched.
func dedupBundledAndHostedSkills(entries []SkillsListEntry) []SkillsListEntry {
    out := entries
    for _, replacement := range hostedBundledSkillReplacements {
        isBundled := func(entry *SkillsListEntry) bool {
            return strings.EqualFold(strings.TrimSpace(entry.Scope), "system") && entry.Name == replacement.name
        }
        bundledIndex := -1
        for i := range out {
            if isBundled(&out[i]) {
                bundledIndex = i
                break
            }
        }
        disabled := false
        implicit := false
        if bundledIndex >= 0 {
            disabled = !out[bundledIndex].Enabled
            implicit = out[bundledIndex].AllowsImplicitInvocation()
        }"""),
    go("""
// dedupBundledAndHostedSkills collapses a bundled system skill and its curated
// hosted copy into one entry. The hosted copy wins only when it loaded, carries
// the expected remote plugin identity, does not broaden implicit invocation
// beyond the bundled skill, and the bundled skill was not disabled by config.
// A disabled hosted copy stays disabled without restoring the bundled one, and
// skills from other marketplaces are untouched.
//
// Rust #70175/#70337: when the bundled skill did not load (for instance because
// the system root timed out), its expected path under the system root still
// owns the name and path opt-outs. systemRootTimedOut additionally accepts a
// path opt-out that names the canonical spelling of that expected path.
func dedupBundledAndHostedSkills(entries []SkillsListEntry, systemRoot string, systemRootTimedOut bool) []SkillsListEntry {
    out := entries
    for _, replacement := range hostedBundledSkillReplacements {
        isBundled := func(entry *SkillsListEntry) bool {
            return strings.EqualFold(strings.TrimSpace(entry.Scope), "system") && entry.Name == replacement.name
        }
        bundledIndex := -1
        for i := range out {
            if isBundled(&out[i]) {
                bundledIndex = i
                break
            }
        }
        disabled := false
        implicit := false
        if bundledIndex >= 0 {
            disabled = !out[bundledIndex].Enabled
            implicit = out[bundledIndex].AllowsImplicitInvocation()
        }
        // Rust fallback path: system_root/<name>/SKILL.md.
        bundledPath := ""
        relativePath := filepath.Join(replacement.name, SkillFilename)
        if bundledIndex >= 0 {
            bundledPath = out[bundledIndex].Path
        } else if strings.TrimSpace(systemRoot) != "" {
            bundledPath = filepath.Join(strings.TrimSpace(systemRoot), relativePath)
        }
        isDisabledPath := func(path string) bool {
            if path == "" {
                return false
            }
            key := skillPathIdentityKey(path)
            return key != "" && skillPathDisabledByConfig(out, key)
        }
        disabled = disabled || isDisabledPath(bundledPath)
        if !disabled && systemRootTimedOut {
            // The system root could not be canonicalized, so also honor a path
            // opt-out naming another spelling of the expected bundled path.
            disabled = hostedBundledPathOptOut(out, replacement.name, relativePath)
        }"""),
)
print("dedup ok")
