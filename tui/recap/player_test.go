package recap

import (
	bubbletea "charm.land/bubbletea/v2"
	"strings"
	"testing"
	"time"
)

type fakeAudio struct{ enabled, closed bool }

func (f *fakeAudio) SetEnabled(v bool) { f.enabled = v }
func (f *fakeAudio) Close() error      { f.closed = true; return nil }

func TestPlayerLoadsProgressAndReplays(t *testing.T) {
	now := time.Unix(0, 0)
	film := NewFilm(Stats{Prompts: 5, Conversations: 3, Days: map[time.Time]struct{}{time.Unix(0, 0): {}, time.Unix(86400, 0): {}}})
	audio := &fakeAudio{}
	prepared := false
	var reopenedAudio Audio
	p := NewPlayer(film, Options{Width: 80, Height: 24, Animations: true, Clock: func() time.Time { return now }, Prepare: func() PrepMsg {
		return PrepMsg{Film: film, Audio: audio, Reopen: func() Audio { prepared = true; return &fakeAudio{} }}
	}})
	_, _ = p.Update(ProgressMsg{Completed: 1, Total: 2})
	if !p.reading || p.completed != 1 || p.total != 2 {
		t.Fatalf("progress not retained: %+v", p)
	}
	_, _ = p.Update(PrepMsg{Film: film, Audio: audio})
	if p.preparing || !p.loaded || p.reading {
		t.Fatalf("prepare state = %+v", p)
	}
	p.elapsed = film.Seconds
	_, _ = p.Update(recapTickMsg{at: now.Add(time.Duration(film.Seconds*float64(time.Second)) + time.Second)})
	if !p.finished || !p.settling {
		t.Fatalf("finish state = %+v", p)
	}
	_, _ = p.Update(recapTickMsg{at: now.Add(time.Duration(film.Seconds*float64(time.Second)) + 2*time.Second)})
	if p.elapsed <= film.Seconds {
		t.Fatalf("settle did not drift: %v", p.elapsed)
	}
	if p.options.Audio != nil || !audio.closed {
		t.Fatal("audio should close when the film finishes")
	}
	_ = reopenedAudio
	if prepared {
		t.Fatal("audio should not reopen before Enter replay")
	}
}

func TestSettleDriftMatchesRust(t *testing.T) {
	if got := settleDrift(6); got != 3 {
		t.Fatalf("drift=%v", got)
	}
	if got := settleDrift(3); got != 2.25 {
		t.Fatalf("drift=%v", got)
	}
}

func TestPlayerKittyPayloadAndCleanup(t *testing.T) {
	p := NewPlayer(NewFilm(Stats{}), Options{Width: 80, Height: 24, Display: FullscreenKitty})
	_ = p.View()
	payload := p.TakeGraphicsPayload()
	if !strings.Contains(payload, "\x1b_Ga=T") || strings.Contains(p.GraphicsCleanup(), "a=T") {
		t.Fatalf("payload=%q cleanup=%q", payload, p.GraphicsCleanup())
	}
}

func TestPlayerAnimationsOffUsesFixedSceneAndNoEffects(t *testing.T) {
	film := NewFilm(Stats{Prompts: 5, Conversations: 3, Days: map[time.Time]struct{}{time.Unix(0, 0): {}, time.Unix(86400, 0): {}}})
	p := NewPlayer(film, Options{Width: 80, Height: 24, Animations: false})
	p.elapsed = 4.5
	frame := p.currentFrame()
	want := RenderOcean(SceneCurl, 3.5, 0.5)
	if string(frame[0][:]) != string(want[0][:]) {
		t.Fatalf("non-animated frame differs from fixed midpoint: got=%v want=%v", frame[0], want[0])
	}
	p.started = time.Unix(0, 0)
	p.elapsed = film.Seconds
	_, _ = p.Update(recapTickMsg{at: time.Unix(0, 0).Add(time.Duration(film.Seconds*float64(time.Second)) + time.Second)})
	if !p.finished || p.settling {
		t.Fatalf("animations off should finish without settle drift: finished=%v settling=%v", p.finished, p.settling)
	}
}

