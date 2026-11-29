package filesearch

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestScoreFuzzyMatchesAndReturnsIndices(t *testing.T) {
	score, indices, ok := Score("fr", "foo/report.txt")
	if !ok {
		t.Fatalf("expected match")
	}
	if score <= 0 {
		t.Fatalf("expected positive score, got %d", score)
	}
	if len(indices) != 2 || indices[0] != 0 || indices[1] != 4 {
		t.Fatalf("unexpected indices: %#v", indices)
	}
}

func TestScoreReturnsWholeGraphemesAsScalarOffsetsLikeRust(t *testing.T) {
	path := "e\u0301/👩‍💻target.txt"
	for _, tc := range []struct {
		query string
		want  []int
	}{
		{query: "target", want: []int{6, 7, 8, 9, 10, 11}},
		{query: "e👩t", want: []int{0, 1, 3, 4, 5, 6}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			_, got, ok := Score(tc.query, path)
			if !ok {
				t.Fatalf("Score(%q, %q) did not match", tc.query, path)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Score(%q, %q) indices = %#v, want %#v", tc.query, path, got, tc.want)
			}
		})
	}
}

func TestRunReturnsRequestedUnicodeIndexUnitLikeRust(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join("e\u0301", "👩‍💻target.txt")
	if err := os.MkdirAll(filepath.Join(dir, "e\u0301"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, path), nil, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	for _, tc := range []struct {
		name      string
		query     string
		indexUnit IndexUnit
		want      []int
	}{
		{name: "scalar basename", query: "target", indexUnit: IndexUnitScalar, want: []int{6, 7, 8, 9, 10, 11}},
		{name: "scalar full path", query: "e👩t", indexUnit: IndexUnitScalar, want: []int{0, 1, 3, 4, 5, 6}},
		{name: "grapheme basename", query: "target", indexUnit: IndexUnitGrapheme, want: []int{3, 4, 5, 6, 7, 8}},
		{name: "grapheme full path", query: "e👩t", indexUnit: IndexUnitGrapheme, want: []int{0, 2, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			results, err := Run(context.Background(), tc.query, []string{dir}, Options{Limit: 20, IndexUnit: tc.indexUnit})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if len(results.Matches) != 1 {
				t.Fatalf("matches = %#v, want one", results.Matches)
			}
			if got := results.Matches[0].Indices; !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("indices = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestGraphemeIndicesToScalarExpandsEveryScalarLikeRust(t *testing.T) {
	path := "e\u0301/👩‍💻target.txt"
	if got, want := GraphemeIndicesToScalar(path, []int{0, 2, 3}), []int{0, 1, 3, 4, 5, 6}; !reflect.DeepEqual(got, want) {
		t.Fatalf("GraphemeIndicesToScalar() = %#v, want %#v", got, want)
	}
}

func TestRunReturnsFilesAndDirectories(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "docs", "guides"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docs", "guides", "intro.md"), []byte("intro"), 0o600); err != nil {
		t.Fatalf("write intro: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docs", "readme.md"), []byte("readme"), 0o600); err != nil {
		t.Fatalf("write readme: %v", err)
	}
	results, err := Run(context.Background(), "guides", []string{dir}, Options{Limit: 20})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	foundDir := false
	for _, match := range results.Matches {
		if match.Path == "docs/guides" && match.MatchType == MatchDirectory {
			foundDir = true
		}
	}
	if !foundDir {
		t.Fatalf("expected directory match, got %#v", results.Matches)
	}
}

func TestRunHonorsExcludesAndLimit(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "alpha.txt"), []byte("alpha"), 0o600); err != nil {
		t.Fatalf("write alpha: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "alpha.log"), []byte("alpha"), 0o600); err != nil {
		t.Fatalf("write log: %v", err)
	}
	results, err := Run(context.Background(), "alpha", []string{dir}, Options{Limit: 1, Exclude: []string{"*.log"}})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if results.TotalMatchCount != 1 || len(results.Matches) != 1 || results.Matches[0].Path != "alpha.txt" {
		t.Fatalf("unexpected results: %#v", results)
	}
}

func TestOverlappingRootsShareResultSlotsByPath(t *testing.T) {
	dir := t.TempDir()
	parent := dir
	child := filepath.Join(dir, "sub")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for _, root := range []string{parent, child} {
		if err := os.WriteFile(filepath.Join(root, "target.txt"), nil, 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	for _, roots := range [][]string{
		{parent, child, parent},
		{child, parent, child},
	} {
		results, err := Run(context.Background(), "target", roots, Options{Limit: 2})
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if results.TotalMatchCount != 2 || len(results.Matches) != 2 {
			t.Fatalf("roots %v produced %d/%d matches, want 2/2: %#v", roots, results.TotalMatchCount, len(results.Matches), results.Matches)
		}
		got := map[string]string{}
		for _, match := range results.Matches {
			got[match.Root] = match.Path
		}
		if got[parent] != "target.txt" || got[child] != "target.txt" {
			t.Fatalf("roots %v attributed paths %#v", roots, got)
		}
	}
}

func TestFileNameFromPath(t *testing.T) {
	if got := FileNameFromPath("foo/bar.txt"); got != "bar.txt" {
		t.Fatalf("unexpected basename: %q", got)
	}
	if got := FileNameFromPath(""); got != "" {
		t.Fatalf("empty path should fall back to input: %q", got)
	}
}
