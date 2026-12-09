package tool

import (
	"testing"
)

// TestRegisterCoreHandlersDefersCurrentTimeToolLikeRust covers Rust #66580's
// `add_with_exposure`: a deferred clock is not part of the model's initial tool
// list, stays callable from nested Code Mode scripts, and is discoverable
// through ALL_TOOLS.
func TestRegisterCoreHandlersDefersCurrentTimeToolLikeRust(t *testing.T) {
	clock := NamespacedName(clockToolNamespace, currentTimeToolName)
	build := func(t *testing.T, exposure Exposure) *Registry {
		t.Helper()
		registry := NewRegistry()
		if err := RegisterCoreHandlersWithOptions(registry, &CoreHandlerOptions{
			EnableCurrentTime:   true,
			CurrentTimeExposure: exposure,
		}); err != nil {
			t.Fatalf("RegisterCoreHandlersWithOptions() error = %v", err)
		}
		return registry
	}

	direct := build(t, "")
	if !specsContainTool(direct.ModelVisibleSpecs(), clock) {
		t.Fatal("direct clock is missing from the model-visible tools")
		if specsContainTool(direct.DiscoverableSpecs(), clock) {
			t.Fatal("direct clock is listed as deferred")
		}
	}

	deferred := build(t, ExposureDiscoverable)
	if specsContainTool(deferred.ModelVisibleSpecs(), clock) {
		t.Fatal("deferred clock is still advertised up front")
	}
	if !specsContainTool(deferred.DiscoverableSpecs(), clock) {
		t.Fatal("deferred clock is missing from the discoverable tools")
	}
	spec, ok := deferred.Spec(clock)
	if !ok {
		t.Fatal("deferred clock is not registered")
	}
	if !IsCodeModeAvailable(spec.Exposure) || !IsDeferred(spec.Exposure) {
		t.Fatalf("deferred clock exposure = %q, want a deferred Code Mode tool", spec.Exposure)
	}
	if _, ok := deferred.Lookup(clock); !ok {
		t.Fatal("deferred clock cannot be dispatched")
	}
	// Deferring the clock must not change the rest of the core surface.
	for _, name := range []ToolName{NamespacedName(clockToolNamespace, "sleep")} {
		if _, ok := deferred.Lookup(name); ok {
			t.Fatalf("%s unexpectedly registered for a current-time-only plan", name.Key())
		}
	}
	if !specsContainTool(deferred.ModelVisibleSpecs(), PlainName("request_user_input")) {
		t.Fatalf("request_user_input left the model-visible tools: %#v", deferred.ModelVisibleSpecs())
	}
}

func specsContainTool(specs []Spec, name ToolName) bool {
	for _, spec := range specs {
		if spec.Name.Key() == name.Key() {
			return true
		}
	}
	return false
}
