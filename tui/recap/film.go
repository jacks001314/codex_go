// Package recap implements the local year-in-review film and its terminal renderer.
package recap

import (
	"fmt"
	"sort"
	"strings"
	"time"

	tuistatus "codex_go/tui/status"
)

// Scene identifies the ocean painting behind a caption card. Values match the
// scenes produced by Rust's recap/film.rs in the same order.
type Scene int

const (
	SceneOpening Scene = iota
	SceneRays
	SceneBells
	SceneModel
	SceneColony
	SceneCurl
	SceneFarewell
)

// ModelUsage records the first observed use and prompt count for a model.
type ModelUsage struct {
	First time.Time
	Count int
}

// Stats is the aggregate input to the film. It intentionally contains no
// transcript text: only the numeric facts needed by Recap reach playback.
type Stats struct {
	Prompts       int
	Conversations int
	Days          map[time.Time]struct{}
	LongestThread [2]int
	Models        map[string]ModelUsage
	Weekdays      [7]int
	Goals         int
	LongestGoal   int64
	Images        int
	Tools         int
	Agents        int
	Tokens        int64
}

// Eligible reports whether there is enough local history to offer a recap.
func (s Stats) Eligible() bool {
	return s.Prompts >= 5 && s.Conversations >= 3 && len(s.Days) >= 2
}

// Streak returns the longest run of consecutive active calendar days.
func (s Stats) Streak() int {
	if len(s.Days) == 0 {
		return 0
	}
	days := make([]time.Time, 0, len(s.Days))
	for day := range s.Days {
		days = append(days, dateOnly(day))
	}
	sort.Slice(days, func(i, j int) bool { return days[i].Before(days[j]) })
	best, current := 0, 0
	var previous time.Time
	for _, day := range days {
		if !previous.IsZero() && previous.AddDate(0, 0, 1).Equal(day) {
			current++
		} else {
			current = 1
		}
		if current > best {
			best = current
		}
		previous = day
	}
	return best
}

