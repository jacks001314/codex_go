package recap

import (
	"strings"
	"testing"
	"time"
)

func TestFilmMatchesRustSceneAndCaptionContracts(t *testing.T) {
	short := NewFilm(Stats{})
	for i := 1; i < len(short.Cues); i++ {
		if short.Cues[i-1] >= short.Cues[i] {
			t.Fatalf("short cues not strictly increasing: %v", short.Cues)
		}
	}
	stats := Stats{
		Tokens:        259_000_000_000,
		Agents:        2,
		Goals:         100,
		LongestThread: [2]int{40, 1234},
		LongestGoal:   2*86400 + 5*3600,
		Tools:         2,
	}
	film := NewFilm(stats)
	if len(film.Cards) != 4 || film.Cards[0].Title != "Your year" || film.Cards[3].Title != "Thanks for building with me." {
		t.Fatalf("unexpected film: %+v", film.Cards)
	}
	if film.Cards[0].Scene != SceneCurl || film.Cards[2].Scene != SceneColony {
		t.Fatalf("unexpected scenes: %+v", film.Cards)
	}
	if got := film.Cards[len(film.Cards)-1].Lines[0]; got != "Here’s to what you make next." {
		t.Fatalf("farewell = %q", got)
	}
}

func TestFilmWorkCaptionsAgreeWithCounts(t *testing.T) {
	for _, tc := range []struct {
		tokens int64
		want   string
	}{
		{1, "1 token"},
		{1_250_000, "1.25 million tokens"},
		{999_500_000_000, "1 trillion tokens"},
	} {
		film := NewFilm(Stats{Tokens: tc.tokens, Tools: 1, Agents: 1})
		var work Card
		for _, card := range film.Cards {
			if card.Title == "Your work" {
				work = card
				break
			}
		}
		if len(work.Lines) != 3 || work.Lines[0] != tc.want || work.Lines[1] != "1 tool call" || work.Lines[2] != "1 subagent" {
			t.Fatalf("tokens=%d work=%v", tc.tokens, work.Lines)
		}
	}
}

func TestStreakAndWeekdayRules(t *testing.T) {
	days := map[time.Time]struct{}{}
	for _, day := range []int{1, 2, 3, 6} {
		days[time.Date(2026, 3, day, 0, 0, 0, 0, time.UTC)] = struct{}{}
	}
	stats := Stats{Days: days, Weekdays: [7]int{0, 1, 0, 0, 0, 0, 0}}
	if got := stats.Streak(); got != 3 {
		t.Fatalf("streak = %d, want 3", got)
	}
	film := NewFilm(stats)
	if len(film.Cards) != 3 || len(film.Cards[1].Lines) != 2 {
		t.Fatalf("rhythm cards = %+v", film.Cards)
	}
	if film.Cards[1].Lines[0] != "3 days in a row" || film.Cards[1].Lines[1] != "Busiest on Tuesdays" {
		t.Fatalf("rhythm = %v", film.Cards[1].Lines)
	}
}

func TestRenderQuadrantsPreservesCaptionCells(t *testing.T) {
	view := ComputeViewport(40, 15, 0.5)
	frame := make([]RGB, OceanWidth*OceanHeight)
	for i := range frame {
		frame[i] = RGB{120, 80, 20}
	}
	overlay := Overlay{Spans: []OverlaySpan{{Row: view.Top + 1, Start: view.Left + 1, End: view.Left + 3}}}
	out := RenderQuadrants(view, frame, true, overlay)
	if !strings.Contains(out, "[2C") {
		t.Fatalf("covered caption cells were not skipped with cursor-forward: %q", out)
	}
	if strings.Count(out, "\n") != 0 {
		t.Fatalf("unexpected newline in positioned paint: %q", out)
	}
}
