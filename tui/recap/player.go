package recap

import (
	"math"
	"strings"
	"time"

	bubbletea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/rivo/uniseg"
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

// prepMsg delivers the result of preparing local history and audio. It is
// intentionally separate from the animation clock so slow writes cannot block it.
type PrepMsg struct {
	Film        Film
	Stats       Stats
	Audio       Audio
	Reopen      func() Audio
	Unavailable string
	Err         error
}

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
	Display       FullscreenGraphics
	CellRatio     float64
	Prepare       func() PrepMsg
	// Progress receives collection progress updates while Prepare is running.
	Progress <-chan ProgressMsg
	// Exit returns the message that ends playback. Hosts embedding Player use
	// this to close the recap without terminating their Bubble Tea program.
	Exit func() bubbletea.Msg
}

// Player is a self-contained Bubble Tea model for the annual recap film.
type Player struct {
	film          Film
	options       Options
	started       time.Time
	elapsed       float64
	preparing     bool
	loaded        bool
	reading       bool
	completed     int
	total         int
	prepStarted   time.Time
	finished      bool
	muted         bool
	visible       bool
	settleStart   time.Time
	settling      bool
	pendingRaw    string
	reopenAudio   func() Audio
	music         bool
	unavailable   string
	prepareFailed bool
	closed        bool
	closedSignal  chan struct{}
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
	return &Player{film: film, options: options, started: started, visible: true, preparing: options.Prepare != nil, prepStarted: started, closedSignal: make(chan struct{})}
}

func (p *Player) Init() bubbletea.Cmd {
	commands := []bubbletea.Cmd{p.tick()}
	if p.options.Progress != nil {
		progress := p.options.Progress
		commands = append(commands, func() bubbletea.Msg {
			value, ok := <-progress
			if !ok {
				return nil
			}
			return value
		})
	}
	if p.options.Prepare != nil {
		prepared := p.options.Prepare
		commands = append(commands, func() bubbletea.Msg { return prepared() })
	}
	return bubbletea.Batch(commands...)
}

// ProgressMsg updates the collecting phase without blocking the animation tick.
type ProgressMsg struct {
	Completed, Total int
	Music            bool
}

func (p *Player) tick() bubbletea.Cmd {
	return bubbletea.Tick(100*time.Millisecond, func(at time.Time) bubbletea.Msg {
		return recapTickMsg{at: at}
	})
}

func (p *Player) loading() Loading {
	if p.options.Prepare == nil {
		return Loading{}
	}
	if p.music || p.loaded {
		return Loading{Music: true}
	}
	return Loading{Reading: p.reading, Completed: p.completed, Total: p.total}
}

func (p *Player) currentFrame() []RGB {
	scene := SceneOpening
	local := p.elapsed
	progress := 0.0
	if p.elapsed >= 4 && !(p.preparing && !p.loaded) && p.CardAt() >= 0 {
		card := p.film.Cards[p.CardAt()]
		scene, local = card.Scene, p.elapsed-card.Start
		if p.options.Animations {
			if card.Seconds > 0 {
				progress = local / card.Seconds
			}
		} else {
			local = card.Seconds / 2
			progress = 0.5
		}
	}
	if p.elapsed < 4 {
		local = 0
		progress = 0
		if p.options.Animations {
			local = p.elapsed
		}
	}
	frame := RenderOcean(scene, local, progress)
	if p.options.Animations && p.elapsed >= 4 && !p.finished && !(p.preparing && !p.loaded) {
		index := p.CardAt()
		if index >= 0 {
			card := p.film.Cards[index]
			sceneLocal := p.elapsed - card.Start
			if sceneLocal < 0.72 {
				mix := float32(sceneLocal / 0.72)
				var previous []RGB
				if index == 0 {
					previous = RenderOcean(SceneOpening, p.elapsed, 0)
				} else {
					prev := p.film.Cards[index-1]
					previous = RenderOcean(prev.Scene, prev.Seconds+sceneLocal, 1)
				}
				for i := range frame {
					for channel := range frame[i] {
						frame[i][channel] = uint8(float32(frame[i][channel])*mix + float32(previous[i][channel])*(1-mix))
					}
				}
			}
		}
	}
	return frame
}

