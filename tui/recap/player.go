package recap

import (
	"math"
	"strings"
	"time"

	bubbletea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// Hint is the footer shown while a recap is playing.
type Hint int

const (
	HintCancel Hint = iota
	HintMute
	HintUnmute
	HintReplay
)

type recapTickMsg struct{ at time.Time }

// Audio is the small part of the device layer the player needs. Implementations
// can reuse the repository's miniaudio playback path.
type Audio interface {
	SetEnabled(enabled bool)
	Close() error
}

// Options configures a player. The zero value uses 100ms frames with animation.
type Options struct {
	Width, Height int
	Animations    bool
	NoAltScreen   bool
	Clock         func() time.Time
	Audio         Audio
	// Exit returns the message that ends playback. Hosts embedding Player use
	// this to close the recap without terminating their Bubble Tea program.
	Exit func() bubbletea.Msg
}

// Player is a self-contained Bubble Tea model for the annual recap film.
type Player struct {
	film      Film
	options   Options
	started   time.Time
	elapsed   float64
	finished  bool
	muted     bool
	visible   bool
	showTitle bool
}

// NewPlayer returns a player for film. Width and height are populated by the
// first WindowSizeMsg when left at zero.
func NewPlayer(film Film, options Options) *Player {
	clock := options.Clock
	if clock == nil {
		clock = time.Now
	}
	started := clock()
	options.Clock = clock
	return &Player{film: film, options: options, started: started, visible: true, showTitle: false}
}

func (p *Player) Init() bubbletea.Cmd {
	return p.tick()
}

func (p *Player) tick() bubbletea.Cmd {
	return bubbletea.Tick(100*time.Millisecond, func(at time.Time) bubbletea.Msg {
		return recapTickMsg{at: at}
	})
}

// Update handles resize, playback controls and frame scheduling. Escape,
// Ctrl+C and Enter when the film has ended follow Rust player.rs.
func (p *Player) Update(message bubbletea.Msg) (bubbletea.Model, bubbletea.Cmd) {
	if p == nil {
		return p, bubbletea.Quit
	}
	switch value := message.(type) {
	case bubbletea.WindowSizeMsg:
		p.options.Width = value.Width
		p.options.Height = value.Height
	case recapTickMsg:
		if !p.finished {
			p.elapsed = value.at.Sub(p.started).Seconds()
			if p.elapsed >= 4 {
				p.showTitle = false
			}
			if p.elapsed >= p.film.Seconds {
				p.elapsed = p.film.Seconds
				p.finished = true
				p.visible = true
			}
			return p, p.tick()
		}
		return p, p.tick()
	case bubbletea.KeyPressMsg:
		key := value.Key()
		if key.Code == bubbletea.KeyEscape || key.Code == 'c' && key.Mod&bubbletea.ModCtrl != 0 {
			if p.options.Exit != nil {
				return p, func() bubbletea.Msg { return p.options.Exit() }
			}
			return p, bubbletea.Quit
		}
		if key.Code == 'm' || key.Code == 'M' {
			if p.options.Audio != nil {
				p.muted = !p.muted
				p.options.Audio.SetEnabled(!p.muted)
			}
			return p, nil
		}
		if p.finished && key.Code == bubbletea.KeyEnter {
			p.elapsed = 0
			p.finished = false
			p.started = p.options.Clock()
			p.visible = true
			p.showTitle = false
		}
	}
	return p, nil
}

// View returns an alternate-screen view unless the caller disabled it.
func (p *Player) View() bubbletea.View {
	view := bubbletea.NewView(p.render())
	view.AltScreen = !p.options.NoAltScreen
	return view
}

// Elapsed reports the deterministic film clock used by the renderer.
func (p *Player) Elapsed() float64 { return p.elapsed }
func (p *Player) Finished() bool   { return p.finished }
func (p *Player) Muted() bool      { return p.muted }
func (p *Player) Visible() bool    { return p.visible }

// CardAt returns the active card index, or -1 before the first card/film end.
func (p *Player) CardAt() int {
	return CardAt(p.film, p.elapsed)
}

// CardAt mirrors Rust's partition_point on card.start.
func CardAt(film Film, seconds float64) int {
	if seconds < 0 || len(film.Cards) == 0 {
		return -1
	}
	index := -1
	for i, card := range film.Cards {
		if card.Start <= seconds {
			index = i
		} else {
			break
		}
	}
	if seconds >= film.Seconds {
		index = len(film.Cards) - 1
	}
	return index
}

func (p *Player) hint() Hint {
	if p.finished {
		return HintReplay
	}
	if p.options.Audio == nil {
		return HintCancel
	}
	if p.muted {
		return HintUnmute
	}
	return HintMute
}

// HintText returns the Rust footer text for the available controls.
func HintText(hint Hint, columns int) string {
	switch hint {
	case HintReplay:
		if columns < 30 {
			return "Enter replay · Esc exit"
		}
		return "Enter to replay · Esc to exit"
	case HintMute:
		return "Esc to cancel · M to mute"
	case HintUnmute:
		return "Esc to cancel · M to unmute"
	default:
		return "Esc to cancel"
	}
}

func (p *Player) render() string {
	width, height := p.options.Width, p.options.Height
	if width <= 0 {
		width = 80
	}
	if height <= 0 {
		height = 24
	}
	if height < 2 {
		return HintText(p.hint(), width)
	}
	view := ComputeViewport(width, height-1, 0.5)
	fits := view.Width >= 28 && view.Height >= 9
	var overlay Overlay
	if p.showTitle && !p.finished {
		overlay = titleOverlay(view)
	} else if p.finished {
		overlay = captionOverlay(p.film.Cards[len(p.film.Cards)-1], view)
	} else if p.elapsed >= 4 && p.CardAt() >= 0 {
		overlay = captionOverlay(p.film.Cards[p.CardAt()], view)
	}
	hint := p.hint()
	lines := make([]string, height-1)
	if !fits {
		if p.finished || p.elapsed >= 4 {
			for i := range lines {
				if i == len(lines)/2 {
					lines[i] = "Enlarge window"
				}
			}
		} else {
			title := "Codex Recap"
			if p.elapsed >= 4 {
				title = "Collecting stats for 2026"
			}
			if len(lines) > 2 {
				lines[len(lines)/2-1] = title
			}
		}
	} else {
		scene := SceneOpening
		local := p.elapsed
		progress := 0.0
		if p.elapsed >= 4 && p.CardAt() >= 0 {
			card := p.film.Cards[p.CardAt()]
			scene, local = card.Scene, p.elapsed-card.Start
			if card.Seconds > 0 {
				progress = local / card.Seconds
			}
			if p.finished {
				local = card.Seconds
				progress = 1
			}
		}
		frame := RenderOcean(scene, local, math.Max(0, math.Min(1, progress)))
		fade := 1.0
		if p.elapsed >= 4 && !p.finished {
			cardStart := p.film.Cards[p.CardAt()].Start
			sceneLocal := p.elapsed - cardStart
			fade = math.Max(0, math.Min(1, sceneLocal/0.55))
		}
		if fade < 1 {
			for index := range frame {
				frame[index] = RGB{uint8(float64(frame[index][0]) * fade), uint8(float64(frame[index][1]) * fade), uint8(float64(frame[index][2]) * fade)}
			}
		}
		lines = quadrantLines(view, frame, true, overlay, width)
	}
	footer := HintText(hint, width)
	if p.finished && width >= 50 {
		prefix := "Replay later with /usage"
		padding := width - ansi.StringWidth(prefix)
		if padding < 0 {
			padding = 0
		}
		footer = prefix + strings.Repeat(" ", padding)
	} else {
		footer = truncateDisplay(footer, max(width-2, 0))
	}
	lines = append(lines, "  "+strings.TrimRight(footer, " "))
	return strings.Join(lines, "\n")
}

func truncateDisplay(text string, width int) string {
	if width <= 0 {
		return ""
	}
	if ansi.StringWidth(text) <= width {
		return text
	}
	var result strings.Builder
	used := 0
	for _, r := range text {
		runes := []rune{r}
		step := ansi.StringWidth(string(runes))
		if used+step > width {
			break
		}
		result.WriteRune(r)
		used += step
	}
	return result.String()
}

func titleOverlay(view Viewport) Overlay {
	var overlay Overlay
	title := "Codex Recap"
	x := view.Left + max(view.Width-ansi.StringWidth(title), 0)/2
	y := view.Top + max(view.Height/2, 1)
	overlay.Line(x, y, "1;38;2;250;239;211", title, ansi.StringWidth(title))
	return overlay
}

func captionOverlay(card Card, view Viewport) Overlay {
	var overlay Overlay
	width := view.Width * 48 / 100
	switch card.Scene {
	case SceneOpening, SceneFarewell:
	case SceneModel:
		if width < 19 {
			width = 19
		}
	default:
		if width < 18 {
			width = 18
		}
	}
	x := view.Left + view.Width/16 + 1
	labels := append([]string{card.Title}, card.Lines...)
	var lines []struct {
		group int
		text  string
	}
	for group, label := range labels {
		for _, line := range wrapText(label, width) {
			lines = append(lines, struct {
				group int
				text  string
			}{group, line})
		}
	}
	if len(lines) > view.Height {
		lines = lines[:view.Height]
	}
	y := view.Top + max(view.Height-(len(lines)+1), 0)/2 + 1
	for index, line := range lines {
		if index == 0 && ansi.StringWidth(line.text) > width {
			continue
		}
		color := "1;38;2;250;239;211"
		if index == 0 {
			color = "1;38;2;234;176;109"
		} else if card.Scene == SceneModel && line.group%3 == 2 {
			color = "38;2;202;225;218"
		}
		overlay.Line(x, y+index, color, line.text, ansi.StringWidth(line.text))
	}
	return overlay
}

func wrapText(text string, width int) []string {
	if width < 1 {
		return []string{text}
	}
	words := strings.Fields(text)
	if len(words) == 0 {
		return []string{""}
	}
	var lines []string
	current := words[0]
	for _, word := range words[1:] {
		candidate := current + " " + word
		if ansi.StringWidth(candidate) <= width {
			current = candidate
			continue
		}
		lines = append(lines, current)
		current = word
	}
	return append(lines, current)
}

// quadrantLines renders the same quadrant selection without absolute cursor
// motion, so Bubble Tea can diff complete fullscreen frames safely.
func quadrantLines(view Viewport, frame []RGB, darkGaps bool, overlay Overlay, screenWidth int) []string {
	lines := make([]string, view.Top+view.Height)
	for row := 0; row < view.Height; row++ {
		span, covered := overlay.span(view.Top + row + 1)
		var line strings.Builder
		line.WriteString(strings.Repeat(" ", view.Left))
		foreground := [3]int{-1, -1, -1}
		background := [3]int{-1, -1, -1}
		for column := 0; column < view.Width; column++ {
			x := view.Left + column + 1
			if covered && x == span.Start {
				line.WriteString("\x1b[0;")
				line.WriteString(span.Color)
				line.WriteString(";48;2;3;10;24m")
				line.WriteString(span.Text)
				line.WriteString("\x1b[0m")
				foreground = [3]int{-1, -1, -1}
				background = [3]int{-1, -1, -1}
				column += max(span.End-span.Start-1, 0)
				continue
			}
			if covered && x >= span.Start && x < span.End {
				continue
			}
			var colors [4]RGB
			for i := range colors {
				colors[i] = averagePixel(frame, column*2+(i&1), row*2+(i>>1), view.Width*2, view.Height*2)
			}
			mask, ink, paper := quadrant(colors)
			invert := false
			if darkGaps {
				invert = mask != 0 && lightness(paper) > lightness(ink)
			} else {
				invert = mask&4 != 0 && lightness(ink) > lightness(paper)
			}
			if invert {
				mask ^= 15
				ink, paper = paper, ink
			}
			if mask != 0 && foreground != [3]int{int(ink[0]), int(ink[1]), int(ink[2])} {
				line.WriteString("\x1b[38;2;")
				writeRGB(&line, ink)
				line.WriteByte('m')
				foreground = [3]int{int(ink[0]), int(ink[1]), int(ink[2])}
			}
			if background != [3]int{int(paper[0]), int(paper[1]), int(paper[2])} {
				line.WriteString("\x1b[48;2;")
				writeRGB(&line, paper)
				line.WriteByte('m')
				background = [3]int{int(paper[0]), int(paper[1]), int(paper[2])}
			}
			line.WriteString(quadrantGlyphs[mask])
		}
		if remainder := screenWidth - view.Left - view.Width; remainder > 0 {
			line.WriteString(strings.Repeat(" ", remainder))
		}
		lines[view.Top+row] = line.String()
	}
	return lines
}

func writeRGB(builder *strings.Builder, color RGB) {
	for i, channel := range color {
		if i > 0 {
			builder.WriteByte(';')
		}
		builder.WriteString(uintString(int(channel)))
	}
}

func uintString(value int) string {
	if value == 0 {
		return "0"
	}
	var buf [20]byte
	position := len(buf)
	for value > 0 {
		position--
		buf[position] = byte('0' + value%10)
		value /= 10
	}
	return string(buf[position:])
}
