package config

import (
	"os"
	"testing"
)

// Rust #65216: `tui.max_conversation_width` is an Option<u16> with a
// field-level deserializer (`deserialize_max_conversation_width`) that rejects
// anything below 20 columns with its own message.
func TestValidateMaxConversationWidthLikeRust(t *testing.T) {
	tests := []struct {
		name string
		toml string
		want string
	}{
		{
			name: "unset uses the available width",
			toml: "[tui]\n",
			want: "",
		},
		{
			name: "columns are accepted",
			toml: "[tui]\nmax_conversation_width = 80\n",
			want: "",
		},
		{
			name: "the minimum itself is accepted",
			toml: "[tui]\nmax_conversation_width = 20\n",
			want: "",
		},
		{
			name: "u16 maximum is accepted",
			toml: "[tui]\nmax_conversation_width = 65535\n",
			want: "",
		},
		{
			name: "below the minimum reports the custom message",
			toml: "[tui]\nmax_conversation_width = 19\n",
			want: "tui.max_conversation_width must be at least 20 columns\nin `tui.max_conversation_width`",
		},
		{
			name: "zero is below the minimum",
			toml: "[tui]\nmax_conversation_width = 0\n",
			want: "tui.max_conversation_width must be at least 20 columns\nin `tui.max_conversation_width`",
		},
		{
			name: "above u16 is an invalid value",
			toml: "[tui]\nmax_conversation_width = 70000\n",
			want: "invalid value: integer `70000`, expected u16\nin `tui.max_conversation_width`",
		},
		{
			name: "wrong type",
			toml: "[tui]\nmax_conversation_width = \"80\"\n",
			want: "invalid type: string \"80\", expected u16\nin `tui.max_conversation_width`",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			values, err := ParseConfigDocumentValues([]byte(tc.toml))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			err = ValidateConfigValues(values)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected rejection: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected rejection, got nil")
			}
			if got := err.Error(); got != tc.want {
				t.Fatalf("message mismatch\n got: %q\nwant: %q", got, tc.want)
			}
		})
	}
}

// The strict `[tui]` unknown-key check (#50525) must accept the cap, and a
// document that sets it must load into the effective values.
func TestStrictTuiConfigAcceptsMaxConversationWidthLikeRust(t *testing.T) {
	if _, ok := knownTuiConfigFields["max_conversation_width"]; !ok {
		t.Fatal("strict [tui] validation would reject a key Rust accepts")
	}
	dir := t.TempDir()
	if err := os.WriteFile(ConfigPath(dir), []byte("[tui]\nmax_conversation_width = 80\n"), 0o600); err != nil {
		t.Fatalf("WriteFile returned error: %v", err)
	}
	cfg, err := LoadEffectiveWithOptions(dir, &EffectiveOptions{StrictConfig: true})
	if err != nil {
		t.Fatalf("LoadEffectiveWithOptions returned error: %v", err)
	}
	tuiTable, _ := cfg.Values["tui"].(map[string]any)
	if tuiTable == nil {
		t.Fatalf("effective config lost the tui table: %#v", cfg.Values["tui"])
	}
	if width, ok := tuiTable["max_conversation_width"]; !ok || width != int64(80) {
		t.Fatalf("tui.max_conversation_width = %#v, want 80", width)
	}
}
