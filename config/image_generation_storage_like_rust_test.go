package config

import (
	"strings"
	"testing"
)

// Rust #68998: `tools.image_generation.storage` defaults to `codex_home` and
// accepts `workspace`; unknown variants are rejected by serde.
func TestImageGenerationStorageConfigLikeRust(t *testing.T) {
	cases := []struct {
		name string
		toml string
		want string
	}{
		{name: "absent", toml: "", want: "codex_home"},
		{name: "empty table", toml: "[tools.image_generation]\n", want: "codex_home"},
		{name: "explicit codex_home", toml: "[tools.image_generation]\nstorage = \"codex_home\"\n", want: "codex_home"},
		{name: "workspace", toml: "[tools.image_generation]\nstorage = \"workspace\"\n", want: "workspace"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			values, err := ParseConfigDocumentValues([]byte(tc.toml))
			if err != nil {
				t.Fatalf("ParseConfigDocumentValues() error = %v", err)
			}
			if err := ValidateConfigValues(values); err != nil {
				t.Fatalf("ValidateConfigValues() error = %v", err)
			}
			if got := (&Config{Values: values}).ImageGenerationStorage(); got != tc.want {
				t.Fatalf("ImageGenerationStorage() = %q, want %q", got, tc.want)
			}
		})
	}

	invalid, err := ParseConfigDocumentValues([]byte("[tools.image_generation]\nstorage = \"disk\"\n"))
	if err != nil {
		t.Fatalf("ParseConfigDocumentValues(invalid) error = %v", err)
	}
	err = ValidateConfigValues(invalid)
	want := "unknown variant `disk`, expected `codex_home` or `workspace`\nin `tools.image_generation.storage`"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("ValidateConfigValues(invalid) = %v, want %q", err, want)
	}
}
