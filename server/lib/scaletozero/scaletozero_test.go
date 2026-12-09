package scaletozero

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDebouncedControllerSingleDisableEnable(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedController(mock)

	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Enable(t.Context()))

	assert.Equal(t, 1, mock.disableCalls)
	assert.Equal(t, 1, mock.enableCalls)
}

func TestDebouncedControllerMultipleDisablesDebounced(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedController(mock)

	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Disable(t.Context()))

	assert.Equal(t, 1, mock.disableCalls)
}

func TestDebouncedControllerEnableOnlyOnLastHolder(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedController(mock)

	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Enable(t.Context()))
	assert.Equal(t, 0, mock.enableCalls)

	require.NoError(t, c.Enable(t.Context()))
	assert.Equal(t, 1, mock.enableCalls)
}

func TestDebouncedControllerDisableFailureRollsBack(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{disableErr: assert.AnError}
	c := NewDebouncedController(mock)

	err := c.Disable(t.Context())
	require.Error(t, err)
	assert.Equal(t, 1, mock.disableCalls)

	// Clear error; next Disable should write again
	mock.disableErr = nil
	require.NoError(t, c.Disable(t.Context()))
	assert.Equal(t, 2, mock.disableCalls)

	// Enable should write once
	require.NoError(t, c.Enable(t.Context()))
	assert.Equal(t, 1, mock.enableCalls)
}

func TestDebouncedControllerEnableFailureRetry(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedController(mock)

	require.NoError(t, c.Disable(t.Context()))
	mock.enableErr = assert.AnError

	err := c.Enable(t.Context())
	require.Error(t, err)
	assert.Equal(t, 1, mock.enableCalls)

	// Clear error; retry should succeed
	mock.enableErr = nil
	require.NoError(t, c.Enable(t.Context()))
	assert.Equal(t, 2, mock.enableCalls)
}

func TestDebouncedControllerEnableWithoutDisableNoWrite(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedController(mock)
	require.NoError(t, c.Enable(t.Context()))
	assert.Equal(t, 0, mock.enableCalls)
}

func TestDebouncedControllerInterleavedSequence(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedController(mock)
	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Enable(t.Context()))
	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Enable(t.Context()))
	assert.Equal(t, 2, mock.disableCalls)
	assert.Equal(t, 2, mock.enableCalls)
}

type mockScaleToZeroer struct {
	mu           sync.Mutex
	disableCalls int
	enableCalls  int
	disableErr   error
	enableErr    error
}

func (m *mockScaleToZeroer) Disable(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.disableCalls++
	return m.disableErr
}

func (m *mockScaleToZeroer) Enable(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.enableCalls++
	return m.enableErr
}
func TestUnikraftCloudControllerNoFileNoError(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "scale_to_zero_disable")
	c := &unikraftCloudController{path: p}

	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Enable(t.Context()))

	_, err := os.Stat(p)
	assert.True(t, os.IsNotExist(err), "should not create the file on no-op")
}

func TestUnikraftCloudControllerWritesPlusAndMinus(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "scale_to_zero_disable")
	require.NoError(t, os.WriteFile(p, []byte{}, 0o600))
	c := &unikraftCloudController{path: p}

	require.NoError(t, c.Disable(t.Context()))
	b, err := os.ReadFile(p)
	require.NoError(t, err)
	assert.Equal(t, []byte("+"), b)

	require.NoError(t, c.Enable(t.Context()))
	b, err = os.ReadFile(p)
	require.NoError(t, err)
	assert.Equal(t, []byte("-"), b)
}

func TestUnikraftCloudControllerTruncatesExistingContent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "scale_to_zero_disable")
	require.NoError(t, os.WriteFile(p, []byte("abc123"), 0o600))
	c := &unikraftCloudController{path: p}

	require.NoError(t, c.Disable(t.Context()))
	b, err := os.ReadFile(p)
	require.NoError(t, err)
	assert.Equal(t, []byte("+"), b)
}

