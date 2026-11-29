package tea

import (
	"reflect"
	"testing"

	"codex_go/filesearch"
	mentionsv2 "codex_go/tui/bottom_pane/mentions_v2"
)

func TestMentionFileSearchExpandsProtocolGraphemeIndicesForTUILikeRust(t *testing.T) {
	model := &Model{
		mentionPopup:                mentionsv2.NewPopupWithQuery(nil, "e👩t"),
		mentionFileSearchGeneration: 1,
	}
	path := "e\u0301/👩‍💻target.txt"
	model.applyMentionFileSearchResult(MentionFileSearchResultMsg{
		Generation: 1,
		Query:      "e👩t",
		Matches: []filesearch.FileMatch{{
			Path:      path,
			MatchType: filesearch.MatchFile,
			Indices:   []int{0, 2, 3},
		}},
	})
	if len(model.mentionPopup.FileSearch.Matches) != 1 {
		t.Fatalf("matches = %#v, want one", model.mentionPopup.FileSearch.Matches)
	}
	if got, want := model.mentionPopup.FileSearch.Matches[0].Indices, []int{0, 1, 3, 4, 5, 6}; !reflect.DeepEqual(got, want) {
		t.Fatalf("TUI scalar indices = %#v, want %#v", got, want)
	}
}
