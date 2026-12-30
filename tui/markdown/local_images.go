package markdown

import (
	"path/filepath"
	"runtime"
	"strings"

	"github.com/yuin/goldmark/ast"
	extast "github.com/yuin/goldmark/extension/ast"
	gmtext "github.com/yuin/goldmark/text"
)

// LocalMarkdownImage describes an image whose destination can be loaded from
// the local workspace. Alt remains the logical text used when no preview is
// available and by copy/search surfaces.
type LocalMarkdownImage struct {
	Alt         string
	Destination string
	Path        string
}

// LocalMarkdownImages returns previewable local images in document order.
// Remote URLs, source locations, table cells, images nested inside links, and
// targets that cannot be resolved to an absolute local disk path are omitted.
func LocalMarkdownImages(source string, cwd string) []LocalMarkdownImage {
	if source == "" || !isUsableImageWorkspace(cwd) {
		return nil
	}
	document := gfmMarkdownParser.Parse(gmtext.NewReader([]byte(source)))
	var images []LocalMarkdownImage
	_ = ast.Walk(document, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		image, ok := node.(*ast.Image)
		if !entering || !ok || imageHasExcludedAncestor(image) {
			return ast.WalkContinue, nil
		}
		path, ok := localMarkdownImagePath(string(image.Destination), cwd)
		if !ok {
			return ast.WalkContinue, nil
		}
		images = append(images, LocalMarkdownImage{
			Alt:         string(image.Text([]byte(source))),
			Destination: string(image.Destination),
			Path:        path,
		})
		return ast.WalkContinue, nil
	})
	return images
}

func imageHasExcludedAncestor(image ast.Node) bool {
	for parent := image.Parent(); parent != nil; parent = parent.Parent() {
		switch parent.(type) {
		case *ast.Link, *extast.TableCell:
			return true
		}
	}
	return false
}

func localMarkdownImagePath(destination string, cwd string) (string, bool) {
	if strings.HasPrefix(destination, "sandbox:") {
		return "", false
	}
	link, ok := SidebarFileLinkForDestination(destination)
	if !ok || link.Location != nil {
		return "", false
	}
	path := filepath.FromSlash(link.Path)
	destinationAbsolute := isAbsoluteLocalLinkPath(link.Path)
	if destinationAbsolute != filepath.IsAbs(path) {
		return "", false
	}
	if !destinationAbsolute {
		path = filepath.Join(cwd, path)
	}
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) || runtime.GOOS == "windows" && !isAbsoluteWindowsDiskPath(path) {
		return "", false
	}
	return path, true
}

func isUsableImageWorkspace(cwd string) bool {
	if strings.TrimSpace(cwd) == "" || !filepath.IsAbs(cwd) {
		return false
	}
	return runtime.GOOS != "windows" || isAbsoluteWindowsDiskPath(cwd)
}

func isAbsoluteWindowsDiskPath(path string) bool {
	volume := filepath.VolumeName(path)
	return len(volume) == 2 && isASCIIAlpha(volume[0]) && volume[1] == ':'
}
