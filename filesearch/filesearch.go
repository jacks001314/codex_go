package filesearch

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

type MatchType string

const (
	MatchFile      MatchType = "file"
	MatchDirectory MatchType = "directory"
)

type FileMatch struct {
	Score     int       `json:"score"`
	Path      string    `json:"path"`
	MatchType MatchType `json:"match_type"`
	Root      string    `json:"root"`
	FileName  string    `json:"file_name,omitempty"`
	Indices   []int     `json:"indices"`
}

func (m *FileMatch) FullPath() string {
	if m == nil {
		return ""
	}
	return filepath.Join(m.Root, m.Path)
}

func (m *FileMatch) MarshalJSON() ([]byte, error) {
	fileName := m.FileName
	if fileName == "" {
		fileName = FileNameFromPath(m.Path)
	}
	var indices []int
	if m.Indices != nil {
		indices = append([]int(nil), m.Indices...)
	}
	return json.Marshal(struct {
		Root      string    `json:"root"`
		Path      string    `json:"path"`
		MatchType MatchType `json:"match_type"`
		FileName  string    `json:"file_name"`
		Score     int       `json:"score"`
		Indices   []int     `json:"indices"`
	}{
		Root:      m.Root,
		Path:      m.Path,
		MatchType: m.MatchType,
		FileName:  fileName,
		Score:     m.Score,
		Indices:   indices,
	})
}

type Results struct {
	Matches         []FileMatch `json:"matches"`
	TotalMatchCount int         `json:"total_match_count"`
}

// IndexUnit selects the coordinate system used for fuzzy-match offsets.
type IndexUnit int

const (
	// IndexUnitNone omits match offsets.
	IndexUnitNone IndexUnit = iota
	// IndexUnitGrapheme returns one offset per matched extended grapheme cluster.
	IndexUnitGrapheme
	// IndexUnitScalar returns every Unicode scalar in each matched grapheme.
	IndexUnitScalar
)

type Options struct {
	Limit   int
	Exclude []string
	// IndexUnit controls whether and how Run returns match offsets.
	IndexUnit     IndexUnit
	IncludeHidden bool
}

func DefaultOptions() Options {
	return Options{Limit: 20}
}

