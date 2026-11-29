package markdown

import (
	"path/filepath"
	"testing"
)

func TestLocalMarkdownImagesResolveOnlyPreviewableTargetsLikeRust(t *testing.T) {
	cwd := t.TempDir()
	absolute := filepath.Join(cwd, "absolute.png")
	source := "![relative](chart.png)\n" +
		"![escaped](chart%20final.png)\n" +
		"![absolute](<" + filepath.ToSlash(absolute) + ">)\n" +
		"![remote](https://example.com/chart.png)\n" +
		"![located](chart.png:12)\n" +
		"[![linked](nested.png)](target.md)\n" +
		"| image |\n| --- |\n| ![table](table.png) |\n"

	images := LocalMarkdownImages(source, cwd)
	if len(images) != 3 {
		t.Fatalf("images = %#v, want three previewable local images", images)
	}
	want := []LocalMarkdownImage{
		{Alt: "relative", Destination: "chart.png", Path: filepath.Join(cwd, "chart.png")},
		{Alt: "escaped", Destination: "chart%20final.png", Path: filepath.Join(cwd, "chart final.png")},
		{Alt: "absolute", Destination: filepath.ToSlash(absolute), Path: absolute},
	}
	for index := range want {
		if images[index] != want[index] {
			t.Errorf("image %d = %#v, want %#v", index, images[index], want[index])
		}
	}
}

func TestLocalMarkdownImagesKeepMultilineAndReferenceLabelsLikeRust(t *testing.T) {
	cwd := t.TempDir()
	source := "Before ![two\nlines][toolbar] after.\n\n![](trailing.png)\n\n[toolbar]: toolbar%20final.png"

	images := LocalMarkdownImages(source, cwd)
	want := []LocalMarkdownImage{
		{Alt: "two\nlines", Destination: "toolbar%20final.png", Path: filepath.Join(cwd, "toolbar final.png")},
		{Alt: "", Destination: "trailing.png", Path: filepath.Join(cwd, "trailing.png")},
	}
	if len(images) != len(want) {
		t.Fatalf("images = %#v, want %#v", images, want)
	}
	for index := range want {
		if images[index] != want[index] {
			t.Errorf("image %d = %#v, want %#v", index, images[index], want[index])
		}
	}
}

func TestLocalMarkdownImagesRequireAbsoluteWorkspaceLikeRust(t *testing.T) {
	for _, cwd := range []string{"", "relative/workspace"} {
		if images := LocalMarkdownImages("![chart](chart.png)", cwd); len(images) != 0 {
			t.Errorf("cwd %q resolved images: %#v", cwd, images)
		}
	}
}
