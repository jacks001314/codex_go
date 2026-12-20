package utils

import (
	"encoding/json"
	"testing"
)

// TestEnvironmentPathURIRoundTripsWithoutUsingReaderPlatformLikeRust mirrors
// Rust #69076 environment_path_uri_tests::registered_files_round_trip_without_using_the_readers_platform.
func TestEnvironmentPathURIRoundTripsWithoutUsingReaderPlatformLikeRust(t *testing.T) {
	for _, tc := range []struct {
		file   string
		suffix string
	}{
		{"file:///", "/"},
		{"file:///work/a%23%25", "/work/a%23%25"},
		{"file:///D:/a%20b", "/D:/a%20b"},
		{"file:///C%7C/work", "/C%7C/work"},
		{"file:///C:/work/NUL.txt", "/C:/work/NUL.txt"},
		{"file:///C:/log:notes", "/C:/log:notes"},
		{"file://server/pipe/a", "//server/pipe/a"},
		{"file://server/share/pipe/a", "//server/share/pipe/a"},
		{"file:///work/%FF", "/work/%FF"},
	} {
		reference, err := ParseEnvironmentPathURI("ENV://BUILD" + tc.suffix)
		if err != nil {
			t.Fatalf("%s: ParseEnvironmentPathURI() error = %v", tc.suffix, err)
		}
		if got := reference.EnvironmentID(); got != "build" {
			t.Fatalf("%s: environment id = %q, want build", tc.suffix, got)
		}
		if got := reference.Path().String(); got != tc.file {
			t.Fatalf("%s: path = %q, want %q", tc.suffix, got, tc.file)
		}
		data, err := json.Marshal(reference)
		if err != nil {
			t.Fatalf("%s: Marshal() error = %v", tc.suffix, err)
		}
		wantJSON, _ := json.Marshal("env://build" + tc.suffix)
		if string(data) != string(wantJSON) {
			t.Fatalf("%s: json = %s, want %s", tc.suffix, data, wantJSON)
		}
		var decoded EnvironmentPathURI
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("%s: Unmarshal() error = %v", tc.suffix, err)
		}
		if decoded.String() != reference.String() {
			t.Fatalf("%s: decoded = %q, want %q", tc.suffix, decoded.String(), reference.String())
		}
	}
}

// TestEnvironmentPathURIRegistrationsAndChatNamesAreDistinctLikeRust mirrors
// Rust #69076/#69097: registrations and model-facing chat aliases stay apart.
func TestEnvironmentPathURIRegistrationsAndChatNamesAreDistinctLikeRust(t *testing.T) {
	path, err := Parse("file:///a")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"Build", "env731", "env0001", "r", "a/b", "-x", "x.y", ""} {
		if _, err := NewEnvironmentPathURI(id, path); err == nil {
			t.Fatalf("NewEnvironmentPathURI(%q) accepted an invalid owner", id)
		}
	}
	if _, err := ParseEnvironmentPathURI("env://env731/a"); err == nil {
		t.Fatalf("registered URIs must reject a chat alias owner")
	}
	owner, _, err := ParseEnvironmentPath("env://ENV731/a")
	if err != nil {
		t.Fatalf("ParseEnvironmentPath(ENV731) error = %v", err)
	}
	if !owner.IsAlias() || owner.ID != "env731" {
		t.Fatalf("owner = %#v, want alias env731", owner)
	}
	if _, _, err := ParseEnvironmentPath("env://env0731/a"); err == nil {
		t.Fatalf("noncanonical alias should be rejected")
	}
}

