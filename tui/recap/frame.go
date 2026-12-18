package recap

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
	"strings"
)

const animationImageID uint32 = 0xC0E0

// FullscreenGraphics is the protocol used for a full-screen recap frame.
type FullscreenGraphics int

const (
	FullscreenCanonical FullscreenGraphics = iota
	FullscreenQuadrants
	FullscreenQuadrantsWithDarkGaps
	FullscreenInline
	FullscreenKitty
)

// RenderFrame returns a terminal payload for frame. The returned string
// includes cursor placement and protocol control sequences, matching the
// output each protocol expects in an alternate screen.
func RenderFrame(display FullscreenGraphics, view Viewport, frame []RGB, overlay Overlay) (string, error) {
	return RenderFrameWithBlossom(display, view, frame, overlay, 0)
}

// RenderFrameWithBlossom adds the farewell mark at output resolution. Its
// opacity follows Rust Blossom::prepare over the final card clock.
func RenderFrameWithBlossom(display FullscreenGraphics, view Viewport, frame []RGB, overlay Overlay, farewellSeconds float64) (string, error) {
	t := math.Max(0, math.Min(1, (farewellSeconds-0.72)/2))
	blossom := float32(t * t * (3 - 2*t))
	if display == FullscreenQuadrants || display == FullscreenQuadrantsWithDarkGaps {
		return RenderQuadrantsWithBlossom(view, frame, display == FullscreenQuadrantsWithDarkGaps, overlay, blossom), nil
	}
	pixels := frame
	pixelWidth, pixelHeight := OceanWidth, OceanHeight
	filterType := byte(2) // Up
	if blossom > 0 {
		pixels = blossomComposite(frame, blossom)
		pixelWidth, pixelHeight = OceanWidth*3, OceanHeight*4
		filterType = byte(4) // Paeth
	}
	pngBytes, err := encodeRecapPNG(pixels, pixelWidth, pixelHeight, filterType)
	if err != nil {
		return "", err
	}
	payload := base64.StdEncoding.EncodeToString(pngBytes)
	var output strings.Builder
	output.WriteString(csi(view.Top+1, view.Left+1))
	if display == FullscreenInline {
		output.WriteString("\x1b]1337;File=inline=1;width=")
		output.WriteString(itoa(view.Width))
		output.WriteString(";height=")
		output.WriteString(itoa(view.Height))
		output.WriteString(";preserveAspectRatio=0:")
		output.WriteString(payload)
		output.WriteByte(7)
		output.Write(overlay.Bytes)
		return output.String(), nil
	}
	if display == FullscreenKitty {
		output = strings.Builder{}
		output.WriteString(KittyDeleteCommand())
		output.WriteString(csi(view.Top+1, view.Left+1))
	}
	for offset, chunk := 0, 0; offset < len(payload); offset, chunk = offset+4096, chunk+1 {
		end := min(offset+4096, len(payload))
		more := 1
		if end == len(payload) {
			more = 0
		}
		output.WriteString("\x1b_G")
		if chunk == 0 {
			output.WriteString("a=T,z=-1,t=d,f=100,c=")
			output.WriteString(itoa(view.Width))
			output.WriteString(",r=")
			output.WriteString(itoa(view.Height))
			output.WriteString(",q=2,i=")
			output.WriteString(itoa(int(animationImageID)))
			output.WriteString(",m=")
		} else {
			output.WriteString("m=")
		}
		output.WriteString(itoa(more))
		output.WriteByte(';')
		output.WriteString(payload[offset:end])
		output.WriteString("\x1b\\")
	}
	output.Write(overlay.Bytes)
	return output.String(), nil
}

func blossomComposite(frame []RGB, blossom float32) []RGB {
	wide := make([]RGB, OceanWidth*3*OceanHeight*4)
	wideWidth, wideHeight := OceanWidth*3, OceanHeight*4
	const blossomLeft, blossomTop, blossomRight, blossomBottom = 196, 42, 276, 102
	coverage := BlossomCoverage(blossomLeft, blossomRight, blossomTop, blossomBottom)
	blossomWidth := blossomRight - blossomLeft
	for y := 0; y < wideHeight; y++ {
		for x := 0; x < wideWidth; x++ {
			pixel := frame[(y/4)*OceanWidth+x/3]
			if y >= blossomTop && y < blossomBottom && x >= blossomLeft && x < blossomRight {
				index := (y-blossomTop)*blossomWidth + x - blossomLeft
				if index >= 0 && index < len(coverage) {
					alpha := blossom * coverage[index]
					for channel := range pixel {
						pixel[channel] = uint8(float32(pixel[channel]) + (float32([3]uint8{247, 238, 211}[channel])-float32(pixel[channel]))*alpha)
					}
				}
			}
			wide[y*wideWidth+x] = pixel
		}
	}
	return wide
}