func TestPlayerShowsMusicPreparationProgress(t *testing.T) {
	p := NewPlayer(NewFilm(Stats{}), Options{Width: 80, Height: 24, Prepare: func() PrepMsg { return PrepMsg{} }})
	_, _ = p.Update(ProgressMsg{Music: true})
	if !p.music || !p.loading().Music {
		t.Fatalf("music progress was ignored: music=%v loading=%+v", p.music, p.loading())
	}
}

func TestPlayerWidthFailureAffectsVisible(t *testing.T) {
	p := NewPlayer(NewFilm(Stats{Prompts: 5, Conversations: 3, Days: map[time.Time]struct{}{time.Unix(0, 0): {}, time.Unix(86400, 0): {}}}), Options{Width: 20, Height: 12})
	p.finished = true
	_ = p.View()
	if p.Visible() {
		t.Fatal("narrow frame should not count as watched")
	}
}

func TestPlayerMeasuredInlineCellRatioWins(t *testing.T) {
	film := NewFilm(Stats{})
	p := NewPlayer(film, Options{Width: 80, Height: 24, Display: FullscreenInline, CellRatio: 0.5})
	if got := p.viewport().Width; got != ComputeViewport(80, 23, 0.5).Width {
		t.Fatalf("measured ratio was replaced: got width=%d", got)
	}
}

func TestPlayerCloseAudioCancelsPreparation(t *testing.T) {
	p := NewPlayer(NewFilm(Stats{}), Options{Prepare: func() PrepMsg { return PrepMsg{} }})
	p.CloseAudio()
	select {
	case <-p.Cancelled():
	default:
		t.Fatal("closing player did not cancel preparation")
	}
}

func TestCaptionMatchesRustSnapshotsAndGap(t *testing.T) {
	film := NewFilm(Stats{
		Prompts: 1234, Conversations: 1, LongestThread: [2]int{40, 1234}, Goals: 100, LongestGoal: 2*86400 + 5*3600,
		Days: map[time.Time]struct{}{time.Unix(0, 0): {}},
		Models: map[string]ModelUsage{
			"first":                            {First: time.Unix(0, 0), Count: 2},
			"my-custom-model-with-a-long-name": {First: time.Unix(86400, 0), Count: 9},
			"later":                            {First: time.Unix(2*86400, 0), Count: 9},
		},
	})
	var card Card
	for _, c := range film.Cards {
		if c.Title == "Your persistence" {
			card = c
		}
	}
	view := ComputeViewport(30, 12, 0.5)
	var overlay Overlay
	if !captionOverlay(&overlay, card, view) {
		t.Fatal("narrow persistence caption should fit")
	}
	if !strings.Contains(string(overlay.Bytes), "Your persistence") {
		t.Fatal("persistence caption missing")
	}
	// Long model names truncate to one heading/name/count line per pair group.
	modelCard := Card{Scene: SceneModel, Title: "Your favorite model", Lines: []string{"my-custom-model-with-a-long-name", "9 prompts", "9 prompts"}}
	modelCard.Title = "Your favorite model"
	modelView := Viewport{Width: 48, Height: 4}
	overlay = Overlay{}
	if !captionOverlay(&overlay, modelCard, modelView) {
		t.Fatal("model caption should fit")
	}
	if !strings.Contains(string(overlay.Bytes), "my-custom-model-with-a-long-name") {
		t.Fatalf("model caption did not truncate: %q", overlay.Bytes)
	}
}

func TestPlayerReplayReopensFinishedAudio(t *testing.T) {
	now := time.Unix(0, 0)
	film := NewFilm(Stats{})
	reopened := false
	audio := &fakeAudio{}
	p := NewPlayer(film, Options{Width: 80, Height: 24, Clock: func() time.Time { return now }, Prepare: func() PrepMsg {
		return PrepMsg{Film: film, Audio: audio, Reopen: func() Audio { reopened = true; return &fakeAudio{} }}
	}})
	_, _ = p.Update(PrepMsg{Film: film, Audio: audio, Reopen: func() Audio { reopened = true; return &fakeAudio{} }})
	p.finished = true
	p.options.Audio = nil
	_, _ = p.Update(bubbletea.KeyPressMsg{Code: bubbletea.KeyEnter})
	if !reopened || p.options.Audio == nil {
		t.Fatalf("replay reopen = %v audio=%v", reopened, p.options.Audio)
	}
}

