package tea

import (
	"strings"

	"github.com/charmbracelet/x/ansi"

	codextui "codex_go/tui"
	"codex_go/tui/markdown"
	"codex_go/utils"
)

// renderStartupTooltipLines renders the fullscreen startup tip beneath the
// session header. Rust #47954 keeps the styled Markdown link and wraps on narrow
// terminals instead of rendering the tip as one composer-row hint.
func renderStartupTooltipLines(template string, width int, keymap *codextui.KeymapConfig, themeID string, cwd string) []string {
	if strings.TrimSpace(template) == "" || width <= 2 {
		return nil
	}
	tip, ok := codextui.RenderTooltip(template, keymap)
	if !ok {
		return nil
	}
	rendered, err := markdown.RenderWithThemeCwd("**Tip:** "+tip, width-2, themeID, cwd)
	if err != nil {
		return nil
	}
	rendered = strings.ReplaceAll(rendered, "\r\n", "\n")
	lines := make([]string, 0, 3)
	for _, line := range strings.Split(rendered, "\n") {
		line = strings.TrimRight(line, " ")
		if strings.TrimSpace(utils.StripANSI(line)) == "" {
			continue
		}
		plain := ansi.Strip(line)
		if urlStart := strings.Index(plain, "https://"); urlStart > 0 {
			prefixWidth := ansi.StringWidth(plain[:urlStart])
			if ansi.StringWidth(plain[urlStart:]) > width-2 {
				prefix := strings.TrimRight(ansi.Cut(line, 0, prefixWidth), " ")
				if strings.TrimSpace(ansi.Strip(prefix)) != "" {
					lines = append(lines, "  "+prefix)
				}
				line = ansi.Cut(line, prefixWidth, ansi.StringWidth(plain))
			}
		}
		// Rust preserves a bare URL as one Markdown token. The two-column
		// transcript indent then lets the terminal wrap an over-wide tail at
		// the physical edge, with continuation starting in column zero. Go's
		// viewport clips before painting, so materialize that terminal wrap.
		firstWidth := width - 2
		plainWidth := ansi.StringWidth(line)
		if plainWidth <= firstWidth {
			lines = append(lines, "  "+line)
			continue
		}
		lines = append(lines, "  "+ansi.Cut(line, 0, firstWidth))
		for start := firstWidth; start < plainWidth; start += width {
			lines = append(lines, ansi.Cut(line, start, min(start+width, plainWidth)))
		}
	}
	return lines
}
