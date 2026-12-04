package turn

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"codex_go/tool"
)

// multiEnvImageProvider resolves the two remote environments an edit names.
type multiEnvImageProvider map[string]*remoteEnvironmentFileSystemFake

func (p multiEnvImageProvider) FileSystemFor(environmentID string) (tool.EnvironmentFileSystem, bool) {
	fileSystem, ok := p[environmentID]
	if !ok {
		return nil, false
	}
	return fileSystem, true
}

// imageGenerationReferenceArgs decodes the model-facing arguments the way the
// handler does, so the custom entry shape is exercised.
func imageGenerationReferenceArgs(t *testing.T, arguments string) *imageGenerationArgs {
	t.Helper()
	var args imageGenerationArgs
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		t.Fatalf("decode arguments: %v", err)
	}
	return &args
}

// TestImageGenerationReadsReferencesPerEnvironmentLikeRust pins Rust #65589:
// two environments can hold different images at the same path, and each
// reference is read from the environment it names, in input order.
func TestImageGenerationReadsReferencesPerEnvironmentLikeRust(t *testing.T) {
	first := newRemoteEnvironmentFileSystemFake("/work")
	second := newRemoteEnvironmentFileSystemFake("/work")
	first.files[first.key("/work/shared.png")] = []byte("first-environment-image")
	second.files[second.key("/work/shared.png")] = []byte("second-environment-image")
	handler := NewImageGenerationHandler(&ImageGenerationOptions{
		PerEnvironmentContext: true,
		EnvironmentCheck: &tool.UnifiedExecEnvironmentCheck{
			SelectedEnvironmentIDs: []string{"remote-1", "remote-2"},
			ReadyEnvironmentCount:  2,
		},
		EnvironmentFileSystems: multiEnvImageProvider{"remote-1": first, "remote-2": second},
		LocalCWD:               "/work",
	})
	args := imageGenerationReferenceArgs(t, `{
		"prompt": "edit both",
		"referenced_image_paths": [
			{"environment_id": "remote-1", "path": "/work/shared.png"},
			{"environment_id": "remote-2", "path": "/work/shared.png"}
		]
	}`)
	if err := handler.validateReferencedImagePaths(args.ReferencedImagePaths); err != nil {
		t.Fatalf("validateReferencedImagePaths() error = %v", err)
	}
	request, inputImages, err := handler.requestForArgs(context.Background(), args)
	if err != nil {
		t.Fatalf("requestForArgs() error = %v", err)
	}
	if request.kind != imageGenerationRequestEdit || len(request.edit.Images) != 2 {
		t.Fatalf("request = %#v", request)
	}
	if len(inputImages) != 2 || inputImages[0].Path != "/work/shared.png" || inputImages[1].Path != "/work/shared.png" {
		t.Fatalf("input images = %#v", inputImages)
	}
	wantFirst := fmt.Sprintf("%x", sha256.Sum256([]byte("first-environment-image")))
	wantSecond := fmt.Sprintf("%x", sha256.Sum256([]byte("second-environment-image")))
	if inputImages[0].SHA256 != wantFirst || inputImages[1].SHA256 != wantSecond {
		t.Fatalf("identities = %#v, want %q then %q", inputImages, wantFirst, wantSecond)
	}
	if request.edit.Images[0].ImageURL == request.edit.Images[1].ImageURL {
		t.Fatal("both references produced the same bytes; the environment was ignored")
	}
	if len(first.reads) != 1 || len(second.reads) != 1 {
		t.Fatalf("environment reads = %d and %d, want one each", len(first.reads), len(second.reads))
	}
}

