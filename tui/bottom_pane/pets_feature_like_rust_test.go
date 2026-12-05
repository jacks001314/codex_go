package bottompane

import (
	"testing"

	codextui "codex_go/tui"
)

func TestPetsCommandCatalogHonorsEffectiveFeatureLikeRust(t *testing.T) {
	disabled := BuiltinCommandFlags{PetsCommandEnabled: false}
	for _, item := range BuiltinsForInput(disabled) {
		if item.Command == codextui.CommandPets {
			t.Fatalf("disabled pets command leaked into catalog: %#v", item)
		}
	}
	for _, name := range []string{"pets", "pet"} {
		if item, ok := FindBuiltinCommand(name, disabled); ok {
			t.Fatalf("disabled pets name %q resolved to %#v", name, item)
		}
	}

	enabled := BuiltinCommandFlags{PetsCommandEnabled: true}
	for _, name := range []string{"pets", "pet"} {
		item, ok := FindBuiltinCommand(name, enabled)
		if !ok || item.Command != codextui.CommandPets {
			t.Fatalf("enabled pets name %q = %#v, ok=%v", name, item, ok)
		}
	}
}