func TestUnikraftCloudControllerAppendsToHypemanHold(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	hold := filepath.Join(dir, "hold")
	require.NoError(t, os.WriteFile(hold, []byte("+-"), 0o600))
	c := &unikraftCloudController{path: filepath.Join(dir, "scale_to_zero_disable"), holdPath: hold}

	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Enable(t.Context()))
	require.NoError(t, c.Disable(t.Context()))

	b, err := os.ReadFile(hold)
	require.NoError(t, err)
	assert.Equal(t, "+-+-+", string(b))
}

func TestUnikraftCloudControllerPrefersUnikraftFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "scale_to_zero_disable")
	hold := filepath.Join(dir, "hold")
	require.NoError(t, os.WriteFile(p, nil, 0o600))
	require.NoError(t, os.WriteFile(hold, nil, 0o600))
	c := &unikraftCloudController{path: p, holdPath: hold}

	require.NoError(t, c.Disable(t.Context()))

	b, err := os.ReadFile(p)
	require.NoError(t, err)
	assert.Equal(t, "+", string(b))
	b, err = os.ReadFile(hold)
	require.NoError(t, err)
	assert.Empty(t, b)
}

func TestUnikraftCloudControllerNoHoldFileNoError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	hold := filepath.Join(dir, "hold")
	c := &unikraftCloudController{path: filepath.Join(dir, "scale_to_zero_disable"), holdPath: hold}

	require.NoError(t, c.Disable(t.Context()))

	_, err := os.Stat(hold)
	assert.True(t, os.IsNotExist(err), "should not create the hold file")
}

func TestUnikraftCloudControllerUnusableHoldFileSkips(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	hold := filepath.Join(dir, "hold")
	require.NoError(t, os.WriteFile(hold, nil, 0o600))
	c := &unikraftCloudController{
		path:     filepath.Join(dir, "scale_to_zero_disable"),
		holdPath: hold,
		openFile: func(name string, _ int, _ os.FileMode) (*os.File, error) {
			return nil, &os.PathError{Op: "open", Path: name, Err: syscall.EROFS}
		},
	}

	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Enable(t.Context()))

	// A path under a regular file fails to stat with ENOTDIR.
	c = &unikraftCloudController{path: filepath.Join(dir, "scale_to_zero_disable"), holdPath: filepath.Join(hold, "hold")}
	require.NoError(t, c.Disable(t.Context()))
}

func TestUnikraftCloudControllerUnikraftFileErrorsStillFail(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "scale_to_zero_disable")
	require.NoError(t, os.WriteFile(p, nil, 0o600))
	c := &unikraftCloudController{
		path: p,
		openFile: func(name string, _ int, _ os.FileMode) (*os.File, error) {
			return nil, &os.PathError{Op: "open", Path: name, Err: syscall.EROFS}
		},
	}

	require.Error(t, c.Disable(t.Context()))
}

// The guest's hold file carries FS_APPEND_FL, so opening it with O_TRUNC fails
// with EPERM. Setting that flag needs root, so the open stands in for it.
func TestUnikraftCloudControllerHypemanHoldNeverTruncates(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	hold := filepath.Join(dir, "hold")
	require.NoError(t, os.WriteFile(hold, nil, 0o600))
	c := &unikraftCloudController{
		path:     filepath.Join(dir, "scale_to_zero_disable"),
		holdPath: hold,
		openFile: func(name string, flag int, perm os.FileMode) (*os.File, error) {
			if flag&os.O_TRUNC != 0 || flag&os.O_APPEND == 0 {
				return nil, &os.PathError{Op: "open", Path: name, Err: syscall.EPERM}
			}
			return os.OpenFile(name, flag, perm)
		},
	}

	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Enable(t.Context()))

	b, err := os.ReadFile(hold)
	require.NoError(t, err)
	assert.Equal(t, "+-", string(b))
}

func TestDebouncedControllerCooldownDelaysEnable(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedControllerWithCooldown(mock, 50*time.Millisecond)

	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Enable(t.Context()))

	// Enable should not have been called yet — still in cooldown
	mock.mu.Lock()
	assert.Equal(t, 1, mock.disableCalls)
	assert.Equal(t, 0, mock.enableCalls)
	mock.mu.Unlock()

	// Wait for cooldown to fire
	time.Sleep(100 * time.Millisecond)

	mock.mu.Lock()
	assert.Equal(t, 1, mock.enableCalls)
	mock.mu.Unlock()
}

