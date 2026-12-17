package memories

// MemorySearchWindow is one inclusive line window that matched every query.
type MemorySearchWindow struct {
	Start          int
	End            int
	MatchedQueries []bool
}

// ComputeMemorySearchWindows finds the earliest line at which each start line
// matches every query within maxLines. The output is ordered by start line.
func ComputeMemorySearchWindows(lineMatches [][]bool, maxLines int) []MemorySearchWindow {
	if len(lineMatches) == 0 || maxLines <= 0 {
		return nil
	}
	windows := make([]MemorySearchWindow, 0)
	for start := range lineMatches {
		if !anyMemoryQueryMatched(lineMatches[start]) {
			continue
		}
		last := start + maxLines - 1
		if last >= len(lineMatches) {
			last = len(lineMatches) - 1
		}
		flags := make([]bool, len(lineMatches[start]))
		for end := start; end <= last; end++ {
			for index, matched := range lineMatches[end] {
				flags[index] = flags[index] || matched
			}
			if allMemoryQueriesMatched(flags) {
				windows = append(windows, MemorySearchWindow{
					Start: start, End: end, MatchedQueries: append([]bool(nil), flags...),
				})
				break
			}
		}
	}
	return MinimalMemorySearchWindows(windows)
}

// MinimalMemorySearchWindows drops only windows strictly containing a later
// window. With earliest ends per start, equal consecutive ends leave the later
// and shorter window.
func MinimalMemorySearchWindows(windows []MemorySearchWindow) []MemorySearchWindow {
	if len(windows) == 0 {
		return nil
	}
	out := make([]MemorySearchWindow, 0, len(windows))
	for index, window := range windows {
		if index+1 < len(windows) && windows[index+1].End == window.End {
			continue
		}
		out = append(out, window)
	}
	return out
}

func anyMemoryQueryMatched(flags []bool) bool {
	for _, matched := range flags {
		if matched {
			return true
		}
	}
	return false
}

func allMemoryQueriesMatched(flags []bool) bool {
	for _, matched := range flags {
		if !matched {
			return false
		}
	}
	return true
}
