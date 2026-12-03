package tui

import (
	"strconv"
	"strings"
)

// Rust parity: the syntax themes Rust bundles come from two-face (bat's theme
// set), whose `.tmTheme` selector lists style Markdown raw-text scopes. Go's
// syntax highlighting resolves bundled non-`.tmTheme` themes through Chroma
// approximations, which cannot express those selector lists, so the resolved
// foregrounds for the scopes the renderer asks about are recorded here.
//
// Generated from two-face 0.5.1 (bat 0.26.1) by resolving syntect's
// `Highlighter::style_mod_for_stack` for each scope - exactly what Rust's
// `foreground_style_for_scopes_with_theme` does - so regenerate this table when
// the Rust dependency changes.
//
// Value encoding: "#rrggbb" for a truecolor theme, "ansi:N" for a theme that
// carries an ANSI palette index (bat encodes the index in the colour alpha), and
// "" when the theme styles no foreground for the scope, in which case Rust falls
// through to the next scope and finally to its own fallback.

// batRawInlineForegrounds records Rust's MarkdownStyles::code foregrounds,
// resolved from `markup.inline.raw.string.markdown` (which catppuccin styles as
// inline-code text) and `markup.raw.inline.markdown` (which the other bat themes
// style).
type batRawInlineForegrounds struct {
	InlineCode string
	InlineRaw  string
}

var batThemeRawInlineForegrounds = map[string]batRawInlineForegrounds{
	"ansi":                    {InlineRaw: "ansi:2"},
	"base16":                  {InlineRaw: "ansi:2"},
	"base16-eighties-dark":    {InlineRaw: "#99cc99"},
	"base16-mocha-dark":       {InlineRaw: "#beb55b"},
	"base16-ocean-dark":       {InlineRaw: "#a3be8c"},
	"base16-ocean-light":      {InlineRaw: "#a3be8c"},
	"base16-256":              {InlineRaw: "ansi:2"},
	"catppuccin-frappe":       {InlineCode: "#a6d189"},
	"catppuccin-latte":        {InlineCode: "#40a02b"},
	"catppuccin-macchiato":    {InlineCode: "#a6da95"},
	"catppuccin-mocha":        {InlineCode: "#a6e3a1"},
	"coldark-cold":            {InlineCode: "#006d6d", InlineRaw: "#006d6d"},
	"coldark-dark":            {InlineCode: "#66cccc", InlineRaw: "#66cccc"},
	"dark-neon":               {InlineRaw: "#578bb3"},
	"dracula":                 {},
	"github":                  {},
	"gruvbox-dark":            {InlineRaw: "#fabd2f"},
	"gruvbox-light":           {InlineRaw: "#b57614"},
	"inspired-github":         {},
	"1337":                    {},
	"monokai-extended":        {},
	"monokai-extended-bright": {},
	"monokai-extended-light":  {},
	"monokai-extended-origin": {},
	"nord":                    {InlineRaw: "#8fbcbb"},
	"one-half-dark":           {InlineRaw: "#98c379"},
	"one-half-light":          {InlineRaw: "#50a14f"},
	"solarized-dark":          {},
	"solarized-light":         {},
	"sublime-snazzy":          {},
	"two-dark":                {InlineRaw: "#98c379"},
	"zenburn":                 {InlineRaw: "#fed6af"},
}

// batThemeMarkupForegrounds records Markdown prose foregrounds from the
// Catppuccin bat themes. Their selectors use broad scopes such as
// `markup.bold`, which Chroma's token approximation does not preserve.
type batThemeMarkupForegrounds struct {
	Bold       string
	Italic     string
	Link       string
	Heading    string
	HeadingOne string
	HeadingTwo string
	Quote      string
	Bullet     string
}

var batThemeMarkupForegroundTable = map[string]batThemeMarkupForegrounds{
	"catppuccin-frappe": {
		Bold: "#e78284", Italic: "#e78284", Link: "#8caaee", Heading: "#e5c890",
		HeadingOne: "#e78284", HeadingTwo: "#ef9f76", Quote: "#f5c2e7", Bullet: "#81c8be",
	},
	"catppuccin-latte": {
		Bold: "#d20f39", Italic: "#d20f39", Link: "#1e66f5", Heading: "#df8e1d",
		HeadingOne: "#d20f39", HeadingTwo: "#fe640b", Quote: "#ea76cb", Bullet: "#179299",
	},
	"catppuccin-macchiato": {
		Bold: "#ed8796", Italic: "#ed8796", Link: "#8aadf4", Heading: "#eed49f",
		HeadingOne: "#ed8796", HeadingTwo: "#f5a97f", Quote: "#f5c2e7", Bullet: "#8bd5ca",
	},
	"catppuccin-mocha": {
		Bold: "#f38ba8", Italic: "#f38ba8", Link: "#89b4fa", Heading: "#f9e2af",
		HeadingOne: "#f38ba8", HeadingTwo: "#fab387", Quote: "#f5c2e7", Bullet: "#94e2d5",
	},
}

func batThemeMarkupForeground(themeID string, scope string) (TerminalColor, bool, bool) {
	foregrounds, known := batThemeMarkupForegroundTable[themeID]
	if !known {
		return TerminalColor{}, false, false
	}
	var value string
	switch scope {
	case "markup.bold.markdown":
		value = foregrounds.Bold
	case "markup.italic.markdown":
		value = foregrounds.Italic
	case "markup.underline.link.markdown":
		value = foregrounds.Link
	case "markup.heading.markdown":
		value = foregrounds.Heading
	case "markup.heading.1.markdown":
		value = foregrounds.HeadingOne
	case "markup.heading.2.markdown":
		value = foregrounds.HeadingTwo
	case "markup.heading.3.markdown", "markup.heading.4.markdown", "markup.heading.5.markdown", "markup.heading.6.markdown":
		value = foregrounds.Heading
	case "markup.quote.markdown":
		value = foregrounds.Quote
	case "markup.list.bullet.markdown":
		value = foregrounds.Bullet
	default:
		return TerminalColor{}, false, false
	}
	colour, ok := batRawInlineColor(value)
	return colour, ok, true
}

// batThemeRawInlineForeground resolves one of the raw-inline scopes for a
// bundled bat theme. known reports whether the theme is part of the bat bundle,
// so an unstyled scope stops the search instead of falling back to a Chroma
// approximation the theme never defined.
func batThemeRawInlineForeground(themeID string, scope string) (TerminalColor, bool, bool) {
	foregrounds, known := batThemeRawInlineForegrounds[themeID]
	if !known {
		return TerminalColor{}, false, false
	}
	var value string
	switch scope {
	case "markup.inline.raw.string.markdown":
		value = foregrounds.InlineCode
	case "markup.raw.inline.markdown":
		value = foregrounds.InlineRaw
	default:
		return TerminalColor{}, false, false
	}
	colour, ok := batRawInlineColor(value)
	return colour, ok, true
}

func batRawInlineColor(value string) (TerminalColor, bool) {
	if value == "" {
		return TerminalColor{}, false
	}
	if encoded, found := strings.CutPrefix(value, "ansi:"); found {
		parsed, err := strconv.Atoi(encoded)
		if err != nil || parsed < 0 || parsed > 255 {
			return TerminalColor{}, false
		}
		index := uint8(parsed)
		return TerminalColor{Index: &index}, true
	}
	return themeForegroundColor(value)
}
