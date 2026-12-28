package tea

import (
	"fmt"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"

	codextui "codex_go/tui"
)

// secondaryFooterStyle returns Rust's `secondary_text_style()` as a lipgloss
// style. With no terminal palette both foreground halves are unknown and the
// style stays empty, so footer padding keeps the terminal's default colours.
func secondaryFooterStyle() lipgloss.Style {
	return lipglossStyleForTerminalColor(codextui.SecondaryTextStyle(codextui.DetectStdoutColorLevel()).Foreground)
}

// accentFooterStyle returns Rust's shared UI accent used by shortcut labels.
// It is deliberately separate from the active syntax theme's codex.accent:
// Catppuccin has no codex.accent entry, while Rust still paints these labels
// with style::accent_color().
func accentFooterStyle() lipgloss.Style {
	level := codextui.DetectStdoutColorLevel()
	var background *codextui.RGB
	if terminalBackground, ok := codextui.DefaultBackgroundRGB(); ok {
		background = &terminalBackground
	}
	return lipglossStyleForTerminalColor(codextui.AccentColorFor(background, level))
}

func lipglossStyleForTerminalColor(color codextui.TerminalColor) lipgloss.Style {
	switch {
	case color.Index != nil:
		return lipgloss.NewStyle().Foreground(lipgloss.Color(strconv.Itoa(int(*color.Index))))
	case color.RGB != nil:
		return lipgloss.NewStyle().Foreground(lipgloss.Color(
			fmt.Sprintf("#%02x%02x%02x", color.RGB.R, color.RGB.G, color.RGB.B),
		))
	default:
		return lipgloss.NewStyle()
	}
}

func footerSecondarySGR() string {
	level := codextui.DetectStdoutColorLevel()
	return codextui.SGRForStyleQuiet(codextui.SecondaryTextStyle(level), level)
}

// footerKeyHintSGR mirrors Rust's key_hint_style: a bold key label using the
// terminal foreground (blended toward a known light background).
func footerKeyHintSGR() string {
	level := codextui.DetectStdoutColorLevel()
	spec := codextui.StyleSpec{Bold: true}
	foreground, foregroundKnown := codextui.DefaultTerminalForeground()
	background, backgroundKnown := codextui.DefaultTerminalBackground()
	if foregroundKnown && backgroundKnown && codextui.IsLight(background) {
		preferred := codextui.TerminalColor{RGB: ptrRGB(codextui.BlendRGB(foreground, background, 0.85))}
		spec.Foreground = codextui.ReadableColorOn(preferred, nil, level)
	}
	return codextui.SGRForStyleQuiet(spec, level)
}

func footerWarningSGR() string {
	level := codextui.DetectStdoutColorLevel()
	preferred := codextui.RGB{R: 196, G: 167, B: 103}
	var background *codextui.RGB
	if terminalBG, ok := codextui.DefaultTerminalBackground(); ok {
		background = &terminalBG
		if codextui.IsLight(terminalBG) {
			preferred = codextui.RGB{R: 139, G: 98, B: 20}
		}
	}
	return codextui.SGRForStyleQuiet(codextui.StyleSpec{
		Foreground: codextui.ContrastForeground(preferred, background, level),
	}, level)
}

func ptrRGB(color codextui.RGB) *codextui.RGB {
	return &color
}

func paintFooterText(text string, sgr string) string {
	if text == "" || sgr == "" {
		return text
	}
	return sgr + text + "\x1b[0m"
}

// renderPassiveFooterLine paints the passive footer's semantic spans. Labels
// use secondary text, key labels are bold, and the retained-warning count uses
// the muted amber warning style. Indentation and alignment gaps therefore stay
// on the terminal foreground when no palette is available.
func renderPassiveFooterLine(line string) string {
	if line == "" {
		return ""
	}
	if index := strings.LastIndex(line, "\u26a0 "); index >= 0 {
		prefix := line[:index+len("\u26a0 ")]
		rest := line[index+len("\u26a0 "):]
		count := rest
		suffix := ""
		if separator := strings.Index(rest, " \u00b7 "); separator >= 0 {
			count = rest[:separator]
			suffix = rest[separator:]
		}
		return renderFooterHintText(prefix) +
			paintFooterText(count, footerWarningSGR()) +
			renderFooterHintText(suffix)
	}
	return renderFooterHintText(line)
}

func renderFooterHintText(text string) string {
	if text == "" {
		return ""
	}
	secondarySGR := footerSecondarySGR()
	keySGR := footerKeyHintSGR()
	// Passive rows normally use the secondary-text dot joiner. Persistent goal
	// rows switch to the single-cell pipe joiner; render both with the same
	// semantic spans while preserving the original two-space padding around the
	// separator and the leading alignment gap.
	var out strings.Builder
	start := 0
	for index := 0; index < len(text); {
		joiner := ""
		if strings.HasPrefix(text[index:], " \u00b7 ") {
			joiner = " \u00b7 "
		} else if strings.HasPrefix(text[index:], " | ") {
			joiner = " | "
		}
		if joiner == "" {
			index++
			continue
		}
		out.WriteString(renderFooterHintPart(text[start:index], secondarySGR, keySGR))
		out.WriteString(paintFooterText(joiner, secondarySGR))
		index += len(joiner)
		start = index
	}
	out.WriteString(renderFooterHintPart(text[start:], secondarySGR, keySGR))
	return out.String()
}

func renderFooterHintPart(part string, secondarySGR string, keySGR string) string {
	leading := len(part) - len(strings.TrimLeft(part, " "))
	if leading > 0 {
		return part[:leading] + renderFooterHintPart(part[leading:], secondarySGR, keySGR)
	}
	// Rust paints both halves of a slash-delimited key chord as bold keys
	// while leaving the slash and label on the secondary style. The shortcut
	// guide's "? / esc close" row takes this path.
	if firstKey, rest, ok := strings.Cut(part, " / "); ok {
		if secondKey, label, ok := strings.Cut(rest, " "); ok &&
			firstKey != "" && secondKey != "" &&
			!strings.ContainsAny(firstKey+secondKey, "()[]") {
			return paintFooterText(firstKey, keySGR) +
				paintFooterText(" / ", secondarySGR) +
				paintFooterText(secondKey, keySGR) +
				paintFooterText(" ", secondarySGR) +
				paintFooterText(label, secondarySGR)
		}
	}
	for _, boundary := range []string{
		" for ",
		" to ",
		" twice ",
		" again ",
		" search history",
		" reasoning down",
		" reasoning up",
	} {
		index := strings.Index(part, boundary)
		if index <= 0 {
			continue
		}
		key := part[:index]
		if strings.ContainsAny(key, "()[]") {
			break
		}
		return paintFooterText(key, keySGR) +
			paintFooterText(part[index:], secondarySGR)
	}
	return paintFooterText(part, secondarySGR)
}
