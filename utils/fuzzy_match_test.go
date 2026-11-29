package utils

import (
	"math"
	"reflect"
	"testing"
)

func TestFuzzyMatchUsesRustUnicodeFolding(t *testing.T) {
	tests := []struct {
		candidate string
		query     string
		indices   []int
		score     int
		matches   bool
	}{
		{candidate: "hello", query: "hl", indices: []int{0, 2}, score: -99, matches: true},
		{candidate: "FooBar", query: "foO", indices: []int{0, 1, 2}, score: -100, matches: true},
		{candidate: "İstanbul", query: "is", indices: []int{0, 1}, score: -99, matches: true},
		{candidate: "abc", query: "abc", indices: []int{0, 1, 2}, score: -100, matches: true},
		{candidate: "a-b-c", query: "abc", indices: []int{0, 2, 4}, score: -98, matches: true},
		{candidate: "my_file_name", query: "file", indices: []int{3, 4, 5, 6}, score: 0, matches: true},
		{candidate: "anything", query: "", score: math.MaxInt32, matches: true},
		{candidate: "ΟΣ", query: "ος", indices: []int{0, 1}, score: -100, matches: true},
		{candidate: "ος", query: "σ", indices: []int{1}, score: 0, matches: true},
		{candidate: "ſ", query: "s", indices: []int{0}, score: -100, matches: true},
		{candidate: "straße", query: "strasse", matches: false},
		{candidate: "İ", query: "i\u0307", indices: []int{0}, score: -100, matches: true},
	}
	for _, test := range tests {
		indices, score, matches := FuzzyMatch(test.candidate, test.query)
		if matches != test.matches || !reflect.DeepEqual(indices, test.indices) || matches && score != test.score {
			t.Fatalf("FuzzyMatch(%q, %q) = (%#v, %d, %v), want (%#v, %d, %v)", test.candidate, test.query, indices, score, matches, test.indices, test.score, test.matches)
		}
	}
}

func TestFoldForMatchKeepsSimpleCaseFoldSemantics(t *testing.T) {
	for input, want := range map[string]string{
		"Σσς": "σσσ",
		"ſS":  "ss",
		"ß":   "ß",
		"İ":   "i\u0307",
	} {
		if got := FoldForMatch(input); got != want {
			t.Fatalf("FoldForMatch(%q) = %q, want %q", input, got, want)
		}
	}
}
