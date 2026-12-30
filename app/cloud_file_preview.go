package app

// Rust #70212: bind each clicked Cloud file to the computer and workspace that
// wrote the reply. Markdown links never select a computer or grant access to a
// new root.

import (
	"context"
	"errors"
	"strings"

	"codex_go/appserverdaemon"
	"codex_go/cloudbackend"
	"codex_go/protocol"
	codextea "codex_go/tui/tea"
	"codex_go/utils"
)

const (
	cloudFilePreviewUnavailable = "Check that the Cloud computer is connected and you have access to this file."
	cloudFilePreviewTooLarge    = "This Cloud file is too large to preview."
)

// cloudDocumentRoot is the resolved Cloud computer and workspace root for one
// open document. The root is kept on the tab so reload, watch, and relative
// document links stay on the originating computer (Rust RegisteredPath).
type cloudDocumentRoot struct {
	EnvironmentID string
	Root          *utils.PathURI
	RootURI       string
}

func (r *cloudDocumentRoot) same(other *cloudDocumentRoot) bool {
	if r == nil || other == nil {
		return r == other
	}
	if strings.TrimSpace(r.EnvironmentID) != strings.TrimSpace(other.EnvironmentID) ||
		strings.TrimSpace(r.RootURI) != strings.TrimSpace(other.RootURI) {
		return false
	}
	if r.Root == nil || other.Root == nil {
		return r.Root == other.Root
	}
	return r.Root.Equal(other.Root)
}

// resolvedCloudDocument is the Cloud equivalent of Rust ResolvedDocument.
type resolvedCloudDocument struct {
	Path  *utils.PathURI
	Root  *cloudDocumentRoot
	URI   string
	Match string
}

// resolveCloudPath mirrors Rust's fs/cloud_preview.rs: prefer the reply's cwd,
// accept one workspace root as the base when cwd is absent, and choose the
// longest matching non-root workspace root that contains the file.
func resolveCloudPath(target string, environment *protocol.MessageFileEnvironment) (*resolvedCloudDocument, error) {
	if environment == nil || strings.TrimSpace(environment.EnvironmentID) == "" {
		return nil, errors.New("This link does not identify a Cloud computer.")
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return nil, errors.New("Missing Cloud working directory.")
	}
	baseText := ""
	if environment.CWD != nil && strings.TrimSpace(*environment.CWD) != "" {
		baseText = strings.TrimSpace(*environment.CWD)
	} else if len(environment.WorkspaceRoots) == 1 {
		baseText = strings.TrimSpace(environment.WorkspaceRoots[0])
	}
	base, exists := cloudPathURI(baseText)
	if !exists || base == nil {
		// Early fileEnvironment records have roots but no cwd. Absolute links
		// still name their root unambiguously; relative links need one base.
		if environment.CWD == nil && len(environment.WorkspaceRoots) != 1 {
			base, exists = cloudPathURI(target)
		}
	}
	if !exists || base == nil {
		return nil, errors.New("Missing Cloud working directory.")
	}
	resolved, err := resolveCloudPreviewPath(target, base)
	if err != nil {
		return nil, err
	}
	var selected *utils.PathURI
	selectedLen := -1
	for _, rawRoot := range environment.WorkspaceRoots {
		root, exists := cloudPathURI(strings.TrimSpace(rawRoot))
		if !exists || root == nil {
			continue
		}
		if _, hasParent := root.Parent(); !hasParent {
			continue
		}
		if resolved.Equal(root) || !resolved.StartsWith(root) {
			continue
		}
		if length := len(root.EncodedPath()); length > selectedLen {
			selected = root
			selectedLen = length
		}
	}
	if selected == nil {
		return nil, errors.New("File is outside this Cloud workspace.")
	}
	root := &cloudDocumentRoot{
		EnvironmentID: strings.TrimSpace(environment.EnvironmentID),
		Root:          selected,
		RootURI:       selected.String(),
	}
	return &resolvedCloudDocument{
		Path:  resolved,
		Root:  root,
		URI:   resolved.String(),
		Match: resolved.NativePathString(),
	}, nil
}

// cloudPathURI converts an absolute path spelling from a message environment
// into a PathURI. file: links are accepted only when they are hostless or
// identify an absolute path; relative or home-relative spellings have no root
// to resolve against here.
func cloudPathURI(value string) (*utils.PathURI, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, false
	}
	if strings.HasPrefix(strings.ToLower(value), "file:") {
		uri, err := utils.Parse(value)
		if err != nil || uri == nil {
			return nil, false
		}
		return uri, true
	}
	legacy := utils.NewLegacyAppPathString(value)
	uri, ok := legacy.ToInferredPathURI()
	if !ok || uri == nil {
		return nil, false
	}
	return uri, true
}

