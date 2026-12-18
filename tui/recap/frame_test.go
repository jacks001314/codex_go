package recap

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"image"
	"image/png"
	"io"
	"strings"
	"testing"

	"codex_go/shell"
)

func TestFrameProtocolsAndKittyCleanup(t *testing.T) {
	view := Viewport{Width: 40, Height: 12}
	frame := make([]RGB, OceanWidth*OceanHeight)
	overlay := Overlay{}
	overlay.Line(2, 2, "38;2;255;255;255", "hi", 2)
	inline, err := RenderFrame(FullscreenInline, view, frame, overlay)
	if err != nil || !strings.Contains(inline, "\x1b]1337;File=inline=1;") || !strings.HasSuffix(inline, "hi") {
		t.Fatalf("inline protocol = %q err=%v", inline, err)
	}
	marker := "preserveAspectRatio=0:"
	idx := strings.Index(inline, marker)
	if idx < 0 {
		t.Fatal("missing iTerm payload")
	}
	start := idx + len(marker)
	end := strings.IndexByte(inline[start:], '\x07')
	if end < 0 {
		t.Fatal("missing iTerm terminator")
	}
	decoded, err := base64.StdEncoding.DecodeString(inline[start : start+end])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := png.Decode(bytes.NewReader(decoded)); err != nil {
		t.Fatalf("invalid png: %v", err)
	}
	kitty, err := RenderFrame(FullscreenKitty, view, frame, overlay)
	if err != nil || !strings.HasPrefix(kitty, KittyDeleteCommand()) || !strings.Contains(kitty, "a=T,z=-1") {
		t.Fatalf("kitty protocol = %q err=%v", kitty, err)
	}
}

func TestDetectGraphics(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want FullscreenGraphics
	}{
		{"tmux", map[string]string{"TERM_PROGRAM": "iTerm.app", "TMUX": "x"}, FullscreenQuadrants},
		{"iterm", map[string]string{"TERM_PROGRAM": "iTerm.app"}, FullscreenInline},
		{"kitty", map[string]string{"TERM": "xterm-kitty"}, FullscreenKitty},
		{"apple", map[string]string{"TERM_PROGRAM": "Apple_Terminal"}, FullscreenQuadrantsWithDarkGaps},
		{"fallback", map[string]string{}, FullscreenQuadrants},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectGraphics(func(k string) string { return tc.env[k] }); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestRenderFrameBlossomChangesPixels(t *testing.T) {
	view := Viewport{Width: 40, Height: 12}
	frame := make([]RGB, OceanWidth*OceanHeight)
	plain, _ := RenderFrame(FullscreenInline, view, frame, Overlay{})
	marked, _ := RenderFrameWithBlossom(FullscreenInline, view, frame, Overlay{}, 2.72)
	if plain == marked {
		t.Fatal("farewell blossom did not change the encoded frame")
	}
}

func decodeRecapPNG(t *testing.T, protocol string) (image.Image, []byte) {
	t.Helper()
	marker := "preserveAspectRatio=0:"
	start := strings.Index(protocol, marker)
	if start < 0 {
		t.Fatal("missing inline image")
	}
	start += len(marker)
	end := strings.IndexByte(protocol[start:], '\x07')
	if end < 0 {
		t.Fatal("missing inline terminator")
	}
	raw, err := base64.StdEncoding.DecodeString(protocol[start : start+end])
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("IHDR")) {
		t.Fatal("missing IHDR")
	}
	// Parse IDAT chunks and inflate them to assert the filter byte per row.
	idatStart := bytes.Index(raw, []byte("IDAT"))
	if idatStart < 0 {
		t.Fatal("missing IDAT")
	}
	idatStart += 4
	idatEnd := bytes.Index(raw[idatStart:], []byte("IEND"))
	if idatEnd < 0 {
		t.Fatal("missing IEND")
	}
	zr, err := zlib.NewReader(bytes.NewReader(raw[idatStart : idatStart+idatEnd]))
	if err != nil {
		t.Fatal(err)
	}
	unfiltered, err := io.ReadAll(zr)
	_ = zr.Close()
	if err != nil {
		t.Fatal(err)
	}
	return img, unfiltered
}

