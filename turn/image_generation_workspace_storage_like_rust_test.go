package turn

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"codex_go/codexapi"
	"codex_go/model"
	"codex_go/tool"
)

const imageGenerationWorkspaceFixture = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

func imageGenerationWorkspaceTestHandler(t *testing.T, options *ImageGenerationOptions) (*ImageGenerationHandler, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(codexapi.ImageResponse{Data: []codexapi.ImageData{{B64JSON: imageGenerationWorkspaceFixture}}})
	}))
	options.SessionID = "thread-workspace"
	if options.Provider.BaseURL == "" {
		options.Provider = model.APIProvider{BaseURL: server.URL + "/api/codex"}
	}
	if len(options.Auth.Headers) == 0 {
		options.Auth = model.BearerAuthHeaders("image-token", "", false)
	}
	options.HTTPClient = server.Client()
	return NewImageGenerationHandler(options), server
}

// Rust #68998: tools.image_generation.storage = "workspace" saves below
// `generated_images` in the executor working directory instead of CODEX_HOME.
func TestImageGenerationWorkspaceStorageSavesInExecutorCwdLikeRust(t *testing.T) {
	workspace := t.TempDir()
	codexHome := t.TempDir()
	handler, server := imageGenerationWorkspaceTestHandler(t, &ImageGenerationOptions{
		CodexHome:        codexHome,
		WorkspaceStorage: true,
		LocalCWD:         workspace,
	})
	defer server.Close()
	output, err := handler.Execute(context.Background(), &tool.Invocation{
		CallID:   "call-ws",
		ToolName: tool.NamespacedName(ImageGenerationNamespace, ImageGenerationToolName),
		Payload: tool.Payload{
			Kind:      tool.PayloadFunction,
			Arguments: `{"prompt":"draw a pixel"}`,
		},
	})
	if err != nil || output == nil || !output.Success {
		t.Fatalf("output = %#v, err = %v", output, err)
	}
	savedPath, _ := output.Data["savedPath"].(string)
	want := filepath.Join(workspace, "generated_images", "call-ws.png")
	if savedPath != want {
		t.Fatalf("saved path = %q, want %q", savedPath, want)
	}
	saved, err := os.ReadFile(savedPath)
	if err != nil {
		t.Fatalf("read saved image: %v", err)
	}
	decoded, err := base64.StdEncoding.DecodeString(imageGenerationWorkspaceFixture)
	if err != nil || string(saved) != string(decoded) {
		t.Fatalf("saved bytes do not match the generated image: %v", err)
	}
	if _, err := os.Stat(filepath.Join(codexHome, "generated_images")); !os.IsNotExist(err) {
		t.Fatalf("CODEX_HOME generated_images exists after workspace save: %v", err)
	}
}

// Rust #68998: a failed workspace write still returns the image without a
// saved path and never falls back to CODEX_HOME.
func TestImageGenerationWorkspaceStorageSkipsCodexHomeFallbackLikeRust(t *testing.T) {
	workspace := t.TempDir()
	codexHome := t.TempDir()
	// A regular file where the directory would go makes the executor write fail.
	if err := os.WriteFile(filepath.Join(workspace, "generated_images"), []byte("blocked"), 0o600); err != nil {
		t.Fatalf("seed blocked output directory: %v", err)
	}
	handler, server := imageGenerationWorkspaceTestHandler(t, &ImageGenerationOptions{
		CodexHome:        codexHome,
		WorkspaceStorage: true,
		LocalCWD:         workspace,
	})
	defer server.Close()
	output, err := handler.Execute(context.Background(), &tool.Invocation{
		CallID:   "call-ws-denied",
		ToolName: tool.NamespacedName(ImageGenerationNamespace, ImageGenerationToolName),
		Payload: tool.Payload{
			Kind:      tool.PayloadFunction,
			Arguments: `{"prompt":"draw a pixel"}`,
		},
	})
	if err != nil || output == nil || !output.Success {
		t.Fatalf("output = %#v, err = %v", output, err)
	}
	if savedPath, _ := output.Data["savedPath"].(string); savedPath != "" {
		t.Fatalf("saved path = %q, want empty on denied workspace write", savedPath)
	}
	if _, err := os.Stat(filepath.Join(codexHome, "generated_images")); !os.IsNotExist(err) {
		t.Fatalf("CODEX_HOME generated_images created as fallback: %v", err)
	}
}
