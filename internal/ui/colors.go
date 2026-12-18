package ui

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/charmbracelet/lipgloss"
	"github.com/infracost/cliux/theme"
	"github.com/liamg/tml"
)

// The palette is cliux's: one set of semantic colors for every Infracost
// CLI, resolved for a dark or a light terminal. cli keeps cliux's default
// accent, the design-system pink.

const (
	reset       = "\x1b[0m"
	boldOn      = "\x1b[1m"
	dimOn       = "\x1b[2m"
	italicOn    = "\x1b[3m"
	underlineOn = "\x1b[4m"
)

// fg is the truecolor foreground escape for an "R;G;B" triplet.
func fg(triplet string) string { return "\x1b[38;2;" + triplet + "m" }

// fgHex is the truecolor foreground escape for a "#RRGGBB" palette entry.
func fgHex(c lipgloss.Color) string {
	n, _ := strconv.ParseUint(strings.TrimPrefix(string(c), "#"), 16, 32)
	return fmt.Sprintf("\x1b[38;2;%d;%d;%dm", n>>16, n>>8&0xff, n&0xff)
}

var (
	colorDisabled  atomic.Bool
	darkBackground = true // assume dark unless detection says otherwise
)

// backgroundEnv overrides background detection, which is unreliable in tmux,
// screen and over SSH. cliux reads it too.
const backgroundEnv = "INFRACOST_TERMINAL_BACKGROUND"

// HasDarkBackground reports whether the active palette is the dark-terminal
// variant. Useful for callers that emit truecolor escapes directly (banner,
// gradient) and need to pick matching shades.
func HasDarkBackground() bool { return darkBackground }

func init() {
	if !colorAllowed() {
		DisableColor()
		applyPalette()
		return
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv(backgroundEnv))) {
	case "light":
		darkBackground = false
	case "dark":
		darkBackground = true
	default:
		darkBackground = probeDark()
	}
	// A redirected stdout turns these helpers off but must not set NO_COLOR:
	// the spinner and prompts draw on stderr, which may still be a terminal.
	if info, err := os.Stdout.Stat(); err != nil || (info.Mode()&os.ModeCharDevice) == 0 {
		colorDisabled.Store(true)
		tml.DisableFormatting()
	}
	// Marks and prompts draw on stderr.
	if !isTerminal(os.Stderr) {
		theme.DisableColor()
	}
	applyPalette()
}

// colorAllowed is false under NO_COLOR or --no-color, which forbid color
// everywhere rather than on one stream.
func colorAllowed() bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	// Read --no-color here because cobra parses flags after the help template
	// has already rendered.
	for _, arg := range os.Args[1:] {
		if arg == "--no-color" {
			return false
		}
		if v, ok := strings.CutPrefix(arg, "--no-color="); ok && v != "false" && v != "0" {
			return false
		}
	}
	return true
}

// probeDark asks the terminal for its background on stdout, or on stderr
// when stdout is redirected. With neither a terminal it assumes dark.
func probeDark() bool {
	for _, f := range []*os.File{os.Stdout, os.Stderr} {
		if isTerminal(f) {
			return lipgloss.NewRenderer(f).HasDarkBackground()
		}
	}
	return true
}

// applyPalette makes lipgloss and cliux use the background found here, so
// neither probes again and both agree. cliux reads backgroundEnv once, so
// it is set only for that read and child processes don't inherit it.
func applyPalette() {
	lipgloss.SetHasDarkBackground(darkBackground)
	if os.Getenv(backgroundEnv) != "" {
		theme.Colors()
		return
	}
	bg := "light"
	if darkBackground {
		bg = "dark"
	}
	_ = os.Setenv(backgroundEnv, bg)
	theme.Colors()
	_ = os.Unsetenv(backgroundEnv)
}

// DisableColor turns off ALL color from this CLI — the truecolor
// helpers below, direct `tml.*` usage, cliux, and any lipgloss-based
// rendering via the NO_COLOR convention. Safe to call multiple times.
func DisableColor() {
	colorDisabled.Store(true)
	tml.DisableFormatting()
	theme.DisableColor()
	_ = os.Setenv("NO_COLOR", "1")
}

// ColorEnabled reports whether color helpers will emit escape codes.
func ColorEnabled() bool { return !colorDisabled.Load() }

func wrap(code, s string) string {
	if colorDisabled.Load() {
		return s
	}
	return code + s + reset
}

// Text returns the input wrapped in the primary text color. Most output
// can rely on the terminal's default foreground; use this only when you
// need to "lift" text that follows colored content.
func Text(s string) string { return wrap(fgHex(theme.Colors().Text), s) }

// Brand returns text in the Infracost brand-primary color (used for
// headings and titles).
func Brand(s string) string { return wrap(fgHex(theme.Colors().Brand), s) }

// Accent returns text in the accent color (used to highlight command
// names, identifiers, and similar named items in lists).
func Accent(s string) string { return wrap(fgHex(theme.Colors().Accent), s) }

// Info returns text in the info color (used for hint arrows, links,
// and "→" action markers).
func Info(s string) string { return wrap(fgHex(theme.Colors().Info), s) }

// Code returns text in the code/literal color (regexes, inline code
// references). Visually identical to Info; named separately for intent.
func Code(s string) string { return wrap(fgHex(theme.Colors().Info), s) }

// Muted returns text in the muted color (IDs, secondary info, brackets).
func Muted(s string) string { return wrap(fgHex(theme.Colors().Muted), s) }

// Danger returns text in the failure/error color.
func Danger(s string) string { return wrap(fgHex(theme.Colors().Fail), s) }

// Caution returns text in the warning color (also used for money).
func Caution(s string) string { return wrap(fgHex(theme.Colors().Warn), s) }

// Positive returns text in the success color (passing checks, savings).
func Positive(s string) string { return wrap(fgHex(theme.Colors().Success), s) }

// Bold returns text in bold.
func Bold(s string) string { return wrap(boldOn, s) }

// Dim returns text dimmed.
func Dim(s string) string { return wrap(dimOn, s) }

// Italic returns text in italics.
func Italic(s string) string { return wrap(italicOn, s) }

// Underline returns text underlined.
func Underline(s string) string { return wrap(underlineOn, s) }

// Brandf is a Sprintf wrapper that applies the brand color to the
// formatted string.
func Brandf(format string, args ...any) string { return Brand(fmt.Sprintf(format, args...)) }

// Accentf, Infof, Codef, Mutedf, Dangerf, Cautionf, Positivef are Sprintf
// wrappers for their corresponding colors.
func Accentf(format string, args ...any) string   { return Accent(fmt.Sprintf(format, args...)) }
func Infof(format string, args ...any) string     { return Info(fmt.Sprintf(format, args...)) }
func Codef(format string, args ...any) string     { return Code(fmt.Sprintf(format, args...)) }
func Mutedf(format string, args ...any) string    { return Muted(fmt.Sprintf(format, args...)) }
func Dangerf(format string, args ...any) string   { return Danger(fmt.Sprintf(format, args...)) }
func Cautionf(format string, args ...any) string  { return Caution(fmt.Sprintf(format, args...)) }
func Positivef(format string, args ...any) string { return Positive(fmt.Sprintf(format, args...)) }
