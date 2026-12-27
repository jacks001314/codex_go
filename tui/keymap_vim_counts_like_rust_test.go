package tui

import (
	"strings"
	"testing"
)

func TestKeymapVimCountDigitsReservedLikeRust(t *testing.T) {
	cases := []struct {
		context string
		action  string
		binding string
		want    string
	}{
		{"vim_normal", "move_left", "1", "plain digits 1-9 are reserved for Vim counts"},
		{"vim_normal", "move_left", "9", "plain digits 1-9 are reserved for Vim counts"},
		{"vim_operator", "motion_left", "5", "plain digits 1-9 are reserved for Vim counts"},
		{"vim_search", "forward", "3", "plain digits 1-9 are reserved for Vim counts"},
		{"vim_normal", "move_left", "0 z", "plain digit prefixes 0-9 are reserved for Vim counts"},
		{"vim_operator", "motion_left", "9 z", "plain digit prefixes 0-9 are reserved for Vim counts"},
		{"vim_search", "forward", "0 z", "plain digit prefixes 0-9 are reserved for Vim counts"},
		{"vim_text_object", "word", "0 z", "plain digit prefixes 0-9 are reserved for Vim counts"},
	}
	for _, tc := range cases {
		t.Run(tc.context+"."+tc.action+"/"+tc.binding, func(t *testing.T) {
			config := NewKeymapConfig()
			if err := config.Set(tc.context, tc.action, []string{tc.binding}); err != nil {
				t.Fatal(err)
			}
			err := config.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate() error = %v, want %q", err, tc.want)
			}
		})
	}

	for _, spec := range []struct {
		context string
		action  string
		binding string
	}{
		{"vim_normal", "move_line_start", "0"},
		{"vim_operator", "motion_line_start", "0"},
		{"vim_normal", "move_left", "ctrl-1"},
		{"vim_normal", "move_left", "ctrl-0 z"},
		{"vim_normal", "move_left", "g 1"},
		{"vim_normal", "move_left", "g 0"},
		{"vim_text_object", "word", "0"},
		{"vim_text_object", "word", "1"},
		{"list", "move_up", "1"},
	} {
		t.Run("allowed/"+spec.context+"."+spec.action+"/"+spec.binding, func(t *testing.T) {
			config := NewKeymapConfig()
			if err := config.Set(spec.context, spec.action, []string{spec.binding}); err != nil {
				t.Fatal(err)
			}
			if err := config.Validate(); err != nil {
				t.Fatalf("Validate() rejected allowed binding: %v", err)
			}
		})
	}
}
