package events

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A fork resolves no stream until its identity arrives, and storage must stay
// closed until then.
func TestRelayStorageController_ForkGate(t *testing.T) {
	var stream atomic.Pointer[string]
	empty := ""
	stream.Store(&empty)
	c := newRelayController(t, func() string { return *stream.Load() }, slog.Default())

	require.NoError(t, c.Start(context.Background(), 0))
	assert.False(t, c.EverStarted())

	applied := "fork-stream"
	stream.Store(&applied)
	require.NoError(t, c.Start(context.Background(), 0))
	assert.True(t, c.EverStarted())
	require.NoError(t, stopController(t, c))
}

func TestRelayStorageController_ForwardsEventsAfterStart(t *testing.T) {
	relay := newFakeRelay(t)
	es := newTestStream(t, 64)
	es.Publish(Envelope{Event: makeEvent("captured before storage")})
	c := NewRelayStorageController(es, testRelayConfig(relay.srv.URL), func() string { return "s" }, slog.Default())
	require.NoError(t, c.Start(context.Background(), es.Seq()))
	es.Publish(Envelope{Event: makeEvent("stored")})
	require.Eventually(t, func() bool { return len(relay.records()) == 1 }, 5*time.Second, 5*time.Millisecond)
	require.NoError(t, stopController(t, c))
	assert.Len(t, relay.records(), 1)
}