func dateOnly(value time.Time) time.Time {
	year, month, day := value.Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// Card is one caption scene in the film.
type Card struct {
	Scene   Scene
	Title   string
	Lines   []string
	Start   float64
	Seconds float64
}

// Film is the ordered list of cards plus the cues used to synchronize music.
type Film struct {
	Cards   []Card
	Seconds float64
	Cues    [5]float64
}

func quantity(count int, unit string) string {
	value := fmt.Sprintf("%d", count)
	offset := len(value)
	for offset > 3 {
		offset -= 3
		value = value[:offset] + "," + value[offset:]
	}
	if count != 1 {
		unit += "s"
	}
	return fmt.Sprintf("%s %s", value, unit)
}

func goalTime(seconds int64) string {
	minutes := seconds / 60
	hours := minutes / 60
	var a string
	var bCount int
	var bUnit string
	switch {
	case hours >= 24:
		a = quantity(int(hours/24), "day")
		bCount = int(hours % 24)
		bUnit = "hour"
	case hours > 0:
		a = quantity(int(hours), "hour")
		bCount = int(minutes % 60)
		bUnit = "minute"
	case minutes > 0:
		return quantity(int(minutes), "minute")
	default:
		return "under a minute"
	}
	if bCount == 0 {
		return a
	}
	return fmt.Sprintf("%s and %s", a, quantity(bCount, bUnit))
}

func (f *Film) add(scene Scene, seconds float64, title string, lines []string) {
	if len(lines) == 0 {
		return
	}
	if len(f.Cards) > 0 {
		previous := f.Cards[len(f.Cards)-1].Scene
		if (previous == SceneColony && scene == SceneColony) || (previous == SceneModel && scene == SceneBells) {
			scene = SceneRays
		}
	}
	f.Cards = append(f.Cards, Card{
		Scene:   scene,
		Title:   title,
		Lines:   append([]string(nil), lines...),
		Start:   f.Seconds,
		Seconds: seconds,
	})
	f.Seconds += seconds
}

// NewFilm builds the same card order, caption text, durations and cue anchors
// as Rust recap::film::Film::new.
func NewFilm(stats Stats) Film {
	var film Film
	film.add(SceneCurl, 7, "Your year", []string{
		quantity(stats.Prompts, "prompt"),
		quantity(stats.Conversations, "conversation"),
		quantity(len(stats.Days), "active day"),
	})

	var rhythm []string
	if streak := stats.Streak(); streak > 1 {
		rhythm = append(rhythm, fmt.Sprintf("%s in a row", quantity(streak, "day")))
	}
	weekdayNames := [...]string{"Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"}
	maxWeekday := 0
	for _, count := range stats.Weekdays {
		if count > maxWeekday {
			maxWeekday = count
		}
	}
	if maxWeekday > 0 {
		ties := 0
		index := -1
		for i, count := range stats.Weekdays {
			if count == maxWeekday {
				ties++
				index = i
			}
		}
		if ties == 1 {
			rhythm = append(rhythm, fmt.Sprintf("Busiest on %ss", weekdayNames[index]))
		}
	}
	film.add(SceneColony, 6, "Your rhythm", rhythm)
	film.Cues[1] = film.Seconds

	type modelRank struct {
		count int
		first time.Time
		name  string
	}
	models := make([]modelRank, 0, len(stats.Models))
	for name, usage := range stats.Models {
		filtered := asciiGraphic(name, -1)
		if filtered == "" {
			continue
		}
		models = append(models, modelRank{count: usage.Count, first: usage.First, name: name})
	}
	sort.Slice(models, func(i, j int) bool {
		left, right := models[i], models[j]
		if left.count != right.count {
			return left.count > right.count
		}
		if !left.first.Equal(right.first) {
			return left.first.Before(right.first)
		}
		return left.name < right.name
	})
	var highlights []string
	if len(models) > 2 {
		models = models[:2]
	}
	for _, model := range models {
		if len(highlights) > 0 {
			highlights = append(highlights, "Runner-up")
		}
		highlights = append(highlights, asciiGraphic(model.name, 60))
		highlights = append(highlights, quantity(model.count, "prompt"))
	}
	film.add(SceneModel, 6, "Your favorite model", highlights)

	var work []string
	if stats.Tokens > 0 {
		unit := "tokens"
		if stats.Tokens == 1 {
			unit = "token"
		}
		value := strings.Replace(tuistatus.FormatTokensCompact(stats.Tokens), "M", " million", 1)
		value = strings.Replace(value, "B", " billion", 1)
		value = strings.Replace(value, "T", " trillion", 1)
		work = append(work, fmt.Sprintf("%s %s", value, unit))
	}
	if stats.Tools > 0 {
		work = append(work, quantity(stats.Tools, "tool call"))
	}
	if stats.Agents > 0 {
		work = append(work, quantity(stats.Agents, "subagent"))
	}
	film.add(SceneRays, 8, "Your work", work)
	film.Cues[2] = film.Seconds

	if stats.Images > 0 {
		film.add(SceneBells, 6, "Your creativity", []string{
			fmt.Sprintf("%s generated", quantity(stats.Images, "image")),
		})
	}

	var persistence []string
	if stats.LongestThread[0] > 1 {
		persistence = append(persistence, fmt.Sprintf(
			"One conversation spanned %s and %s",
			quantity(stats.LongestThread[0], "active day"),
			quantity(stats.LongestThread[1], "prompt"),
		))
	}
	if stats.Goals > 0 {
		persistence = append(persistence, fmt.Sprintf("%s completed", quantity(stats.Goals, "goal")))
	}
	if stats.LongestGoal > 0 {
		persistence = append(persistence, "Longest completed goal: "+goalTime(stats.LongestGoal))
	}
	film.add(SceneColony, 9, "Your persistence", persistence)
	film.Cues[3] = film.Seconds

	film.add(SceneFarewell, 6, "Thanks for building with me.", []string{"Here’s to what you make next."})
	film.Cues[4] = film.Seconds

	continuous := true
	for i := 1; i < len(film.Cues); i++ {
		if film.Cues[i-1] >= film.Cues[i] {
			continuous = false
			break
		}
	}
	if !continuous {
		proportions := [...]float64{0, 0.315, 0.6075, 0.8175, 1}
		for i, proportion := range proportions {
			film.Cues[i] = proportion * film.Seconds
		}
	}
	return film
}

func asciiGraphic(value string, limit int) string {
	var result strings.Builder
	for _, r := range value {
		if r > 0x20 && r <= 0x7e {
			result.WriteRune(r)
			if limit > 0 && result.Len() >= limit {
				break
			}
		}
	}
	return result.String()
}
