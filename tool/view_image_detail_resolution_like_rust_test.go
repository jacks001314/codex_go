package tool

// Mirrors Rust #66630 `core/tests/suite/view_image.rs`
// `view_image_tool_detail_and_resolution`: the detail the tool reports and the
// resolution image preparation keeps, across model capability, image budget
// policy, and the requested detail.

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"codex_go/utils"
)

func TestViewImageDetailAndResolutionLikeRust(t *testing.T) {
	const (
		sourceWidth  = 2304
		sourceHeight = 864
	)
	dir := t.TempDir()
	source := viewImageSourcePNG(t, sourceWidth, sourceHeight)
	if err := os.WriteFile(filepath.Join(dir, "example.png"), source, 0o600); err != nil {
		t.Fatalf("write source image: %v", err)
	}

	for _, testCase := range []struct {
		name           string
		canRequestOrig bool
		unifiedBudget  bool
		arguments      string
		wantDetail     string
		wantWidth      int
		wantHeight     int
	}{
		{
			name: "explicit original preserves resolution", canRequestOrig: true,
			arguments:  `{"path":"example.png","detail":"original"}`,
			wantDetail: "original", wantWidth: 2304, wantHeight: 864,
		},
		{
			// Capability alone does not force the original resolution.
			name: "omitted detail resizes even when original is supported", canRequestOrig: true,
			arguments:  `{"path":"example.png"}`,
			wantDetail: "high", wantWidth: 2048, wantHeight: 768,
		},
		{
			name: "null detail behaves like omitted detail", canRequestOrig: true,
			arguments:  `{"path":"example.png","detail":null}`,
			wantDetail: "high", wantWidth: 2048, wantHeight: 768,
		},
		{
			name: "unified budget accepts original", canRequestOrig: true, unifiedBudget: true,
			arguments:  `{"path":"example.png","detail":"original"}`,
			wantDetail: "original", wantWidth: 2304, wantHeight: 864,
		},
		{
			name:       "model without original support resizes",
			arguments:  `{"path":"example.png"}`,
			wantDetail: "high", wantWidth: 2048, wantHeight: 768,
		},
		{
			name: "unified budget stays disabled without original support", unifiedBudget: true,
			arguments:  `{"path":"example.png"}`,
			wantDetail: "high", wantWidth: 2048, wantHeight: 768,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			options := ViewImageOptions{CWD: dir, CanRequestOriginalDetail: testCase.canRequestOrig}
			// Rust only enables the unified budget for a model that accepts
			// original detail, so the option never applies without it.
			if testCase.canRequestOrig {
				options.UnifiedImageBudget = testCase.unifiedBudget
			}
			out, err := NewViewImageHandler(options).Execute(context.Background(), &Invocation{
				Payload: Payload{Kind: PayloadFunction, Arguments: testCase.arguments},
			})
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			items, ok := out.Data["content_items"].([]map[string]any)
			if !ok || len(items) != 1 {
				t.Fatalf("content items = %#v, want one image", out.Data["content_items"])
			}
			if items[0]["type"] != "input_image" || items[0]["detail"] != testCase.wantDetail {
				t.Fatalf("content item = %#v, want detail %q", items[0], testCase.wantDetail)
			}
			mode := utils.ModeResizeToFit
			if testCase.wantDetail == "original" {
				mode = utils.ModeOriginal
			}
			prepared, err := utils.LoadForPromptBytes("example.png", source, mode)
			if err != nil {
				t.Fatalf("prepare image: %v", err)
			}
			if int(prepared.Width) != testCase.wantWidth || int(prepared.Height) != testCase.wantHeight {
				t.Fatalf("prepared image = %dx%d, want %dx%d",
					prepared.Width, prepared.Height, testCase.wantWidth, testCase.wantHeight)
			}
			config, err := png.DecodeConfig(bytes.NewReader(prepared.Bytes))
			if err != nil {
				t.Fatalf("decode prepared image: %v", err)
			}
			if config.Width != testCase.wantWidth || config.Height != testCase.wantHeight {
				t.Fatalf("encoded image = %dx%d, want %dx%d",
					config.Width, config.Height, testCase.wantWidth, testCase.wantHeight)
			}
		})
	}
}

func viewImageSourcePNG(t *testing.T, width int, height int) []byte {
	t.Helper()
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	canvas.Set(0, 0, color.RGBA{R: 0, G: 80, B: 255, A: 255})
	file, err := os.CreateTemp(t.TempDir(), "view-image-*.png")
	if err != nil {
		t.Fatalf("create source image: %v", err)
	}
	defer func() { _ = file.Close() }()
	if err := png.Encode(file, canvas); err != nil {
		t.Fatalf("encode source image: %v", err)
	}
	data, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatalf("read source image: %v", err)
	}
	return data
}
