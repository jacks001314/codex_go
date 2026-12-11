package utils

import (
	"bytes"
	"encoding/base64"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

func inlineTestPNG(t *testing.T, width int, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	img.Set(0, 0, color.RGBA{G: 1, A: 255})
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatalf("png.Encode() error = %v", err)
	}
	return encoded.Bytes()
}

// inlineTestPNGWithOrientation splices an eXIf chunk carrying one TIFF
// orientation tag right after IHDR, which is where decoders expect it.
func inlineTestPNGWithOrientation(t *testing.T, width int, height int, orientation int) []byte {
	t.Helper()
	source := inlineTestPNG(t, width, height)
	const ihdrEnd = 8 + 4 + 4 + 13 + 4
	tiff := []byte{'M', 'M', 0, 42, 0, 0, 0, 8, 0, 1, 1, 0x12, 0, 3, 0, 0, 0, 1, 0, byte(orientation), 0, 0, 0, 0, 0, 0}
	chunk := make([]byte, 0, len(tiff)+12)
	chunk = append(chunk, 0, 0, 0, byte(len(tiff)))
	chunk = append(chunk, 'e', 'X', 'I', 'f')
	chunk = append(chunk, tiff...)
	crc := crc32.NewIEEE()
	crc.Write(chunk[4:])
	chunk = append(chunk, byte(crc.Sum32()>>24), byte(crc.Sum32()>>16), byte(crc.Sum32()>>8), byte(crc.Sum32()))
	out := make([]byte, 0, len(source)+len(chunk))
	out = append(out, source[:ihdrEnd]...)
	out = append(out, chunk...)
	out = append(out, source[ihdrEnd:]...)
	return out
}

func inlineTestDataURL(payload []byte) string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(payload)
}

func TestParseBase64ImageDataURLMatchesRustLikeRust(t *testing.T) {
	payload, ok := ParseBase64ImageDataURL("data:image/png;base64,AAAA")
	if !ok || payload != "AAAA" {
		t.Fatalf("ParseBase64ImageDataURL() = %q, %v", payload, ok)
	}
	if payload, ok := ParseBase64ImageDataURL("DATA:IMAGE/JPEG;BASE64,AAAA"); !ok || payload != "AAAA" {
		t.Fatalf("case-insensitive data URL = %q, %v", payload, ok)
	}
	for _, url := range []string{
		"",
		"https://example.test/image.png",
		"file_123",
		"D:/workspace/image.png",
		"data:image/png,AAAA",
		"data:text/plain;base64,AAAA",
		"data:image/png;base64",
		"data:;base64,AAAA",
	} {
		if _, ok := ParseBase64ImageDataURL(url); ok {
			t.Fatalf("ParseBase64ImageDataURL(%q) accepted a non-image payload", url)
		}
	}
	// An empty payload parses but is not an image to defer; callers filter it.
	if payload, ok := ParseBase64ImageDataURL("data:image/png;base64,"); !ok || payload != "" {
		t.Fatalf("empty payload = %q, %v", payload, ok)
	}
}

func TestEncodedInlineImageDimensionsReadsBoundedHeaderLikeRust(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString(inlineTestPNG(t, 3, 2))
	width, height, ok := EncodedInlineImageDimensions(encoded)
	if !ok || width != 3 || height != 2 {
		t.Fatalf("EncodedInlineImageDimensions() = %d, %d, %v", width, height, ok)
	}

	// Only the bounded header is decoded: a payload whose decoded tail breaks
	// base64 past the header limit still reports the dimensions a client needs
	// to reserve space.
	padded := inlineTestPNG(t, 3, 2)
	padded = append(padded, make([]byte, 2*inlineImageHeaderBytes)...)
	bounded := base64.StdEncoding.EncodeToString(padded) + strings.Repeat("!", inlineImageHeaderBytes)
	if width, height, ok := EncodedInlineImageDimensions(bounded); !ok || width != 3 || height != 2 {
		t.Fatalf("bounded decode = %d, %d, %v", width, height, ok)
	}
	if _, err := base64.StdEncoding.DecodeString(bounded); err == nil {
		t.Fatalf("fixture decodes in full; it does not prove a bounded decode")
	}

	for _, encoded := range []string{"", "AAAA", base64.StdEncoding.EncodeToString([]byte("not an image"))} {
		if _, _, ok := EncodedInlineImageDimensions(encoded); ok {
			t.Fatalf("EncodedInlineImageDimensions(%q) reported dimensions", encoded)
		}
	}
}

func TestEncodedInlineImageDimensionsAppliesExifOrientationLikeRust(t *testing.T) {
	for orientation, want := range map[int][2]uint32{
		1: {3, 2},
		6: {2, 3},
		8: {2, 3},
		3: {3, 2},
	} {
		encoded := base64.StdEncoding.EncodeToString(inlineTestPNGWithOrientation(t, 3, 2, orientation))
		width, height, ok := EncodedInlineImageDimensions(encoded)
		if !ok {
			t.Fatalf("orientation %d reported no dimensions", orientation)
		}
		if width != want[0] || height != want[1] {
			t.Fatalf("orientation %d dimensions = %dx%d, want %dx%d", orientation, width, height, want[0], want[1])
		}
	}
}
