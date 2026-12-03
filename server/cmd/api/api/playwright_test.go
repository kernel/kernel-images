package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPlaywrightResultReturnsConsoleOutput(t *testing.T) {
	ok := playwrightResult(&playwrightDaemonResponse{Success: true, Result: 1, Stdout: "hello\n", Stderr: "careful\n"})
	require.NotNil(t, ok.Stdout)
	assert.Equal(t, "hello\n", *ok.Stdout)
	require.NotNil(t, ok.Stderr)
	assert.Equal(t, "careful\n", *ok.Stderr)

	failed := playwrightResult(&playwrightDaemonResponse{Error: "boom", Stack: "Error: boom", Stdout: "before\n", Stderr: "warned\n"})
	require.NotNil(t, failed.Stdout)
	assert.Equal(t, "before\n", *failed.Stdout)
	assert.Equal(t, "warned\nError: boom", *failed.Stderr, "stderr ends with the stack trace")

	quiet := playwrightResult(&playwrightDaemonResponse{Success: true, Result: 1})
	assert.Nil(t, quiet.Stdout)
	assert.Nil(t, quiet.Stderr)

	quietFailure := playwrightResult(&playwrightDaemonResponse{Error: "boom", Stack: "Error: boom"})
	assert.Nil(t, quietFailure.Stdout)
	assert.Equal(t, "Error: boom", *quietFailure.Stderr, "a failure with no output keeps returning just the stack")
}
