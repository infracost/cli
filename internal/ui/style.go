package ui

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"github.com/infracost/cli/pkg/auth/browser"
	"github.com/infracost/cli/pkg/logging"
	"github.com/infracost/cliux/term"
	"github.com/infracost/cliux/view"
)

// Success prints a green checkmark followed by the message.
func Success(msg string) {
	_, _ = fmt.Fprintf(logging.Output(), "  %s  %s\n", view.Mark(view.Done), msg)
}

// Successf prints a green checkmark followed by a formatted message.
func Successf(format string, args ...any) {
	Success(fmt.Sprintf(format, args...))
}

// Warn prints a yellow warning symbol followed by the message.
func Warn(msg string) {
	_, _ = fmt.Fprintf(logging.Output(), "  %s  %s\n", view.Mark(view.Warned), msg)
}

// Warnf prints a yellow warning symbol followed by a formatted message.
func Warnf(format string, args ...any) {
	Warn(fmt.Sprintf(format, args...))
}

// Fail prints a red cross followed by the message.
func Fail(msg string) {
	_, _ = fmt.Fprintf(logging.Output(), "  %s  %s\n", view.Mark(view.Failed), msg)
}

// Failf prints a red cross followed by a formatted message.
func Failf(format string, args ...any) {
	Fail(fmt.Sprintf(format, args...))
}

// Step prints an info-colored arrow followed by the message.
func Step(msg string) {
	_, _ = fmt.Fprintf(logging.Output(), "  %s  %s\n", view.Arrow(), msg)
}

// Stepf prints an info-colored arrow followed by a formatted message.
func Stepf(format string, args ...any) {
	Step(fmt.Sprintf(format, args...))
}

// Heading prints a bold brand-colored section heading.
func Heading(msg string) {
	_, _ = fmt.Fprintf(logging.Output(), "%s\n", Bold(Brand(msg)))
}

// Headingf prints a bold brand-colored formatted section heading.
func Headingf(format string, args ...any) {
	Heading(fmt.Sprintf(format, args...))
}

// Hint prints an indented hint line with an info-colored arrow.
// indent is the number of leading spaces before the arrow.
func Hint(indent int, msg string) {
	_, _ = fmt.Fprintf(logging.Output(), "%s%s  %s\n", strings.Repeat(" ", indent), view.Arrow(), msg)
}

// Hintf prints a formatted indented hint.
func Hintf(indent int, format string, args ...any) {
	Hint(indent, fmt.Sprintf(format, args...))
}

// IsInteractive reports whether the process can run interactive prompts:
// stdin and stderr are terminals and the controlling terminal opens. Agent
// harnesses such as Claude Code pipe a pty to stdin with no controlling
// terminal, so callers skip the prompt there and name a flag instead.
func IsInteractive() bool { return term.Interactive() }

// EraseLastLines moves the cursor up n lines and erases from there to
// the bottom of the screen. Useful for replacing transient TUI fragments
// (an instructions card the user has acknowledged, a spinner that's
// finished) with a more compact final state. No-op when stdout isn't a
// TTY — writing the raw escape codes there would dump as garbage in
// piped output.
func EraseLastLines(n int) {
	if n <= 0 || !ColorEnabled() {
		return
	}
	// CSI n F: move cursor n lines up to column 1.
	// CSI J:   erase from cursor to end of screen.
	fmt.Printf("\x1b[%dF\x1b[J", n)
}

// PressEnter prints a message and waits for the user to press Enter.
// Returns true if the user pressed Enter, false on EOF or error (e.g.
// non-interactive stdin).
func PressEnter(msg string) bool {
	_, _ = fmt.Fprint(logging.Output(), msg)
	_, err := bufio.NewReader(os.Stdin).ReadString('\n')
	return err == nil
}

// OpenOrContinue displays a URL and prompts the user to press Enter to open
// it in their browser. The user can press Ctrl+C to skip. If stdin is
// non-interactive (e.g. in tests), the browser is not opened.
func OpenOrContinue(url string) {
	_, _ = fmt.Fprintf(logging.Output(), "  %s\n", Code(url))
	// A pipeline has no browser and may hold stdin open forever, so the read
	// below would hang rather than return EOF.
	if !IsInteractive() {
		return
	}
	if !PressEnter("\nPress Enter to open in your browser...") {
		return
	}
	if err := browser.Open(url); err != nil {
		Failf("Failed to open browser. Visit the URL manually:\n   %s", Code(url))
	} else {
		Successf("Opened %s in your browser.", Code(url))
	}
}
