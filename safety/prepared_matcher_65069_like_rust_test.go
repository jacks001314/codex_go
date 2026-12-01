package safety

import "testing"

// TestPreparedMatcherReusesPolicyRootsLikeRust mirrors Rust #65069: one
// prepared matcher checks protected metadata and an ordinary writable file
// against the same policy and executor context.
func TestPreparedMatcherReusesPolicyRootsLikeRust(t *testing.T) {
	context := FileSystemPolicyContext{
		CWD:                    mustPathURI(t, "file:///workspace"),
		ProtectedMetadataNames: []string{".git", ".agents", ".codex", ".aws"},
	}
	policy := FileSystemPolicy{WritableRoots: []string{"."}}
	matcher := context.PrepareMatcher(&policy)

	results := make([]bool, 0, 5)
	for _, target := range []string{
		"file:///workspace/.git/config",
		"file:///workspace/.agents/config",
		"file:///workspace/.codex/config",
		"file:///workspace/.aws/config",
		"file:///workspace/ordinary.txt",
	} {
		results = append(results, matcher.CanWritePath(mustPathURI(t, target)))
	}
	want := []bool{false, false, false, false, true}
	for index := range want {
		if results[index] != want[index] {
			t.Fatalf("matcher results = %v, want %v", results, want)
		}
	}

	if len(matcher.resolvedRoots()) != 1 {
		t.Fatalf("resolved roots = %d, want the policy root resolved once", len(matcher.resolvedRoots()))
	}
	if matcher.fullDiskWrite {
		t.Fatalf("fullDiskWrite = %v, want false", matcher.fullDiskWrite)
	}
}