func TestRenderFramePngFilterAndDimensions(t *testing.T) {
	view := Viewport{Width: 40, Height: 12}
	frame := make([]RGB, OceanWidth*OceanHeight)
	for i := range frame {
		frame[i] = RGB{uint8(i % 251), uint8(i / 251 % 251), uint8(i / 63 % 251)}
	}
	plain, err := RenderFrame(FullscreenInline, view, frame, Overlay{})
	if err != nil {
		t.Fatal(err)
	}
	plainImage, plainFiltered := decodeRecapPNG(t, plain)
	if plainImage.Bounds().Dx() != OceanWidth || plainImage.Bounds().Dy() != OceanHeight {
		t.Fatalf("plain size = %v", plainImage.Bounds())
	}
	if len(plainFiltered) != (OceanWidth*3+1)*OceanHeight || plainFiltered[0] != 2 {
		t.Fatalf("plain filter data len=%d first=%d", len(plainFiltered), plainFiltered[0])
	}
	for row := 0; row < OceanHeight; row++ {
		if got := plainFiltered[row*(OceanWidth*3+1)]; got != 2 {
			t.Fatalf("plain row %d filter = %d", row, got)
		}
	}

	marked, err := RenderFrameWithBlossom(FullscreenInline, view, frame, Overlay{}, 3.72)
	if err != nil {
		t.Fatal(err)
	}
	markedImage, markedFiltered := decodeRecapPNG(t, marked)
	if markedImage.Bounds().Dx() != OceanWidth*3 || markedImage.Bounds().Dy() != OceanHeight*4 {
		t.Fatalf("blossom size = %v", markedImage.Bounds())
	}
	if len(markedFiltered) != (OceanWidth*9+1)*OceanHeight*4 || markedFiltered[0] != 4 {
		t.Fatalf("blossom filter data len=%d first=%d", len(markedFiltered), markedFiltered[0])
	}
	for row := 0; row < OceanHeight*4; row++ {
		if got := markedFiltered[row*(OceanWidth*9+1)]; got != 4 {
			t.Fatalf("blossom row %d filter = %d", row, got)
		}
	}
}

func TestRenderQuadrantsWithBlossomChangesOutput(t *testing.T) {
	view := Viewport{Width: 40, Height: 12}
	frame := make([]RGB, OceanWidth*OceanHeight)
	plain := RenderQuadrantsWithBlossom(view, frame, true, Overlay{}, 0)
	marked := RenderQuadrantsWithBlossom(view, frame, true, Overlay{}, 1)
	if plain == marked {
		t.Fatal("quadrant blossom did not change output")
	}
}

func TestFullscreenGraphicsForDirectAndMultiplexedTerminals(t *testing.T) {
	cases := []struct {
		name   string
		info   *shell.TerminalInfo
		term   string
		direct bool
		want   FullscreenGraphics
	}{
		{"iterm", &shell.TerminalInfo{Name: shell.TerminalIterm2}, "xterm", true, FullscreenInline},
		{"kitty", &shell.TerminalInfo{Name: shell.TerminalKitty}, "xterm-kitty", true, FullscreenKitty},
		{"ghostty", &shell.TerminalInfo{Name: shell.TerminalGhostty}, "xterm", true, FullscreenKitty},
		{"apple", &shell.TerminalInfo{Name: shell.TerminalAppleTerminal}, "xterm", true, FullscreenQuadrantsWithDarkGaps},
		{"tmux", &shell.TerminalInfo{Name: shell.TerminalKitty, Multiplexer: &shell.Multiplexer{Name: shell.MultiplexerTmux}}, "xterm-kitty", true, FullscreenQuadrants},
		{"redirected", &shell.TerminalInfo{Name: shell.TerminalIterm2}, "xterm", false, FullscreenQuadrants},
		{"dumb", &shell.TerminalInfo{Name: shell.TerminalKitty}, "dumb", true, FullscreenQuadrants},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FullscreenGraphicsFor(tc.info, tc.term, tc.direct); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}
