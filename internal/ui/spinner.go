package ui

import (
	"context"
	"os"

	"github.com/infracost/cli/pkg/logging"
	"github.com/infracost/cliux/out"
	"github.com/infracost/cliux/spinner"
)

// RunWithSpinner displays a spinner on stderr with the given title while
// action runs. On success the spinner line is replaced with a checkmark and
// doneTitle. If stderr is not a TTY the action runs silently.
//
// action can't see a cancel, so Ctrl+C returns prompt.ErrCancelled at once
// and leaves action to end with the process.
func RunWithSpinner(title, doneTitle string, action func()) error {
	return run(context.Background(), title, doneTitle, false, func(_ context.Context) error {
		action()
		return nil
	})
}

// RunWithSpinnerErr is like RunWithSpinner but the action receives a context
// and may return an error. Status lines print above the spinner. A call
// inside another shows its title on the running spinner.
//
// Ctrl+C cancels action's ctx, waits for action to return so its cleanup
// runs, and returns prompt.ErrCancelled.
func RunWithSpinnerErr(ctx context.Context, title, doneTitle string, action func(context.Context) error) error {
	return run(ctx, title, doneTitle, true, action)
}

func run(ctx context.Context, title, doneTitle string, waitOnCancel bool, action func(context.Context) error) error {
	if !isTerminal(os.Stderr) {
		return action(ctx)
	}
	restore := logging.SetOutput(out.Stderr)
	defer restore()

	var err error
	finished := make(chan struct{})
	// action's error goes back to the caller, which reports it, so the
	// spinner leaves no failure line of its own.
	runErr := spinner.Spinner{Title: title}.Run(ctx, func(ctx context.Context) error {
		defer close(finished)
		err = action(ctx)
		return nil
	})
	if runErr != nil {
		if waitOnCancel {
			<-finished
		}
		return runErr
	}
	if err == nil && doneTitle != "" {
		Success(doneTitle)
	}
	return err
}

// isTerminal reports whether f is a terminal.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
