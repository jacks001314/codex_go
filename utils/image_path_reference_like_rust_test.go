package utils

import "testing"

// TestExactNativeTextPreservesFileIdentityLikeRust mirrors Rust #69103
// api_path_string_tests::exact_native_text_preserves_file_identity: a path URI
// renders to native text only when parsing that text names the same file.
func TestExactNativeTextPreservesFileIdentityLikeRust(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		want    string
		present bool
	}{
		{"file:///work/%28report%29", "/work/(report)", true},
		{"file:///work/%EF%BF%BD", "/work/\uFFFD", true},
		{"file:///work/%FE", "", false},
		{"file:///work/a%2Fb", "", false},
		{"file://server/share/a%20b", `\\server\share\a b`, true},
	} {
		uri, err := Parse(tc.raw)
		if err != nil {
			t.Fatalf("%s: Parse() error = %v", tc.raw, err)
		}
		convention, ok := uri.InferConvention()
		if !ok {
			t.Fatalf("%s: InferConvention() = false", tc.raw)
		}
		native, present := LegacyAppPathStringFromPathURIExact(uri, convention)
		if present != tc.present {
			t.Fatalf("%s: exact present = %v, want %v (value %q)", tc.raw, present, tc.present, native.Value)
		}
		if present && native.Value != tc.want {
			t.Fatalf("%s: exact = %q, want %q", tc.raw, native.Value, tc.want)
		}
	}
}

// TestOpaqueFallbackRequiresAnAbsoluteNativePathLikeRust mirrors Rust #69103
// render_opaque_fallback: an opaque payload renders only when its bytes encode
// an absolute path for the requested convention, and non-UTF-8 POSIX bytes
// become the replacement character.
func TestOpaqueFallbackRequiresAnAbsoluteNativePathLikeRust(t *testing.T) {
	for _, tc := range []struct {
		uri     string
		conv    PathConvention
		want    string
		invalid bool
	}{
		{"file:///%00/bad/path/L3RtcC9udWxsLQAt_y1ieXRl", ConventionPosix, "/tmp/null-\x00-\uFFFD-byte", false},
		{"file:///%00/bad/path/XABcAC4AXABDAE8ATQAxAFwA", ConventionWindows, `\\.\COM1\`, false},
		{"file:///%00/bad/path/YQ", ConventionPosix, "", true},
		{"file:///%00/bad/path/L3RtcC9udWxsLQAt_y1ieXRl", ConventionWindows, "", true},
	} {
		uri, err := Parse(tc.uri)
		if err != nil {
			t.Fatalf("%s: Parse() error = %v", tc.uri, err)
		}
		rendered, err := LegacyAppPathStringFromURI(uri, tc.conv)
		if tc.invalid {
			if err == nil {
				t.Fatalf("%s as %s = %q, want an opaque fallback error", tc.uri, tc.conv, rendered.Value)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s as %s: error = %v", tc.uri, tc.conv, err)
		}
		if rendered.Value != tc.want {
			t.Fatalf("%s as %s = %q, want %q", tc.uri, tc.conv, rendered.Value, tc.want)
		}
	}
}

// TestNativeRenderingReplacesInvalidUTF8LikeRust mirrors Rust #69103
// renders_lossily: percent-decoded POSIX and UNC segments that are not UTF-8
// become the replacement character instead of raw bytes.
func TestNativeRenderingReplacesInvalidUTF8LikeRust(t *testing.T) {
	for _, raw := range []string{"file:///tmp/non-utf8-%FF", "file:///tmp/non-utf8-%A0"} {
		uri, err := Parse(raw)
		if err != nil {
			t.Fatalf("%s: Parse() error = %v", raw, err)
		}
		rendered, err := LegacyAppPathStringFromURI(uri, ConventionPosix)
		if err != nil {
			t.Fatalf("%s: error = %v", raw, err)
		}
		if rendered.Value != "/tmp/non-utf8-\uFFFD" {
			t.Fatalf("%s = %q, want lossy replacement", raw, rendered.Value)
		}
	}
}

// TestImageViewFileReferenceKeepsRemoteImagesVisibleLikeRust mirrors Rust
// #69103 LegacyAppPathString::with_file_reference: a remote image stays
// visible even when its path cannot safely link to a local file.
func TestImageViewFileReferenceKeepsRemoteImagesVisibleLikeRust(t *testing.T) {
	for _, tc := range []struct {
		spelling string
		owner    string
		label    string
		link     string
	}{
		{"file:///D:/repo/chart.png", "build", `D:\repo\chart.png`, "env://build/D:/repo/chart.png"},
		{"file:///D:/NUL.png", "build", `[remote] D:\NUL.png`, ""},
		{"file:///tmp/%FE/a.png", "build", "file:///tmp/%FE/a.png", "env://build/tmp/%FE/a.png"},
		{"file:///tmp/%EF%BF%BD/a.png", "build", "/tmp/\uFFFD/a.png", "env://build/tmp/%EF%BF%BD/a.png"},
		{"file:///tmp/a.png", "Build_1", "[remote] /tmp/a.png", ""},
		{"file:///tmp/a.png", "", "/tmp/a.png", ""},
	} {
		label, link := ImageViewFileReference(tc.spelling, tc.owner)
		if label != tc.label {
			t.Fatalf("%s/%s: label = %q, want %q", tc.spelling, tc.owner, label, tc.label)
		}
		got := ""
		if link != nil {
			got = link.String()
		}
		if got != tc.link {
			t.Fatalf("%s/%s: link = %q, want %q", tc.spelling, tc.owner, got, tc.link)
		}
	}
}
