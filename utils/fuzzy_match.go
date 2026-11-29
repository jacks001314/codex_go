package utils

import (
	"math"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

var matchCaseFold = cases.Fold()
var matchLower = cases.Lower(language.Und)

// FoldForMatch normalizes text for exact, prefix, and fuzzy matching. It uses
// simple Unicode folding without expanding characters such as ß to ss, then
// applies full lowercasing so expansions such as İ to i + combining dot remain
// visible to the matcher.
func FoldForMatch(text string) string {
	var folded strings.Builder
	for _, r := range text {
		folded.WriteString(foldMatchRune(r))
	}
	return folded.String()
}

func foldMatchRune(r rune) string {
	value := string(r)
	simple := matchCaseFold.String(value)
	if utf8.RuneCountInString(simple) == 1 {
		value = simple
	}
	return matchLower.String(value)
}

// FuzzyMatch performs a case-folded subsequence match. Indices refer to rune
// positions in the original candidate and score smaller matches first.
func FuzzyMatch(candidate string, query string) ([]int, int, bool) {
	if query == "" {
		return nil, math.MaxInt32, true
	}

	var foldedCandidate []rune
	var foldedToOriginal []int
	for originalIndex, r := range []rune(candidate) {
		for _, foldedRune := range foldMatchRune(r) {
			foldedCandidate = append(foldedCandidate, foldedRune)
			foldedToOriginal = append(foldedToOriginal, originalIndex)
		}
	}
	foldedQuery := []rune(FoldForMatch(query))
	if len(foldedQuery) == 0 {
		return nil, math.MaxInt32, true
	}

	indices := make([]int, 0, len(foldedQuery))
	first := -1
	last := -1
	cursor := 0
	for _, queryRune := range foldedQuery {
		found := -1
		for cursor < len(foldedCandidate) {
			if foldedCandidate[cursor] == queryRune {
				found = cursor
				cursor++
				break
			}
			cursor++
		}
		if found < 0 {
			return nil, 0, false
		}
		originalIndex := foldedToOriginal[found]
		if len(indices) == 0 || indices[len(indices)-1] != originalIndex {
			indices = append(indices, originalIndex)
		}
		if first < 0 {
			first = found
		}
		last = found
	}

	score := (last - first + 1) - len(foldedQuery)
	if score < 0 {
		score = 0
	}
	if first == 0 {
		score -= 100
	}
	return indices, score, true
}