// resolveCloudPreviewPath mirrors Rust resolve_preview_path for a Cloud
// document. The path conversion is lexical and never consults this TUI host's
// filesystem.
func resolveCloudPreviewPath(target string, base *utils.PathURI) (*utils.PathURI, error) {
	target = strings.TrimSpace(strings.TrimRight(target, "/\\"))
	if target == "" || strings.HasPrefix(target, "~") {
		return nil, errors.New("File previews require a path on the app-server host")
	}
	if rest, ok := strings.CutPrefix(target, "file://"); ok {
		if !strings.HasPrefix(rest, "/") && !strings.HasPrefix(strings.ToLower(rest), "localhost/") {
			// A host-qualified file URL identifies another host.
			return nil, errors.New("File previews require a path on the app-server host")
		}
		uri, err := utils.Parse(target)
		if err != nil || uri == nil || uri.Host() != "" {
			return nil, errors.New("File previews require a path on the app-server host")
		}
		if err := uri.CheckFileLinkTarget(); err != nil {
			return nil, err
		}
		return uri, nil
	}
	if base == nil {
		return nil, errors.New("File previews require a workspace on the app-server host")
	}
	if uri, ok := cloudPathURI(target); ok && uri != nil {
		// Clearly foreign absolute path spellings cannot be reinterpreted
		// against this base.
		if baseConvention, ok := base.InferConvention(); ok {
			if targetConvention, targetOK := uri.InferConvention(); targetOK && targetConvention == baseConvention {
				if err := uri.CheckFileLinkTarget(); err != nil {
					return nil, err
				}
				return uri, nil
			}
			if baseConvention == utils.ConventionPosix && strings.HasPrefix(target, "/") {
				joined, err := base.Join(target)
				if err != nil {
					return nil, err
				}
				return joined, nil
			}
		}
		return nil, errors.New("File previews require a path on the app-server host")
	}
	joined, err := base.Join(target)
	if err != nil {
		return nil, err
	}
	if err := joined.CheckFileLinkTarget(); err != nil {
		return nil, err
	}
	return joined, nil
}

// resolveCloudPathForRequest keeps an already-registered Cloud root when a
// relative link is followed from an open document. The location is still
// validated against that root so a document link cannot escape its workspace.
func resolveCloudPathForRequest(request codextea.SidebarDocumentRequest) (*resolvedCloudDocument, error) {
	if strings.TrimSpace(request.CloudRoot) == "" {
		return resolveCloudPath(request.Path, request.FileEnvironment)
	}
	environment := request.FileEnvironment
	if environment == nil || strings.TrimSpace(environment.EnvironmentID) == "" {
		return nil, errors.New("This link does not identify a Cloud computer.")
	}
	// When the TUI follows a link in an open Cloud tab, resolve against that
	// tab's root rather than rediscovering the environment's root list.
	parts := strings.SplitN(request.CloudRoot, "\x00", 2)
	if len(parts) == 2 {
		registered, ok := cloudPathURI(parts[1])
		if !ok || registered == nil {
			return nil, errors.New("File is outside this Cloud workspace.")
		}
		base := registered
		if parent, hasParent := registered.Parent(); hasParent {
			base = parent
		}
		resolvedPath, err := resolveCloudPreviewPath(request.Path, base)
		if err != nil {
			return nil, err
		}
		if resolvedPath.Equal(registered) || !resolvedPath.StartsWith(registered) {
			return nil, errors.New("File is outside this Cloud workspace.")
		}
		root := &cloudDocumentRoot{EnvironmentID: parts[0], Root: registered, RootURI: registered.String()}
		return &resolvedCloudDocument{Path: resolvedPath, Root: root, URI: resolvedPath.String(), Match: resolvedPath.NativePathString()}, nil
	}
	return resolveCloudPath(request.Path, environment)
}

// encodeCloudRoot is the stable tab identity returned to the TUI.
func encodeCloudRoot(root *cloudDocumentRoot) string {
	if root == nil {
		return ""
	}
	return strings.TrimSpace(root.EnvironmentID) + "\x00" + strings.TrimSpace(root.RootURI)
}

// newCloudSidebarDocumentHostForEndpoint opens a short-lived Cloud client for
// each preview so reading a file never occupies the conversation command queue.
func newCloudSidebarDocumentHostForEndpoint(ctx context.Context, endpoint *appserverdaemon.RemoteAppServerEndpoint) *sidebarDocumentHost {
	return &sidebarDocumentHost{read: func(request codextea.SidebarDocumentRequest) *sidebarDocument {
		document := newSidebarDocument(request.SourceThreadID, request.Path, request.Link, request.Location)
		transport, closeSession, err := cloudBackendTransport(ctx, endpoint)
		if err != nil {
			document.loaded("", errors.New("Cloud computer is no longer available."))
			return document
		}
		defer closeSession()
		return newCloudSidebarDocumentHost(ctx, transport).read(request)
	}}
}

// newCloudSidebarDocumentHost reads one bounded snapshot through the Cloud
// transport on every open/reload. Cloud tabs are snapshots: the app-server
// owns filesystem access on the originating computer and no local watcher is
// installed.
func newCloudSidebarDocumentHost(ctx context.Context, transport *cloudAppServerTransport) *sidebarDocumentHost {
	return &sidebarDocumentHost{read: func(request codextea.SidebarDocumentRequest) *sidebarDocument {
		document := newSidebarDocument(request.SourceThreadID, request.Path, request.Link, request.Location)
		if transport == nil {
			document.loaded("", errors.New("Cloud computer is no longer available."))
			return document
		}
		resolved, err := resolveCloudPathForRequest(request)
		if err != nil {
			document.loaded("", err)
			return document
		}
		document.path = resolved.URI
		document.cloudRoot = resolved.Root
		data, err := transport.ReadFilePreview(ctx, resolved.Root.EnvironmentID, resolved.Root.RootURI, resolved.URI, embeddedSidebarPreviewLimit)
		if err != nil {
			document.loaded("", cloudFilePreviewError(err))
			return document
		}
		document.loadedBytes(data)
		return document
	}}
}

// cloudFilePreviewError mirrors Rust's readable Cloud preview errors while
// keeping transport failures private.
func cloudFilePreviewError(err error) error {
	if err == nil {
		return nil
	}
	text := strings.TrimSpace(err.Error())
	switch text {
	case cloudFilePreviewUnavailable, cloudFilePreviewTooLarge:
		return err
	}
	var changed cloudbackend.CloudRecoverySignInChanged
	if errors.As(err, &changed) {
		return changed
	}
	return errors.New(cloudFilePreviewUnavailable)
}
