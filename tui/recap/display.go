package recap

import (
	"fmt"
	"image"
	"strings"
)

const (
	OceanWidth  = 320
	OceanHeight = 144
)

var quadrantGlyphs = [16]string{
	" ", "▘", "▝", "▀", "▖", "▌", "▞", "▛",
	"▗", "▚", "▐", "▜", "▄", "▙", "▟", "█",
}

type RGB [3]uint8

type Viewport struct {
	Left, Top, Width, Height int
}

func ComputeViewport(columns, rows int, cellRatio float64) Viewport {
	const aspect = float64(OceanWidth*3) / float64(OceanHeight*4)
	rowsPerColumn := cellRatio / aspect
	width := columns
	if candidate := int(float64(rows)/rowsPerColumn + 0.5); candidate < width {
		width = candidate
	}
	if width < 0 {
		width = 0
	}
	height := int(float64(width)*rowsPerColumn + 0.5)
	if height < 1 {
		height = 1
	}
	if height > rows {
		height = rows
	}
	return Viewport{Left: (columns - width) / 2, Top: (rows - height) / 2, Width: width, Height: height}
}

type OverlaySpan struct {
	Row        int
	Start, End int
	Color      string
	Text       string
}

type Overlay struct {
	Bytes []byte
	Spans []OverlaySpan
}

func (o *Overlay) Line(x, y int, color, text string, width int) {
	if width < 0 {
		width = 0
	}
	o.Spans = append(o.Spans, OverlaySpan{Row: y, Start: x, End: x + width, Color: color, Text: text})
	o.Bytes = append(o.Bytes, []byte(fmt.Sprintf("\x1b[%d;%dH\x1b[0;%s;48;2;3;10;24m%s", y, x, color, text))...)
}

func (o Overlay) span(row int) (OverlaySpan, bool) {
	for _, span := range o.Spans {
		if span.Row == row {
			return span, true
		}
	}
	return OverlaySpan{}, false
}

// RenderQuadrants converts one native RGB frame to positioned, true-color
// quadrant cells. When overlay text occupies cells, the renderer skips those
// columns using cursor-forward so a partial slow-terminal repaint cannot erase
// a caption. This is the relevant behavior from Rust #68905.
func RenderQuadrants(view Viewport, frame []RGB, darkGaps bool, overlay Overlay) string {
	var output strings.Builder
	foreground := [3]int{-1, -1, -1}
	background := [3]int{-1, -1, -1}
	for row := 0; row < view.Height; row++ {
		y := view.Top + row + 1
		fmt.Fprintf(&output, "\x1b[%d;%dH", y, view.Left+1)
		span, covered := overlay.span(y)
		for column := 0; column < view.Width; column++ {
			x := view.Left + column + 1
			if covered && x >= span.Start && x < span.End {
				if x == span.Start {
					fmt.Fprintf(&output, "\x1b[%dC", span.End-span.Start)
				}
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
				invert = mask&0b0100 != 0 && lightness(ink) > lightness(paper)
			}
			if invert {
				mask ^= 0b1111
				ink, paper = paper, ink
			}
			if mask != 0 && foreground != [3]int{int(ink[0]), int(ink[1]), int(ink[2])} {
				fmt.Fprintf(&output, "\x1b[38;2;%d;%d;%dm", ink[0], ink[1], ink[2])
				foreground = [3]int{int(ink[0]), int(ink[1]), int(ink[2])}
			}
			if background != [3]int{int(paper[0]), int(paper[1]), int(paper[2])} {
				fmt.Fprintf(&output, "\x1b[48;2;%d;%d;%dm", paper[0], paper[1], paper[2])
				background = [3]int{int(paper[0]), int(paper[1]), int(paper[2])}
			}
			output.WriteString(quadrantGlyphs[mask])
		}
	}
	return output.String()
}

func averagePixel(frame []RGB, x, y, width, height int) RGB {
	x0 := x * OceanWidth / width
	y0 := y * OceanHeight / height
	x1 := (x + 1) * OceanWidth / width
	if x1 <= x0 {
		x1 = x0 + 1
	}
	y1 := (y + 1) * OceanHeight / height
	if y1 <= y0 {
		y1 = y0 + 1
	}
	var sum [3]int
	count := 0
	for py := y0; py < y1 && py < OceanHeight; py++ {
		for px := x0; px < x1 && px < OceanWidth; px++ {
			pixel := frame[py*OceanWidth+px]
			for channel := 0; channel < 3; channel++ {
				sum[channel] += int(pixel[channel])
			}
			count++
		}
	}
	if count == 0 {
		return RGB{3, 10, 24}
	}
	return RGB{
		uint8((sum[0] + count/2) / count),
		uint8((sum[1] + count/2) / count),
		uint8((sum[2] + count/2) / count),
	}
}

func lightness(color RGB) int {
	return 2*int(color[0]) + 5*int(color[1]) + int(color[2])
}

func quadrant(colors [4]RGB) (uint8, RGB, RGB) {
	if colors[0] == colors[1] && colors[1] == colors[2] && colors[2] == colors[3] {
		return 0, RGB{3, 10, 24}, colors[0]
	}
	bestError := int(^uint(0) >> 1)
	var bestMask uint8
	var bestInk RGB
	var bestPaper RGB
	for mask := 1; mask < 8; mask++ {
		var counts [2]int
		var sums [2][3]int
		for index, color := range colors {
			group := (mask >> index) & 1
			counts[group]++
			for channel := 0; channel < 3; channel++ {
				sums[group][channel] += int(color[channel])
			}
		}
		var inks [2]RGB
		for group := 0; group < 2; group++ {
			for channel := 0; channel < 3; channel++ {
				inks[group][channel] = uint8((sums[group][channel] + counts[group]/2) / counts[group])
			}
		}
		distance := 0
		for index, color := range colors {
			group := (mask >> index) & 1
			ink := inks[group]
			for channel := 0; channel < 3; channel++ {
				delta := int(ink[channel]) - int(color[channel])
				weight := 1
				if channel == 0 {
					weight = 2
				} else if channel == 1 {
					weight = 3
				}
				distance += weight * delta * delta
			}
		}
		if distance < bestError {
			bestError = distance
			bestMask = uint8(mask)
			bestInk = inks[1]
			bestPaper = inks[0]
		}
	}
	return bestMask, bestInk, bestPaper
}

func FrameRGBA(frame []RGB) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, OceanWidth, OceanHeight))
	for i, pixel := range frame {
		offset := i * 4
		img.Pix[offset] = pixel[0]
		img.Pix[offset+1] = pixel[1]
		img.Pix[offset+2] = pixel[2]
		img.Pix[offset+3] = 255
	}
	return img
}