// RenderQuadrantsWithBlossom is RenderQuadrants with Blossom sorted into the
// four output samples before they are reduced to quadrant glyphs. Rust prepares
// the mark on a twice-cell grid for this renderer, so a 2x2 cell is sampled
// directly instead of expanding the whole image to pixel squares.
func RenderQuadrantsWithBlossom(view Viewport, frame []RGB, darkGaps bool, overlay Overlay, opacity float32) string {
	var coverage []float32
	left, top, right, bottom, blossomWidth := 0, 0, 0, 0, 0
	if opacity > 0 && view.Width > 0 && view.Height > 0 {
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
				sampleX, sampleY := column*2+(i&1), row*2+(i>>1)
				if coverage != nil && sampleX >= left && sampleX < left+blossomWidth && sampleY >= top && sampleY < bottom {
					index := (sampleY-top)*blossomWidth + sampleX - left
					if index >= 0 && index < len(coverage) {
						alpha := opacity * coverage[index]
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

// KittyDeleteCommand removes the recap placement before returning to the
// transcript, matching Rust display::FullscreenGraphics::clear.
func KittyDeleteCommand() string {
	return "\x1b_Ga=d,d=I,i=" + itoa(int(animationImageID)) + ",q=2;\x1b\\"
}

// encodeRecapPNG writes an 8-bit RGB PNG with the same filter class as Rust:
// Up for the native ocean frame and Paeth for the expanded Blossom frame. The
// standard image/png encoder picks its filters adaptively, so this small
// encoder keeps the wire format and omission of alpha identical.
func encodeRecapPNG(frame []RGB, width, height int, filter byte) ([]byte, error) {
	var out bytes.Buffer
	out.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	chunk := func(kind string, data []byte) {
		var size [4]byte
		size[0] = byte(len(data) >> 24)
		size[1] = byte(len(data) >> 16)
		size[2] = byte(len(data) >> 8)
		size[3] = byte(len(data))
		out.Write(size[:])
		out.WriteString(kind)
		out.Write(data)
		var checksum [4]byte
		binary.BigEndian.PutUint32(checksum[:], crc32.ChecksumIEEE(append([]byte(kind), data...)))
		out.Write(checksum[:])
	}
	var ihdr [13]byte
	ihdr[0], ihdr[1], ihdr[2], ihdr[3] = byte(width>>24), byte(width>>16), byte(width>>8), byte(width)
	ihdr[4], ihdr[5], ihdr[6], ihdr[7] = byte(height>>24), byte(height>>16), byte(height>>8), byte(height)
	ihdr[8], ihdr[9], ihdr[10], ihdr[11], ihdr[12] = 8, 2, 0, 0, 0
	chunk("IHDR", ihdr[:])
	rowBytes := width * 3
	raw := make([]byte, (rowBytes+1)*height)
	for y := 0; y < height; y++ {
		raw[y*(rowBytes+1)] = filter
		for x := 0; x < width; x++ {
			pixel := frame[y*width+x]
			offset := y*(rowBytes+1) + 1 + x*3
			for channel := 0; channel < 3; channel++ {
				value := pixel[channel]
				switch filter {
				case 2:
					if y > 0 {
						above := frame[(y-1)*width+x][channel]
						value -= above
					}
				case 4:
					left := byte(0)
					if x > 0 {
						left = frame[y*width+x-1][channel]
					}
					above := byte(0)
					upperLeft := byte(0)
					if y > 0 {
						above = frame[(y-1)*width+x][channel]
						if x > 0 {
							upperLeft = frame[(y-1)*width+x-1][channel]
						}
					}
					value -= paeth(left, above, upperLeft)
				}
				raw[offset+channel] = value
			}
		}
	}
	compressed := make([]byte, 0, len(raw)/2)
	var z bytes.Buffer
	writer, _ := zlib.NewWriterLevel(&z, zlib.BestSpeed)
	_, _ = writer.Write(raw)
	if err := writer.Close(); err != nil {
		return nil, err
	}
	compressed = append(compressed, z.Bytes()...)
	chunk("IDAT", compressed)
	chunk("IEND", nil)
	return out.Bytes(), nil
}

func paeth(left, above, upperLeft byte) byte {
	p := int(left) + int(above) - int(upperLeft)
	pa := absInt(p - int(left))
	pb := absInt(p - int(above))
	pc := absInt(p - int(upperLeft))
	if pa <= pb && pa <= pc {
		return left
	}
	if pb <= pc {
		return above
	}
	return upperLeft
}

func absInt(value int) int {
	if value < 0 {
		return -value
	}
	return value
}

func csi(row, column int) string { return "\x1b[" + itoa(row) + ";" + itoa(column) + "H" }
func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	var buffer [24]byte
	position := len(buffer)
	for value > 0 {
		position--
		buffer[position] = byte('0' + value%10)
		value /= 10
	}
	return string(buffer[position:])
}