func TestDebouncedControllerCooldownCancelledByNewDisable(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedControllerWithCooldown(mock, 50*time.Millisecond)

	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Enable(t.Context()))

	// New request arrives before cooldown fires
	require.NoError(t, c.Disable(t.Context()))

	// Wait past what would have been the cooldown
	time.Sleep(100 * time.Millisecond)

	mock.mu.Lock()
	// Enable should NOT have been called — the new Disable cancelled the timer
	assert.Equal(t, 0, mock.enableCalls)
	// Only one actual Disable write (second Disable was already disabled)
	assert.Equal(t, 1, mock.disableCalls)
	mock.mu.Unlock()

	// Release the second request
	require.NoError(t, c.Enable(t.Context()))
	time.Sleep(100 * time.Millisecond)

	mock.mu.Lock()
	assert.Equal(t, 1, mock.enableCalls)
	mock.mu.Unlock()
}

func TestDebouncedControllerCooldownCollapsesRapidSequential(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedControllerWithCooldown(mock, 50*time.Millisecond)

	// Simulate 10 rapid sequential requests
	for i := 0; i < 10; i++ {
		require.NoError(t, c.Disable(t.Context()))
		require.NoError(t, c.Enable(t.Context()))
	}

	// Only 1 Disable write; Enable not yet called (still in cooldown)
	mock.mu.Lock()
	assert.Equal(t, 1, mock.disableCalls)
	assert.Equal(t, 0, mock.enableCalls)
	mock.mu.Unlock()

	// Wait for final cooldown
	time.Sleep(100 * time.Millisecond)

	mock.mu.Lock()
	assert.Equal(t, 1, mock.disableCalls)
	assert.Equal(t, 1, mock.enableCalls)
	mock.mu.Unlock()
}

func TestDebouncedControllerCooldownZeroBehavesLikeOriginal(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedControllerWithCooldown(mock, 0)

	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Enable(t.Context()))

	assert.Equal(t, 1, mock.disableCalls)
	assert.Equal(t, 1, mock.enableCalls)
}

func TestDebouncedControllerPinHoldsAcrossMiddlewareEnable(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedController(mock)

	// Pin first.
	require.NoError(t, c.Pin(t.Context()))
	assert.Equal(t, 1, mock.disableCalls)

	// Simulate a middleware-wrapped request: Disable then Enable.
	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Enable(t.Context()))

	// Pin still held, so no Enable should have hit the underlying ctrl.
	assert.Equal(t, 1, mock.disableCalls)
	assert.Equal(t, 0, mock.enableCalls)

	// Release the pin: Enable fires.
	require.NoError(t, c.Unpin(t.Context()))
	assert.Equal(t, 1, mock.enableCalls)
}

func TestDebouncedControllerPinIdempotent(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedController(mock)

	require.NoError(t, c.Pin(t.Context()))
	require.NoError(t, c.Pin(t.Context()))
	require.NoError(t, c.Pin(t.Context()))
	assert.Equal(t, 1, mock.disableCalls)

	require.NoError(t, c.Unpin(t.Context()))
	require.NoError(t, c.Unpin(t.Context()))
	assert.Equal(t, 1, mock.enableCalls)
}

func TestDebouncedControllerUnpinWithoutPinNoWrite(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedController(mock)

	require.NoError(t, c.Unpin(t.Context()))
	assert.Equal(t, 0, mock.disableCalls)
	assert.Equal(t, 0, mock.enableCalls)
}

func TestDebouncedControllerUnpinDefersToActiveRequests(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedController(mock)

	require.NoError(t, c.Pin(t.Context()))
	require.NoError(t, c.Disable(t.Context())) // simulate inflight request

	// Releasing the pin while a request is inflight must not re-enable.
	require.NoError(t, c.Unpin(t.Context()))
	assert.Equal(t, 0, mock.enableCalls)

	// Request completes -> Enable fires.
	require.NoError(t, c.Enable(t.Context()))
	assert.Equal(t, 1, mock.enableCalls)
}

