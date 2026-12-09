package scaletozero

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (m *mockScaleToZeroer) calls() (disables, enables int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.disableCalls, m.enableCalls
}

func TestTimedHoldReleasesAfterDeadline(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	h := NewTimedHold(mock)

	require.NoError(t, h.Hold(t.Context(), 50*time.Millisecond))
	disables, enables := mock.calls()
	assert.Equal(t, 1, disables)
	assert.Equal(t, 0, enables)

	assert.Eventually(t, func() bool {
		_, enables := mock.calls()
		return enables == 1
	}, time.Second, 5*time.Millisecond)
}

func TestTimedHoldRenewalsShareOneHold(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	h := NewTimedHold(mock)

	for range 4 {
		require.NoError(t, h.Hold(t.Context(), 100*time.Millisecond))
		time.Sleep(50 * time.Millisecond)
	}
	disables, enables := mock.calls()
	assert.Equal(t, 1, disables)
	assert.Equal(t, 0, enables, "renewals keep the hold past the first deadline")

	assert.Eventually(t, func() bool {
		_, enables := mock.calls()
		return enables == 1
	}, time.Second, 5*time.Millisecond)
	disables, _ = mock.calls()
	assert.Equal(t, 1, disables)
}

func TestTimedHoldShorterRenewalKeepsLongerDeadline(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	h := NewTimedHold(mock)

	require.NoError(t, h.Hold(t.Context(), 200*time.Millisecond))
	require.NoError(t, h.Hold(t.Context(), 10*time.Millisecond))
	time.Sleep(100 * time.Millisecond)
	_, enables := mock.calls()
	assert.Equal(t, 0, enables)
}

func TestTimedHoldStartsAgainAfterRelease(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	h := NewTimedHold(mock)

	require.NoError(t, h.Hold(t.Context(), 10*time.Millisecond))
	assert.Eventually(t, func() bool {
		_, enables := mock.calls()
		return enables == 1
	}, time.Second, 5*time.Millisecond)

	require.NoError(t, h.Hold(t.Context(), 10*time.Millisecond))
	disables, _ := mock.calls()
	assert.Equal(t, 2, disables)
}

func TestTimedHoldDisableFailureTakesNoHold(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{disableErr: assert.AnError}
	h := NewTimedHold(mock)

	require.Error(t, h.Hold(t.Context(), 10*time.Millisecond))
	time.Sleep(30 * time.Millisecond)
	_, enables := mock.calls()
	assert.Equal(t, 0, enables)

	mock.mu.Lock()
	mock.disableErr = nil
	mock.mu.Unlock()
	require.NoError(t, h.Hold(t.Context(), 10*time.Millisecond))
	disables, _ := mock.calls()
	assert.Equal(t, 2, disables)
}

func TestTimedHoldKeepsMiddlewareRefcount(t *testing.T) {
	t.Parallel()
	mock := &mockScaleToZeroer{}
	c := NewDebouncedController(mock)
	h := NewTimedHold(c)

	require.NoError(t, c.Disable(t.Context()))
	require.NoError(t, h.Hold(t.Context(), 10*time.Millisecond))
	time.Sleep(50 * time.Millisecond)
	_, enables := mock.calls()
	assert.Equal(t, 0, enables, "an in-flight request still holds scale-to-zero off")

	require.NoError(t, c.Enable(t.Context()))
	_, enables = mock.calls()
	assert.Equal(t, 1, enables)
}
