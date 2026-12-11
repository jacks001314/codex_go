package utils

// Helpers for deferred inline history images (Rust #66785): a client can ask a
// history page for image references instead of inline base64 blobs, then fetch
// one image at a time.

import (
	"bytes"
	"encoding/base64"
	"image"
	"strings"
)

// inlineImageHeaderBytes bounds how much of a base64 payload is decoded to read
// dimensions. Rust decodes at most 96 KiB of header bytes
// (`encoded_dimensions`, #66785) so a large upload is never decoded in full.
const inlineImageHeaderBytes = 96 * 1024

// ParseBase64ImageDataURL borrows the payload of a base64 image data URL
// without validating or decoding it (Rust #66785
// `parse_base64_image_data_url`). Only a `data:image/...;base64,` URL qualifies,
// which is what keeps file IDs, local paths and remote URLs inline.
func ParseBase64ImageDataURL(imageURL string) (string, bool) {
	if len(imageURL) < len(DataURLPrefix) || !strings.EqualFold(imageURL[:len(DataURLPrefix)], DataURLPrefix) {
		return "", false
	}
	metadata, payload, ok := strings.Cut(imageURL[len(DataURLPrefix):], ",")
	if !ok {
		return "", false
	}
	hasBase64 := false
	for _, part := range strings.Split(metadata, ";") {
		if strings.EqualFold(part, "base64") {
			hasBase64 = true
			break
		}
	}
	if !hasBase64 {
		return "", false
	}
	if len(metadata) < len("image/") || !strings.EqualFold(metadata[:len("image/")], "image/") {
		return "", false
	}
	return payload, true
}

// EncodedInlineImageDimensions reads display dimensions from a bounded header
// without decoding pixels (Rust #66785 `encoded_dimensions`). ok reports
// whether the header yielded usable dimensions; width and height are already
// swapped for EXIF orientations that rotate the image by 90 degrees.
func EncodedInlineImageDimensions(encoded string) (uint32, uint32, bool) {
	if encoded == "" {
		return 0, 0, false
	}
	prefixLength := len(encoded)
	if maxPrefix := inlineImageHeaderBytes / 3 * 4; prefixLength > maxPrefix {
		prefixLength = maxPrefix
	}
	header, err := base64.StdEncoding.DecodeString(encoded[:prefixLength])
	if err != nil {
		return 0, 0, false
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(header))
	if err != nil || config.Width <= 0 || config.Height <= 0 {
		return 0, 0, false
	}
	width, height := uint32(config.Width), uint32(config.Height)
	// Rust applies the decoder's EXIF orientation, rotating the reported
	// dimensions for the four orientations that transpose the image.
	if format, err := promptImageGuessFormat(header); err == nil {
		if orientation := exifOrientationFromTIFF(extractPromptImageMetadata(format, header).exif); orientation >= 5 && orientation <= 8 {
			width, height = height, width
		}
	}
	return width, height, true
}