func Run(ctx context.Context, pattern string, roots []string, options Options) (*Results, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(pattern) == "" {
		return nil, fmt.Errorf("search pattern is required")
	}
	if len(roots) == 0 {
		return nil, fmt.Errorf("at least one search directory is required")
	}
	if options.Limit <= 0 {
		options.Limit = 20
	}
	matches := []FileMatch{}
	total := 0
	// Rust #60845: repeated roots collapse to one walk, and a path reachable
	// from several requested roots is reported once, attributed to the deepest
	// root that contains it.
	uniqueRoots := make([]string, 0, len(roots))
	seenRoots := make(map[string]bool, len(roots))
	for _, root := range roots {
		absRoot, err := filepath.Abs(root)
		if err != nil {
			return nil, err
		}
		absRoot = filepath.Clean(absRoot)
		if seenRoots[absRoot] {
			continue
		}
		seenRoots[absRoot] = true
		uniqueRoots = append(uniqueRoots, absRoot)
	}
	seenEntries := make(map[string]bool)
	for _, absRoot := range uniqueRoots {
		err := filepath.WalkDir(absRoot, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			name := entry.Name()
			if !options.IncludeHidden && strings.HasPrefix(name, ".") && path != absRoot {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			ownerRoot := deepestRootFor(path, uniqueRoots)
			if ownerRoot == "" {
				return nil
			}
			relative, err := filepath.Rel(ownerRoot, path)
			if err != nil || relative == "." {
				return nil
			}
			relative = filepath.ToSlash(relative)
			key := ownerRoot + "\x00" + relative
			if seenEntries[key] {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			seenEntries[key] = true
			if excluded(relative, options.Exclude) {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			score, scalarIndices, ok := Score(pattern, relative)
			if !ok {
				return nil
			}
			total++
			matchType := MatchFile
			if entry.IsDir() {
				matchType = MatchDirectory
			}
			if options.IndexUnit != IndexUnitNone {
				indices := scalarIndices
				if options.IndexUnit == IndexUnitGrapheme {
					indices = scalarIndicesToGrapheme(relative, indices)
				}
				matches = append(matches, FileMatch{Score: score, Path: relative, MatchType: matchType, Root: ownerRoot, Indices: indices})
				return nil
			}
			matches = append(matches, FileMatch{Score: score, Path: relative, MatchType: matchType, Root: ownerRoot})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if !strings.ContainsAny(pattern, "/\\") {
		promoteBasenameMatches(pattern, matches, options.IndexUnit)
	}
	sort.SliceStable(matches, func(i int, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		return matches[i].Path < matches[j].Path
	})
	if len(matches) > options.Limit {
		matches = matches[:options.Limit]
	}
	return &Results{Matches: matches, TotalMatchCount: total}, nil
}

// deepestRootFor reports the requested root that most specifically contains
// path, so nested roots share one result instead of duplicating their subtree.
func deepestRootFor(path string, roots []string) string {
	best := ""
	for _, root := range roots {
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if len(root) > len(best) {
			best = root
		}
	}
	return best
}

func Score(pattern string, candidate string) (int, []int, bool) {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	candidateLower := strings.ToLower(candidate)
	if pattern == "" {
		return 0, nil, false
	}
	patternRunes := []rune(pattern)
	candidateRunes := []rune(candidateLower)
	indices := make([]int, 0, len(patternRunes))
	searchFrom := 0
	score := 0
	lastIndex := -1
	for _, ch := range patternRunes {
		index := -1
		for i := searchFrom; i < len(candidateRunes); i++ {
			if candidateRunes[i] == ch {
				index = i
				break
			}
		}
		if index < 0 {
			return 0, nil, false
		}
		indices = append(indices, index)
		if index == 0 || candidateRunes[index-1] == '/' || candidateRunes[index-1] == '-' || candidateRunes[index-1] == '_' || candidateRunes[index-1] == '.' {
			score += 15
		} else {
			score += 5
		}
		if lastIndex >= 0 && index == lastIndex+1 {
			score += 8
		}
		lastIndex = index
		searchFrom = index + 1
	}
	score -= len(candidateLower) / 8
	return score, expandMatchedGraphemes(candidate, indices), true
}

// fileNameMatchBonus separates promoted filename matches from scores that only
// match parent directory names, so the two groups never interleave.
const fileNameMatchBonus = 1 << 16

// promoteBasenameMatches mirrors Rust #59709: for a single fuzzy query without
// path separators, filename matches are ranked ahead of parent-directory matches
// before the result limit is applied. Exact filenames rank first, then the
// strongest exact directory name, then any other matching filename; remaining
// directory matches keep their path-ordered scores.
func promoteBasenameMatches(pattern string, matches []FileMatch, indexUnit IndexUnit) {
	needleLen := len([]rune(pattern))
	exactDirectoryFound := false
	for i := range matches {
		match := &matches[i]
		name := FileNameFromPath(match.Path)
		nameScore, nameIndices, ok := Score(pattern, name)
		if !ok {
			continue
		}
		exact := len([]rune(name)) == needleLen
		switch {
		case match.MatchType == MatchFile:
			bonus := fileNameMatchBonus
			if exact {
				bonus = 3 * fileNameMatchBonus
			}
			match.Score = bonus + nameScore
			if match.Indices != nil {
				if indexUnit == IndexUnitGrapheme {
					nameIndices = scalarIndicesToGrapheme(name, nameIndices)
				}
				match.Indices = offsetIndices(nameIndices, indexOffset(match.Path, name, indexUnit))
			}
		case exact && !exactDirectoryFound:
			// Keep the strongest exact folder; later folders with the same name
			// compete in path order so they cannot crowd out matching files.
			exactDirectoryFound = true
			match.Score = 2*fileNameMatchBonus + match.Score
		}
	}
}

func indexOffset(path string, name string, unit IndexUnit) int {
	prefix := strings.TrimSuffix(path, name)
	if unit == IndexUnitGrapheme {
		return graphemeCount(prefix)
	}
	return utf8.RuneCountInString(prefix)
}

func graphemeCount(text string) int {
	count := 0
	graphemes := uniseg.NewGraphemes(text)
	for graphemes.Next() {
		count++
	}
	return count
}

func expandMatchedGraphemes(text string, indices []int) []int {
	if len(indices) == 0 {
		return indices
	}
	matched := make(map[int]bool, len(indices))
	for _, index := range indices {
		matched[index] = true
	}
	out := make([]int, 0, len(indices))
	scalarStart := 0
	graphemes := uniseg.NewGraphemes(text)
	for graphemes.Next() {
		scalarEnd := scalarStart + utf8.RuneCountInString(graphemes.Str())
		graphemeMatched := false
		for index := scalarStart; index < scalarEnd; index++ {
			if matched[index] {
				graphemeMatched = true
				break
			}
		}
		if graphemeMatched {
			for index := scalarStart; index < scalarEnd; index++ {
				out = append(out, index)
			}
		}
		scalarStart = scalarEnd
	}
	return out
}

func scalarIndicesToGrapheme(text string, indices []int) []int {
	if len(indices) == 0 {
		return indices
	}
	matched := make(map[int]bool, len(indices))
	for _, index := range indices {
		matched[index] = true
	}
	out := make([]int, 0, len(indices))
	scalarStart := 0
	graphemeIndex := 0
	graphemes := uniseg.NewGraphemes(text)
	for graphemes.Next() {
		scalarEnd := scalarStart + utf8.RuneCountInString(graphemes.Str())
		for index := scalarStart; index < scalarEnd; index++ {
			if matched[index] {
				out = append(out, graphemeIndex)
				break
			}
		}
		scalarStart = scalarEnd
		graphemeIndex++
	}
	return out
}

// GraphemeIndicesToScalar expands grapheme offsets into all Unicode scalar
// offsets in each matched grapheme.
func GraphemeIndicesToScalar(text string, indices []int) []int {
	if len(indices) == 0 {
		return indices
	}
	matched := make(map[int]bool, len(indices))
	for _, index := range indices {
		matched[index] = true
	}
	out := make([]int, 0, len(indices))
	scalarStart := 0
	graphemeIndex := 0
	graphemes := uniseg.NewGraphemes(text)
	for graphemes.Next() {
		scalarEnd := scalarStart + utf8.RuneCountInString(graphemes.Str())
		if matched[graphemeIndex] {
			for index := scalarStart; index < scalarEnd; index++ {
				out = append(out, index)
			}
		}
		scalarStart = scalarEnd
		graphemeIndex++
	}
	return out
}

func offsetIndices(indices []int, offset int) []int {
	if len(indices) == 0 || offset == 0 {
		return indices
	}
	out := make([]int, len(indices))
	for i, index := range indices {
		out[i] = index + offset
	}
	return out
}

func FileNameFromPath(path string) string {
	name := filepath.Base(path)
	if name == "." || name == string(filepath.Separator) {
		return path
	}
	return name
}

func excluded(relative string, patterns []string) bool {
	for _, pattern := range patterns {
		pattern = strings.TrimSpace(filepath.ToSlash(pattern))
		if pattern == "" {
			continue
		}
		if ok, _ := filepath.Match(pattern, relative); ok {
			return true
		}
		if strings.HasSuffix(pattern, "/**") && strings.HasPrefix(relative, strings.TrimSuffix(pattern, "/**")+"/") {
			return true
		}
		if strings.Contains(pattern, "/") {
			continue
		}
		if ok, _ := filepath.Match(pattern, filepath.Base(relative)); ok {
			return true
		}
	}
	return false
}
