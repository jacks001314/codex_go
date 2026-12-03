package appserver

import (
	"os"
	"strings"
	"testing"

	"codex_go/config"
	"codex_go/tool"
	"codex_go/turn"
)

// environmentSelectorSurface builds the turn's tool surface for a config and a
// set of selected environments, and returns the router's registered specs plus
// the model-visible specs. The app server owns the effective config, so this is
// the only place the selector wording decision is observable.
func environmentSelectorSurface(t *testing.T, configBody string, environmentIDs ...string) (*tool.Registry, []tool.Spec) {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(config.ConfigPath(home), []byte(configBody), 0o600); err != nil {
		t.Fatalf("WriteFile(config) error = %v", err)
	}
	manager := NewEnvironmentManager(EnvironmentShellInfo{Name: "sh", Path: "/bin/sh"}, "/workspace")
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: "remote", ExecServerURL: "ws://127.0.0.1:1"}); err != nil {
		t.Fatalf("EnvironmentManager.Add() error = %v", err)
	}
	cwd := t.TempDir()
	router := NewRuntimeRouter(RuntimeServices{
		Config:      config.NewConfigService(home),
		Environment: manager,
		DefaultCWD:  cwd,
	})
	t.Cleanup(func() { _ = router.Close() })

	environments := make([]map[string]any, 0, len(environmentIDs))
	for _, id := range environmentIDs {
		environments = append(environments, map[string]any{"environmentId": id})
	}
	params := &turn.TurnStartParams{
		ThreadID:     "thread-environment-selector",
		Model:        defaultModelForAppTurn(),
		Environments: environments,
	}
	toolRouter, err := router.toolRouterForTurn(cwd, params, "turn-environment-selector")
	if err != nil {
		t.Fatalf("toolRouterForTurn() error = %v", err)
	}
	return toolRouter.Registry(), toolRouter.ModelVisibleSpecs()
}

// selectorDescription reads the `environment_id` description from a function
// tool spec, reporting whether the selector is declared at all.
func selectorDescription(t *testing.T, spec tool.Spec, name string) (string, bool) {
	t.Helper()
	properties, _ := spec.InputSchema["properties"].(map[string]any)
	selector, ok := properties["environment_id"].(map[string]any)
	if !ok {
		return "", false
	}
	description, _ := selector["description"].(string)
	return description, true
}

// Rust #54098/#65434: the app server turns `per_environment_context` into the
// turn's selector wording, and the selector itself follows the turn's
// selections. With two selections and the feature off the legacy text appears
// on the shell family, view_image, and the apply_patch grammar; with
// per_environment_context the selector keeps the "required" wording even for a
// single selection, while the apply_patch grammar only advertises the header
// line when a second environment makes it necessary.
func TestRuntimeRouterEnvironmentSelectorLikeRust(t *testing.T) {
	t.Run("multiple selections", func(t *testing.T) {
		// `remote` has an executor record, `starting` does not, so the turn has
		// two selections but only one usable environment.
		registry, specs := environmentSelectorSurface(t, "", "remote", "starting")

		nested, ok := registry.Spec(tool.PlainName(tool.DefaultExecCommandToolName))
		if !ok {
			t.Fatalf("nested %s spec missing", tool.DefaultExecCommandToolName)
		}
		if description, has := selectorDescription(t, nested, tool.DefaultExecCommandToolName); !has || description != tool.EnvironmentIDLegacyDescription {
			t.Fatalf("%s environment_id = %q, %t; want %q", tool.DefaultExecCommandToolName, description, has, tool.EnvironmentIDLegacyDescription)
		}

		viewImage, ok := modelVisibleSpecForTest(specs, tool.ViewImageToolName)
		if !ok {
			t.Fatalf("%s spec missing", tool.ViewImageToolName)
		}
		if description, has := selectorDescription(t, viewImage, tool.ViewImageToolName); !has || description != tool.EnvironmentIDLegacyDescription {
			t.Fatalf("%s environment_id = %q, %t; want %q", tool.ViewImageToolName, description, has, tool.EnvironmentIDLegacyDescription)
		}

		applyPatch, ok := modelVisibleSpecForTest(specs, tool.DefaultApplyPatchToolName)
		if !ok || applyPatch.Freeform == nil {
			t.Fatalf("apply_patch freeform spec missing")
		}
		if !strings.Contains(applyPatch.Freeform.Definition, "Environment ID") {
			t.Fatalf("apply_patch grammar omits the environment header for a multi-environment turn: %q", applyPatch.Freeform.Definition)
		}
	})

	t.Run("per environment context", func(t *testing.T) {
		registry, specs := environmentSelectorSurface(t, "[features]\nper_environment_context = true\n", "remote")

		nested, ok := registry.Spec(tool.PlainName(tool.DefaultExecCommandToolName))
		if !ok {
			t.Fatalf("nested %s spec missing", tool.DefaultExecCommandToolName)
		}
		if description, has := selectorDescription(t, nested, tool.DefaultExecCommandToolName); !has || description != tool.EnvironmentIDDescription {
			t.Fatalf("%s environment_id = %q, %t; want %q", tool.DefaultExecCommandToolName, description, has, tool.EnvironmentIDDescription)
		}

		viewImage, ok := modelVisibleSpecForTest(specs, tool.ViewImageToolName)
		if !ok {
			t.Fatalf("%s spec missing", tool.ViewImageToolName)
		}
		if description, has := selectorDescription(t, viewImage, tool.ViewImageToolName); !has || description != tool.EnvironmentIDDescription {
			t.Fatalf("%s environment_id = %q, %t; want %q", tool.ViewImageToolName, description, has, tool.EnvironmentIDDescription)
		}

		applyPatch, ok := modelVisibleSpecForTest(specs, tool.DefaultApplyPatchToolName)
		if !ok || applyPatch.Freeform == nil {
			t.Fatalf("apply_patch freeform spec missing")
		}
		if strings.Contains(applyPatch.Freeform.Definition, "Environment ID") {
			t.Fatalf("apply_patch grammar advertises the environment header with one selection: %q", applyPatch.Freeform.Definition)
		}
	})
}

func modelVisibleSpecForTest(specs []tool.Spec, name string) (tool.Spec, bool) {
	for _, spec := range specs {
		if spec.Name.Key() == name {
			return spec, true
		}
	}
	return tool.Spec{}, false
}