// TestEnvironmentPathFileReadersCheckTargetNotRoutingHostLikeRust mirrors Rust
// #69097: Windows device, stream and IPC targets are rejected under the target
// path's conventions even when the reader runs on another OS.
func TestEnvironmentPathFileReadersCheckTargetNotRoutingHostLikeRust(t *testing.T) {
	cwdURI, err := Parse("file:///C:/work")
	if err != nil {
		t.Fatal(err)
	}
	cwd := NewRegisteredPath("build", cwdURI)
	if got := cwd.ResolveURI("log:notes"); got != nil {
		t.Fatalf("ResolveURI(log:notes) = %q, want nil", got.String())
	}
	for _, suffix := range []string{
		"/C:/%4EUL.txt",
		"/C:/log%3Anotes",
		"//server/PiPe/a",
		"//server/IPC$/a",
	} {
		link := "env://local" + suffix
		saved, err := ParseEnvironmentPathURI(link)
		if err != nil {
			t.Fatalf("%s: ParseEnvironmentPathURI() error = %v", link, err)
		}
		if err := saved.Path().CheckFileLinkTarget(); err == nil {
			t.Fatalf("%s: CheckFileLinkTarget() accepted an unsafe target", link)
		}
		if _, _, err := ParseEnvironmentPath(link); err == nil {
			t.Fatalf("%s: ParseEnvironmentPath() accepted an unsafe target", link)
		}
		if _, _, err := ParseEnvironmentPath("env://env731" + suffix); err == nil {
			t.Fatalf("%s: ParseEnvironmentPath() accepted an unsafe alias target", link)
		}
	}
	for _, suffix := range []string{
		"/work/log:notes",
		"/C:/NUL/report",
		"//server/share/NUL.txt",
	} {
		link := "env://build" + suffix
		saved, err := ParseEnvironmentPathURI(link)
		if err != nil {
			t.Fatalf("%s: ParseEnvironmentPathURI() error = %v", link, err)
		}
		_, parsed, err := ParseEnvironmentPath(link)
		if err != nil {
			t.Fatalf("%s: ParseEnvironmentPath() error = %v", link, err)
		}
		if saved.Path().String() != parsed.String() {
			t.Fatalf("%s: saved path = %q, parsed = %q", link, saved.Path(), parsed)
		}
	}
}

// TestEnvironmentPathRejectAmbiguousOrMalformedReferencesLikeRust mirrors Rust
// #69076: ambiguous or malformed references fail before URL normalization.
func TestEnvironmentPathRejectAmbiguousOrMalformedReferencesLikeRust(t *testing.T) {
	for _, suffix := range []string{
		"/%2e./x",
		"/a%2Fb",
		"/a%zz",
		"/C|/a",
		"//1/share",
		"//server//file",
		"//server/",
		"/C:/a%5Cb",
		"/file/",
	} {
		if _, err := ParseEnvironmentPathURI("env://build" + suffix); err == nil {
			t.Fatalf("ParseEnvironmentPathURI(env://build%s) accepted an ambiguous reference", suffix)
		}
	}
}

// TestEnvironmentPathWindowsRootsHaveOneSpellingLikeRust mirrors Rust #69076:
// drive and UNC roots normalize to one trailing-separator spelling.
func TestEnvironmentPathWindowsRootsHaveOneSpellingLikeRust(t *testing.T) {
	root, err := ParseEnvironmentPathURI("env://build/C:")
	if err != nil {
		t.Fatalf("ParseEnvironmentPathURI(C:) error = %v", err)
	}
	if got := root.String(); got != "env://build/C:/" {
		t.Fatalf("drive root = %q, want env://build/C:/", got)
	}
	file, err := Parse("file:///C:")
	if err != nil {
		t.Fatal(err)
	}
	fromFile, err := NewEnvironmentPathURI("build", file)
	if err != nil {
		t.Fatalf("NewEnvironmentPathURI(C:) error = %v", err)
	}
	if fromFile.String() != root.String() {
		t.Fatalf("file root = %q, want %q", fromFile.String(), root.String())
	}
	share, err := ParseEnvironmentPathURI("env://build//server/share")
	if err != nil {
		t.Fatalf("ParseEnvironmentPathURI(//server/share) error = %v", err)
	}
	if got := share.String(); got != "env://build//server/share/" {
		t.Fatalf("share root = %q, want env://build//server/share/", got)
	}
}

// TestEnvironmentPathEquivalentPathsHaveOneFileKeyLikeRust mirrors Rust #69076:
// equivalent references collapse to one key without changing the file.
func TestEnvironmentPathEquivalentPathsHaveOneFileKeyLikeRust(t *testing.T) {
	file, err := Parse("file:///work/a%FF")
	if err != nil {
		t.Fatal(err)
	}
	key, err := NewEnvironmentPathURI("build", file)
	if err != nil {
		t.Fatalf("NewEnvironmentPathURI() error = %v", err)
	}
	link, err := ParseEnvironmentPathURI("env://build/work//%61%ff")
	if err != nil {
		t.Fatalf("ParseEnvironmentPathURI() error = %v", err)
	}
	if link.String() != key.String() {
		t.Fatalf("equivalent link = %q, want %q", link.String(), key.String())
	}
	if got := link.String(); got != "env://build/work/a%FF" {
		t.Fatalf("link = %q, want env://build/work/a%%FF", got)
	}
}