func TestDebouncedControllerPinCancelsCooldownTimer(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedControllerWithCooldown(mock, 50*time.Millisecond)

	// Drive a request through, putting us into the cooldown window.
	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Enable(t.Context()))

	// Pin during the cooldown: should cancel the pending re-enable.
	require.NoError(t, c.Pin(t.Context()))

	time.Sleep(100 * time.Millisecond)

	mock.mu.Lock()
	assert.Equal(t, 1, mock.disableCalls)
	assert.Equal(t, 0, mock.enableCalls)
	mock.mu.Unlock()

	require.NoError(t, c.Unpin(t.Context()))
	time.Sleep(100 * time.Millisecond)
	mock.mu.Lock()
	assert.Equal(t, 1, mock.enableCalls)
	mock.mu.Unlock()
}

func TestDebouncedControllerUnpinHonorsCooldown(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedControllerWithCooldown(mock, 50*time.Millisecond)

	require.NoError(t, c.Pin(t.Context()))
	require.NoError(t, c.Unpin(t.Context()))

	// Cooldown should defer the underlying Enable.
	mock.mu.Lock()
	assert.Equal(t, 0, mock.enableCalls)
	mock.mu.Unlock()

	time.Sleep(100 * time.Millisecond)

	mock.mu.Lock()
	assert.Equal(t, 1, mock.enableCalls)
	mock.mu.Unlock()
}

func TestDebouncedControllerUnpinRetryableAfterEnableFailure(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedController(mock)

	require.NoError(t, c.Pin(t.Context()))

	// First Unpin: underlying Enable fails. Pin must remain held so the caller
	// can retry; otherwise the controller is stuck in disabled=true forever.
	mock.enableErr = assert.AnError
	require.Error(t, c.Unpin(t.Context()))
	assert.Equal(t, 1, mock.enableCalls)

	// Retry succeeds.
	mock.enableErr = nil
	require.NoError(t, c.Unpin(t.Context()))
	assert.Equal(t, 2, mock.enableCalls)
}

func TestDebouncedControllerShutdownReleasesHold(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedController(mock)

	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Shutdown(t.Context()))
	assert.Equal(t, 1, mock.disableCalls)
	assert.Equal(t, 1, mock.enableCalls, "requests still in flight do not keep the hold past shutdown")

	require.NoError(t, c.Shutdown(t.Context()))
	assert.Equal(t, 1, mock.enableCalls, "shutdown releases once")
}

func TestDebouncedControllerShutdownReleasesPin(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedController(mock)

	require.NoError(t, c.Pin(t.Context()))
	require.NoError(t, c.Shutdown(t.Context()))
	assert.Equal(t, 1, mock.enableCalls)
}

func TestDebouncedControllerShutdownWithoutHoldWritesNothing(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedController(mock)

	require.NoError(t, c.Shutdown(t.Context()))
	assert.Zero(t, mock.disableCalls)
	assert.Zero(t, mock.enableCalls)
}

func TestDebouncedControllerIgnoresCallsAfterShutdown(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedController(mock)
	require.NoError(t, c.Shutdown(t.Context()))

	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Pin(t.Context()))
	require.NoError(t, c.Unpin(t.Context()))
	require.NoError(t, c.Enable(t.Context()))
	assert.Zero(t, mock.disableCalls, "a request that starts during shutdown takes no hold")
	assert.Zero(t, mock.enableCalls)
}

func TestDebouncedControllerShutdownCancelsCooldown(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedControllerWithCooldown(mock, 50*time.Millisecond)

	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, c.Enable(t.Context()))
	require.NoError(t, c.Shutdown(t.Context()))
	assert.Equal(t, 1, mock.enableCalls, "shutdown releases without waiting out the cooldown")

	time.Sleep(150 * time.Millisecond)
	assert.Equal(t, 1, mock.enableCalls, "the cancelled cooldown does not release again")
}

func TestDebouncedControllerShutdownReportsFailedRelease(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{enableErr: errors.New("write failed")}
	c := NewDebouncedController(mock)

	require.NoError(t, c.Disable(t.Context()))
	require.Error(t, c.Shutdown(t.Context()))
}