// Update handles resize, playback controls and frame scheduling. Escape,
// Ctrl+C and Enter when the film has ended follow Rust player.rs.
func (p *Player) Update(message bubbletea.Msg) (bubbletea.Model, bubbletea.Cmd) {
	if p == nil {
		return p, bubbletea.Quit
	}
	switch value := message.(type) {
	case ProgressMsg:
		if p.preparing && !p.loaded && (value.Total > 0 || value.Music) {
			if value.Music {
				p.music = true
			} else {
				p.reading = true
				p.completed = max(0, min(value.Completed, value.Total))
				p.total = value.Total
			}
			if p.options.Progress != nil {
				progress := p.options.Progress
				return p, func() bubbletea.Msg {
					next, ok := <-progress
					if !ok {
						return nil
					}
					return next
				}
			}
		}
	case PrepMsg:
		p.preparing = false
		p.loaded = value.Err == nil
		p.reading = false
		if value.Err != nil || value.Unavailable != "" {
			p.visible = false
			p.unavailable = value.Unavailable
			p.prepareFailed = value.Err != nil
			p.markClosed()
			if p.options.Exit != nil {
				exit := p.options.Exit
				return p, func() bubbletea.Msg { return exit() }
			}
			return p, bubbletea.Quit
		}
		if p.elapsed > 4 {
			p.started = p.options.Clock().Add(-time.Duration(4 * float64(time.Second)))
			p.elapsed = 4
		}
		if value.Err == nil && value.Film.Seconds > 0 {
			p.film = value.Film
		}
		if value.Audio != nil {
			p.options.Audio = value.Audio
		}
		if value.Reopen != nil {
			p.reopenAudio = value.Reopen
		}
	case bubbletea.WindowSizeMsg:
		p.options.Width = value.Width
		p.options.Height = value.Height
	case recapTickMsg:
		if !p.finished {
			p.elapsed = value.at.Sub(p.started).Seconds()
			if p.preparing && !p.loaded && p.elapsed >= 4 {
				p.elapsed = 4
				return p, p.tick()
			}
			if p.elapsed >= p.film.Seconds && (!p.preparing || p.loaded) {
				p.elapsed = p.film.Seconds
				p.finished = true
				p.closePlaybackAudio()
				p.settling = p.options.Animations
				p.settleStart = value.at
			}
			return p, p.tick()
		}
		if p.settling {
			settleElapsed := value.at.Sub(p.settleStart).Seconds()
			if settleElapsed >= 6 {
				settleElapsed = 6
				p.settling = false
			}
			p.elapsed = p.film.Seconds + settleDrift(settleElapsed)
		}
		return p, p.tick()
	case bubbletea.KeyPressMsg:
		key := value.Key()
		if key.Code == bubbletea.KeyEscape || key.Code == 'c' && key.Mod&bubbletea.ModCtrl != 0 {
			p.markClosed()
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
			p.closed = false
			p.closedSignal = make(chan struct{})
			p.started = p.options.Clock()
			p.settling = false
			if p.options.Audio == nil && p.reopenAudio != nil {
				p.options.Audio = p.reopenAudio()
			}
			if p.options.Audio != nil {
				p.options.Audio.SetEnabled(!p.muted)
			}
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

// TakeGraphicsPayload returns the image and overlay bytes accumulated by the
// latest View. The TUI output writer sends them after Bubble Tea's text frame,
// keeping protocol control sequences out of its cell buffer.
func (p *Player) TakeGraphicsPayload() string {
	if p == nil {
		return ""
	}
	payload := p.pendingRaw
	p.pendingRaw = ""
	return payload
}

func (p *Player) GraphicsCleanup() string {
	if p == nil {
		return ""
	}
	display := p.options.Display
	if display == FullscreenCanonical {
		display = FullscreenQuadrantsWithDarkGaps
	}
	if display == FullscreenKitty {
		return KittyDeleteCommand()
	}
	return ""
}

// Elapsed reports the deterministic film clock used by the renderer.
func (p *Player) Elapsed() float64 { return p.elapsed }
func (p *Player) Finished() bool   { return p.finished }
func (p *Player) Muted() bool      { return p.muted }
func (p *Player) Visible() bool    { return p.visible }
func (p *Player) Unavailable() string {
	if p == nil {
		return ""
	}
	return p.unavailable
}
func (p *Player) PreparationFailed() bool { return p != nil && p.prepareFailed }

// CancelPreparation unblocks a host Prepare callback as soon as the player is
// closed, so a late audio device is not opened after the user has exited.
func (p *Player) Cancelled() <-chan struct{} {
	if p == nil || p.closedSignal == nil {
		return nil
	}
	return p.closedSignal
}

func (p *Player) markClosed() {
	if p != nil && !p.closed {
		p.closed = true
		if p.closedSignal != nil {
			close(p.closedSignal)
		}
	}
}

// Cancel marks this player closed so an in-flight preparation can stop.
func (p *Player) Cancel() { p.markClosed() }

// CloseAudio releases an audio device when playback is cancelled.
func (p *Player) CloseAudio() {
	p.markClosed()
	if p.options.Audio != nil {
		_ = p.options.Audio.Close()
		p.options.Audio = nil
	}
}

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

func (p *Player) closePlaybackAudio() {
	if p.options.Audio != nil {
		_ = p.options.Audio.Close()
		p.options.Audio = nil
	}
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

// Loading renders the title, collection progress, and music preparation state.
type Loading struct {
	Reading   bool
	Completed int
	Total     int
	Music     bool
}

const busySeconds = 10.0

func loadingOverlay(view Viewport, state Loading, elapsed float64) Overlay {
	var overlay Overlay
	gap := 0
	if view.Height >= 7 {
		gap = 1
	}
	margin := max(view.Width/16, 2)
	x := view.Left + 1 + margin
	top := view.Top + 1 + max(view.Height-(3+gap*2), 0)/2
	if elapsed < 4 {
		overlay.Line(x, top, "1;38;2;234;176;109", "2026", 4)
		overlay.Line(x, top+1+gap, "1;38;2;250;239;211", "Codex Recap", 11)
		subtitle := "Based on sessions saved on this device."
		lines := wrapText(subtitle, max(view.Width-2*margin, 1))
		row := top + 2 + 2*gap
		for index, line := range lines {
			if row+index <= view.Top+view.Height {
				overlay.Line(x, row+index, "38;2;155;187;187", line, ansi.StringWidth(line))
			}
		}
		return overlay
	}
	title := "Collecting stats for 2026"
	if state.Music {
		title = "Preparing music"
	}
	overlay.Line(x, top, "1;38;2;234;176;109", title, ansi.StringWidth(title))
	row := top + 1 + gap
	if state.Reading && state.Total > 0 {
		width := max(14, min(view.Width/2, 40))
		filled := width * state.Completed / state.Total
		percent := 100 * state.Completed / state.Total
		bar := strings.Repeat("█", filled) + "\x1b[38;2;199;228;226m" +
			strings.Repeat("█", width-filled) + "\x1b[38;2;143;218;211m " + itoa(percent) + "%"
		overlay.Line(x, row, "38;2;64;175;173", bar, width+1+ansi.StringWidth(itoa(percent))+1)
		row += 1 + gap
	}
	message := "You’ve been busy! Still counting…"
	if elapsed >= busySeconds && !state.Music && view.Height >= 8 && x+ansi.StringWidth(message) <= view.Left+view.Width+1 {
		overlay.Line(x, row, "38;2;199;228;226", message, ansi.StringWidth(message))
	}
	return overlay
}

func (p *Player) viewport() Viewport {
	width, height := p.options.Width, p.options.Height
	if width <= 0 {
		width = 80
	}
	if height <= 0 {
		height = 24
	}
	if height < 2 {
		height = 2
	}
	cellRatio := p.options.CellRatio
	if cellRatio < 0.25 || cellRatio > 1 {
		if p.options.Display == FullscreenInline {
			cellRatio = 7.0 / 17.0
		} else {
			cellRatio = 0.5
		}
	}
	return ComputeViewport(width, height-1, cellRatio)
}

func (p *Player) render() string {
	if p == nil || len(p.film.Cards) == 0 {
		return ""
	}
	p.pendingRaw = ""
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
	view := p.viewport()
	fits := view.Width >= 28 && view.Height >= 9
	var overlay Overlay
	if !fits {
		if p.elapsed < 4 && !p.finished {
			overlay = loadingOverlay(Viewport{Width: width, Height: height - 1}, p.loading(), p.elapsed)
		}
	} else if p.elapsed < 4 && !p.finished {
		overlay = loadingOverlay(view, p.loading(), p.elapsed)
	} else if p.elapsed >= 4 && p.preparing && !p.loaded {
		overlay = loadingOverlay(view, p.loading(), p.elapsed)
	} else {
		var card Card
		if p.finished {
			card = p.film.Cards[len(p.film.Cards)-1]
		} else if p.elapsed >= 4 && p.CardAt() >= 0 {
			card = p.film.Cards[p.CardAt()]
		}
		if card.Seconds > 0 {
			fits = captionOverlay(&overlay, card, view)
		}
	}
	hint := p.hint()
	lines := make([]string, height-1)
	if !fits {
		if p.finished || p.elapsed >= 4 {
			lines[len(lines)/2] = "Enlarge window"
		}
	} else {
		frame := p.currentFrame()
		display := p.options.Display
		if display == FullscreenCanonical {
			display = FullscreenQuadrantsWithDarkGaps
		}
		if display == FullscreenQuadrants || display == FullscreenQuadrantsWithDarkGaps {
			blossom := float32(0)
			if p.CardAt() >= 0 {
				active := p.film.Cards[p.CardAt()]
				if active.Scene == SceneFarewell {
					blossom = blossomOpacityAt(p.elapsed - active.Start)
				}
			}
			lines = quadrantLines(view, frame, display == FullscreenQuadrantsWithDarkGaps, overlay, width, blossom)
		} else {
			farewell := 0.0
			if p.CardAt() >= 0 && p.film.Cards[p.CardAt()].Scene == SceneFarewell {
				farewell = math.Max(0, p.elapsed-p.film.Cards[p.CardAt()].Start)
			}
			payload, err := RenderFrameWithBlossom(display, view, frame, overlay, farewell)
			if err != nil {
				lines = []string{"Could not render recap"}
			} else {
				p.pendingRaw = payload
			}
		}
	}
	p.draw(fits)
	footer := rawHintFooter(hint, width, height)
	if p.pendingRaw != "" {
		p.pendingRaw += footer
	}
	lines = append(lines, "  "+strings.TrimRight(HintText(hint, width), " "))
	return strings.Join(lines, "\n")
}

// draw mirrors Terminal::draw's fit result. Keeping this on the player makes
// every rendered frame participate in the watched-state decision.
func (p *Player) draw(fits bool) {
	p.visible = p.visible && fits
}

func rawHintFooter(hint Hint, cols, rows int) string {
	if rows < 1 {
		return ""
	}
	const later = "Replay later with "
	const command = "/usage"
	const unmute = "Esc to cancel · M to unmute"
	text := HintText(hint, cols)
	width := ansi.StringWidth(text)
	if hint == HintMute {
		width = ansi.StringWidth(unmute)
	}
	x := max(cols-width, 1)
	var output strings.Builder
	output.WriteString("\x1b[0;38;2;155;187;187;48;2;3;10;24m\x1b[")
	output.WriteString(itoa(rows))
	output.WriteString(";1H\x1b[2K\x1b[")
	output.WriteString(itoa(rows))
	output.WriteByte(';')
	output.WriteString(itoa(x))
	output.WriteByte('H')
	output.WriteString(text)
	if hint == HintReplay && x >= len(later)+len(command)+4 {
		output.WriteString("\x1b[")
		output.WriteString(itoa(rows))
		output.WriteString(";2H")
		output.WriteString(later)
		output.WriteString("\x1b[38;2;255;255;255m")
		output.WriteString(command)
	}
	return output.String()
}

func blossomOpacityAt(seconds float64) float32 {
	t := math.Max(0, math.Min(1, (seconds-0.72)/2))
	return float32(t * t * (3 - 2*t))
}

func settleDrift(seconds float64) float64 {
	if seconds < 0 {
		seconds = 0
	}
	if seconds > 6 {
		seconds = 6
	}
	return seconds * (1 - 0.5*seconds/6)
}

type captionLine struct {
	group int
	text  string
}

func wrapCaption(labels []string, width int) []captionLine {
	var lines []captionLine
	for group, label := range labels {
		for _, line := range wrapText(label, width) {
			lines = append(lines, captionLine{group: group, text: line})
		}
	}
	return lines
}

func captionOverlay(target *Overlay, card Card, view Viewport) bool {
	var local Overlay
	width := view.Width * 48 / 100
	switch card.Scene {
	case SceneOpening, SceneFarewell:
	case SceneModel:
		width = max(width, 19)
	default:
		width = max(width, 18)
	}
	x := view.Left + view.Width/16 + 1
	labels := []string{card.Title}
	labels = append(labels, card.Lines...)
	lines := wrapCaption(labels, width)
	pair := card.Scene == SceneModel && len(card.Lines) > 2
	if len(lines) > view.Height {
		if pair {
			lines = lines[:0]
			for group, label := range labels {
				lines = append(lines, captionLine{group: group, text: truncateText(label, width)})
			}
		} else {
			lines = wrapCaption(labels, max(view.Width-2*(view.Width/16), 1))
		}
	}
	if len(lines) > view.Height {
		local.Bytes = append(local.Bytes, []byte("\x1b[HEnlarge window")...)
		if target != nil {
			*target = local
		}
		return false
	}
	y := view.Top + max(view.Height-(len(lines)+1), 0)/2 + 1
	gap := len(lines) < view.Height
	gapBefore := 1
	if pair {
		gapBefore = 3
	}
	for _, line := range lines {
		if gap && line.group == gapBefore {
			y++
			gap = false
		}
		group := line.group
		if pair {
			group %= 3
		}
		color := "38;2;202;225;218"
		switch group {
		case 0:
			color = "1;38;2;234;176;109"
		case 1:
			color = "1;38;2;250;239;211"
		}
		local.Line(x, y, color, line.text, ansi.StringWidth(line.text))
		y++
	}
	if target != nil {
		*target = local
	}
	return true
}

func truncateText(text string, maxGraphemes int) string {
	if maxGraphemes <= 0 {
		return ""
	}
	graphemes := uniseg.NewGraphemes(text)
	count := 0
	cut := len(text)
	overflow := false
	for graphemes.Next() {
		if count == maxGraphemes {
			overflow = true
			break
		}
		count++
		_, cut = graphemes.Positions()
	}
	if !overflow {
		return text
	}
	if maxGraphemes < 3 {
		return text[:cut]
	}
	count = 0
	cut = len(text)
	graphemes = uniseg.NewGraphemes(text)
	for graphemes.Next() {
		if count == maxGraphemes-3 {
			_, cut = graphemes.Positions()
			break
		}
		count++
	}
	return text[:cut] + "..."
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
func quadrantLines(view Viewport, frame []RGB, darkGaps bool, overlay Overlay, screenWidth int, blossom float32) []string {
	lines := make([]string, view.Top+view.Height)
	var coverage []float32
	left, top, right, bottom, blossomWidth := 0, 0, 0, 0, 0
	if blossom > 0 && view.Width > 0 && view.Height > 0 {
		gridWidth, gridHeight := view.Width*2, view.Height*2
		scaleX := float64(gridWidth) / float64(OceanWidth)
		scaleY := float64(gridHeight) / float64(OceanHeight)
		x0, x1 := 196*scaleX, 276*scaleX
		y0, y1 := 42*scaleY, 102*scaleY
		coverage = BlossomCoverage(x0, x1, y0, y1)
		left = int(math.Floor(x0))
		top = int(math.Floor(y0))
		right = int(math.Ceil(x1))
		bottom = int(math.Ceil(y1))
		blossomWidth = right - left
	}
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
				sampleX, sampleY := column*2+(i&1), row*2+(i>>1)
				if coverage != nil && sampleX >= left && sampleX < left+blossomWidth && sampleY >= top && sampleY < bottom {
					index := (sampleY-top)*blossomWidth + sampleX - left
					if index >= 0 && index < len(coverage) {
						alpha := blossom * coverage[index]
						for channel := range colors[i] {
							colors[i][channel] = uint8(float32(colors[i][channel]) + (float32([3]uint8{247, 238, 211}[channel])-float32(colors[i][channel]))*alpha)
						}
					}
				}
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