func TestRawHintFooterShowsFullReplayShortcutAndColors(t *testing.T) {
	got := rawHintFooter(HintReplay, 72, 12)
	for _, want := range []string{"\x1b[12;1H\x1b[2K", "Replay later with ", "\x1b[38;2;255;255;255m/usage", "Enter to replay · Esc to exit"} {
		if !strings.Contains(got, want) {
			t.Fatalf("footer missing %q: %q", want, got)
		}
	}
	if narrow := rawHintFooter(HintReplay, 28, 1); !strings.Contains(narrow, "Enter replay · Esc exit") || strings.Contains(narrow, "Replay later with") {
		t.Fatalf("narrow footer = %q", narrow)
	}
}

func TestPlayerNonAnimatedOpeningStaysAtZero(t *testing.T) {
	film := NewFilm(Stats{})
	p := NewPlayer(film, Options{Width: 80, Height: 24, Animations: false})
	p.elapsed = 2
	got := p.currentFrame()[0]
	want := RenderOcean(SceneOpening, 0, 0)[0]
	if got != want {
		t.Fatalf("non-animated opening = %v want %v", got, want)
	}
}

func TestPlayerVisibleStaysFalseAfterNarrowFrame(t *testing.T) {
	film := NewFilm(Stats{})
	p := NewPlayer(film, Options{Width: 20, Height: 12})
	p.finished = true
	_ = p.View()
	if p.Visible() {
		t.Fatal("narrow frame left visible true")
	}
	p.options.Width = 80
	_ = p.View()
	if p.Visible() {
		t.Fatal("later fit must not restore watched visibility")
	}
}

func TestCaptionEnlargeFallbackDoesNotFit(t *testing.T) {
	card := Card{Scene: SceneColony, Title: strings.Repeat("long ", 100), Lines: []string{strings.Repeat("copy ", 100)}}
	view := Viewport{Width: 28, Height: 2}
	var overlay Overlay
	if captionOverlay(&overlay, card, view) {
		t.Fatal("overflowing caption unexpectedly fit")
	}
	if !strings.Contains(string(overlay.Bytes), "Enlarge window") {
		t.Fatalf("missing enlarge fallback: %q", overlay.Bytes)
	}
}

func TestCaptionPairKeepsCountsVisible(t *testing.T) {
	card := Card{
		Scene: SceneModel,
		Title: "Your favorite model",
		Lines: []string{
			"my-custom-model-with-a-long-name", "9 prompts",
			"Runner-up", "later", "9 prompts",
		},
	}
	view := Viewport{Width: 48, Height: 6}
	var overlay Overlay
	if !captionOverlay(&overlay, card, view) {
		t.Fatal("pair caption should fit after truncation")
	}
	text := string(overlay.Bytes)
	if !strings.Contains(text, "Runner-up") || strings.Count(text, "9 prompts") != 2 {
		t.Fatalf("pair counts were not both retained: %q", text)
	}
}

func TestPlayerSettleKeepsDriftAfterTimerEnds(t *testing.T) {
	film := NewFilm(Stats{})
	now := time.Unix(0, 0)
	p := NewPlayer(film, Options{Width: 80, Height: 24, Animations: true, Clock: func() time.Time { return now }})
	p.finished = true
	p.settling = true
	p.settleStart = now
	_, _ = p.Update(recapTickMsg{at: now.Add(7 * time.Second)})
	if p.settling || p.elapsed != film.Seconds+3 {
		t.Fatalf("settle end = elapsed %v settling %v", p.elapsed, p.settling)
	}
	_, _ = p.Update(recapTickMsg{at: now.Add(8 * time.Second)})
	if p.elapsed != film.Seconds+3 {
		t.Fatalf("settle after end moved to %v", p.elapsed)
	}
}

func TestRawHintFooterMatchesRustLeadingAndShortcutPlacement(t *testing.T) {
	full := rawHintFooter(HintMute, 72, 12)
	if !strings.Contains(full, "\x1b[12;1H\x1b[2K") || !strings.Contains(full, "Esc to cancel · M to mute") {
		t.Fatalf("mute footer = %q", full)
	}
	short := rawHintFooter(HintReplay, 28, 1)
	if !strings.Contains(short, "Enter replay · Esc exit") || strings.Contains(short, "Replay later with /usage") {
		t.Fatalf("short footer = %q", short)
	}
}
