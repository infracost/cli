package ui

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Tests have no terminal on stderr, so the action runs with no spinner.
func TestRunWithSpinnerErrWithoutATerminalRunsTheAction(t *testing.T) {
	boom := errors.New("boom")
	called := false
	err := RunWithSpinnerErr(context.Background(), "Working...", "Done", func(context.Context) error {
		called = true
		return boom
	})
	assert.True(t, called)
	assert.ErrorIs(t, err, boom)
}
