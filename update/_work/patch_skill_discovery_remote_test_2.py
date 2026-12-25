import sys
sys.path.insert(0, "update/_work")
from patchlib import replace_once

P = "appserver/skill_discovery_bounds_remote_like_rust_test.go"

replace_once(
    P,
    """\tif len(warnings) != 1 || !strings.Contains(warnings[0], "timed out reading plugin manifest") {
\t\tt.Fatalf("warnings = %#v, want a manifest timeout warning", warnings)
\t}
""",
    """\t// The ownership classifier probes the same manifest, so it reports its own
\t// timeout warning alongside the skipped skill.
\tfound := false
\tfor _, warning := range warnings {
\t\tif strings.Contains(warning, "timed out reading plugin manifest") {
\t\t\tfound = true
\t\t}
\t}
\tif !found {
\t\tt.Fatalf("warnings = %#v, want a manifest timeout warning", warnings)
\t}
""",
)
print("done")
