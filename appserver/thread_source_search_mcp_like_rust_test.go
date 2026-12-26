package appserver

import "testing"

func TestThreadSourceSearchMCPClassificationLikeRust(t *testing.T) {
	for _, source := range []ThreadSource{
		ThreadSourceUser,
		ThreadSourceSubagent,
		ThreadSourceGuardianReview,
		ThreadSourceMemoryConsolidation,
	} {
		if !source.IsRustBuiltin() {
			t.Fatalf("%q should be a built-in Rust thread source", source)
		}
		if got := RustThreadSourceKind(source); got != ThreadSourceKindBuiltin {
			t.Fatalf("RustThreadSourceKind(%q) = %v, want builtin", source, got)
		}
	}
	for _, source := range []ThreadSource{
		ThreadSourceAgentCreated,
		ThreadSource("temporary"),
		ThreadSource(""),
	} {
		if source.IsRustBuiltin() {
			t.Fatalf("%q should be a feature thread source", source)
		}
		if got := RustThreadSourceKind(source); got != ThreadSourceKindFeature {
			t.Fatalf("RustThreadSourceKind(%q) = %v, want feature", source, got)
		}
	}
	if got := RustThreadSourceKindForStart(nil); got != ThreadSourceKindUnspecified {
		t.Fatalf("nil start source kind = %v, want unspecified", got)
	}
	empty := ThreadSource("")
	if got := RustThreadSourceKindForStart(&empty); got != ThreadSourceKindFeature {
		t.Fatalf("explicit empty source kind = %v, want feature", got)
	}
}

func TestThreadStartSkipsSearchMCPPreferenceLikeRust(t *testing.T) {
	feature := ThreadSource("temporary")
	builtin := ThreadSourceUser
	emptyEnvs := []map[string]any{}
	nonEmptyEnvs := []map[string]any{{"id": "local"}}

	cases := []struct {
		name   string
		params *ThreadStartParams
		want   bool
	}{
		{"feature + empty environments skips", &ThreadStartParams{ThreadSource: &feature, Environments: emptyEnvs}, true},
		{"feature + nil environments applies", &ThreadStartParams{ThreadSource: &feature}, false},
		{"feature + non-empty environments applies", &ThreadStartParams{ThreadSource: &feature, Environments: nonEmptyEnvs}, false},
		{"builtin + empty environments applies", &ThreadStartParams{ThreadSource: &builtin, Environments: emptyEnvs}, false},
		{"nil source + empty environments applies", &ThreadStartParams{Environments: emptyEnvs}, false},
		{"nil params", nil, false},
	}
	for _, tc := range cases {
		if got := tc.params.ThreadStartSkipsSearchMCPPreference(); got != tc.want {
			t.Fatalf("%s: skip = %v, want %v", tc.name, got, tc.want)
		}
	}
}