// TestImageGenerationRequiresEnvironmentWithMultipleLikeRust pins the omitted-ID
// rule: one attached environment supplies the default, several do not.
func TestImageGenerationRequiresEnvironmentWithMultipleLikeRust(t *testing.T) {
	first := newRemoteEnvironmentFileSystemFake("/work")
	second := newRemoteEnvironmentFileSystemFake("/work")
	first.files[first.key("/work/shared.png")] = []byte("first")
	second.files[second.key("/work/shared.png")] = []byte("second")
	multiple := NewImageGenerationHandler(&ImageGenerationOptions{
		PerEnvironmentContext: true,
		EnvironmentCheck: &tool.UnifiedExecEnvironmentCheck{
			SelectedEnvironmentIDs: []string{"remote-1", "remote-2"},
			ReadyEnvironmentCount:  2,
		},
		EnvironmentFileSystems: multiEnvImageProvider{"remote-1": first, "remote-2": second},
		LocalCWD:               "/work",
	})
	args := imageGenerationReferenceArgs(t, `{"prompt":"edit","referenced_image_paths":[{"path":"/work/shared.png"}]}`)
	_, _, err := multiple.requestForArgs(context.Background(), args)
	if err == nil || !strings.Contains(err.Error(), "environment_id is required when multiple environments are selected") {
		t.Fatalf("multi-environment reference error = %v", err)
	}

	sole := NewImageGenerationHandler(&ImageGenerationOptions{
		PerEnvironmentContext: true,
		EnvironmentCheck: &tool.UnifiedExecEnvironmentCheck{
			SelectedEnvironmentIDs: []string{"remote-1"},
			ReadyEnvironmentCount:  1,
		},
		EnvironmentFileSystems: multiEnvImageProvider{"remote-1": first},
		LocalCWD:               "/work",
	})
	if _, _, err := sole.requestForArgs(context.Background(), args); err != nil {
		t.Fatalf("sole-environment reference error = %v", err)
	}
}

// TestImageGenerationReferenceShapesLikeRust pins the two argument shapes: the
// selected schema decides which one is accepted.
func TestImageGenerationReferenceShapesLikeRust(t *testing.T) {
	qualified := imageGenerationReferenceArgs(t, `{"prompt":"edit","referenced_image_paths":[{"path":"/work/a.png"}]}`)
	legacy := imageGenerationReferenceArgs(t, `{"prompt":"edit","referenced_image_paths":["/work/a.png"]}`)
	legacyHandler := NewImageGenerationHandler(&ImageGenerationOptions{})
	if err := legacyHandler.validateReferencedImagePaths(legacy.ReferencedImagePaths); err != nil {
		t.Fatalf("legacy paths rejected: %v", err)
	}
	if err := legacyHandler.validateReferencedImagePaths(qualified.ReferencedImagePaths); err == nil {
		t.Fatal("legacy schema accepted the qualified object shape")
	}
	perEnvironment := NewImageGenerationHandler(&ImageGenerationOptions{PerEnvironmentContext: true})
	if err := perEnvironment.validateReferencedImagePaths(qualified.ReferencedImagePaths); err != nil {
		t.Fatalf("qualified paths rejected: %v", err)
	}
	if err := perEnvironment.validateReferencedImagePaths(legacy.ReferencedImagePaths); err == nil {
		t.Fatal("per-environment schema accepted bare path strings")
	}
	tooMany := &imageGenerationArgs{ReferencedImagePaths: make([]imageGenerationReferencedImage, imageGenerationMaxEditImages+1)}
	if err := legacyHandler.validateReferencedImagePaths(tooMany.ReferencedImagePaths); err == nil {
		t.Fatalf("list longer than %d accepted", imageGenerationMaxEditImages)
	}
}

// TestImageGenerationSchemaPerEnvironmentLikeRust pins the advertised schema:
// entries carry the environment selector and the absolute path, and the legacy
// shape stays a plain string list.
func TestImageGenerationSchemaPerEnvironmentLikeRust(t *testing.T) {
	properties := imageGenerationSchema(false, true)["properties"].(map[string]any)
	paths := properties["referenced_image_paths"].(map[string]any)
	items := paths["items"].(map[string]any)
	if items["type"] != "object" {
		t.Fatalf("per-environment items = %#v", items)
	}
	entryProperties := items["properties"].(map[string]any)
	if _, ok := entryProperties["environment_id"]; !ok {
		t.Fatalf("environment_id selector missing: %#v", entryProperties)
	}
	if _, ok := entryProperties["path"]; !ok {
		t.Fatalf("path field missing: %#v", entryProperties)
	}
	if required, _ := items["required"].([]string); len(required) != 1 || required[0] != "path" {
		t.Fatalf("required = %#v, want the path only", items["required"])
	}
	legacyItems := imageGenerationSchema(false, false)["properties"].(map[string]any)["referenced_image_paths"].(map[string]any)["items"].(map[string]any)
	if legacyItems["type"] != "string" {
		t.Fatalf("legacy items = %#v", legacyItems)
	}
}
