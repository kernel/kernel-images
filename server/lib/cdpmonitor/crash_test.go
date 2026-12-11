package cdpmonitor

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/kernel/kernel-images/server/lib/events"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func attachCrashTarget(t *testing.T, srv *testServer, m *Monitor, sessionID, targetID, targetType, url string) {
	t.Helper()
	srv.sendToMonitor(t, map[string]any{
		"method": "Target.attachedToTarget",
		"params": map[string]any{
			"sessionId":          sessionID,
			"targetInfo":         map[string]any{"targetId": targetID, "type": targetType, "url": url, "attached": true},
			"waitingForDebugger": false,
		},
	})
	require.Eventually(t, func() bool {
		m.sessionsMu.RLock()
		_, ok := m.sessions[sessionID]
		m.sessionsMu.RUnlock()
		return ok
	}, time.Second, time.Millisecond)
}

func sendInspectorCrash(t *testing.T, srv *testServer, sessionID string) {
	t.Helper()
	srv.sendToMonitor(t, map[string]any{"method": "Inspector.targetCrashed", "sessionId": sessionID, "params": map[string]any{}})
}

func sendTargetCrash(t *testing.T, srv *testServer, targetID, status string, errorCode int) {
	t.Helper()
	srv.sendToMonitor(t, map[string]any{
		"method": "Target.targetCrashed",
		"params": map[string]any{"targetId": targetID, "status": status, "errorCode": errorCode},
	})
}

func decodeCrashData(t *testing.T, ev events.Event) map[string]any {
	t.Helper()
	var data map[string]any
	require.NoError(t, json.Unmarshal(ev.Data, &data))
	return data
}

func assertSingleCrash(t *testing.T, ec *eventCollector, since int, wait time.Duration) {
	t.Helper()
	time.Sleep(wait)
	ec.mu.Lock()
	defer ec.mu.Unlock()
	count := 0
	for i := since; i < len(ec.events); i++ {
		if ec.events[i].Type == EventPageCrashed {
			count++
		}
	}
	assert.Equal(t, 1, count, "expected exactly one page_crashed event")
}

func TestTargetCrashed(t *testing.T) {
	srv := newTestServer(t)
	defer srv.close()
	m, ec, cleanup := startMonitor(t, srv, nil)
	defer cleanup()

	attachCrashTarget(t, srv, m, "sess-crash", "target-crash", "page", "https://crash.example.com")
	sendInspectorCrash(t, srv, "sess-crash")

	ev := ec.waitFor(t, EventPageCrashed, 2*time.Second)
	assert.Equal(t, events.Page, ev.Category)
	assert.Equal(t, "Inspector.targetCrashed", *ev.Source.Event)
	data := decodeCrashData(t, ev)
	assert.Equal(t, "target-crash", data["target_id"])
	assert.Equal(t, "page", data["target_type"])
	assert.Equal(t, "https://crash.example.com", data["url"])
	assert.NotContains(t, data, "status")
	assert.NotContains(t, data, "error_code")
}

func TestTargetCrashedWithReason(t *testing.T) {
	srv := newTestServer(t)
	defer srv.close()
	m, ec, cleanup := startMonitor(t, srv, nil)
	defer cleanup()

	attachCrashTarget(t, srv, m, "sess-crash", "target-crash", "page", "https://crash.example.com")
	const settleWait = crashReasonWait + 50*time.Millisecond

	// Chrome order: Inspector.targetCrashed followed by Target.targetCrashed.
	cp := ec.checkpoint()
	sendInspectorCrash(t, srv, "sess-crash")
	sendTargetCrash(t, srv, "target-crash", "crashed", 11)
	ev := ec.waitForNew(t, EventPageCrashed, cp, 2*time.Second)
	assert.Equal(t, "Target.targetCrashed", *ev.Source.Event)
	assert.Equal(t, "sess-crash", (*ev.Source.Metadata)[MetadataKeyCDPSessionID])
	assert.Equal(t, "target-crash", (*ev.Source.Metadata)[MetadataKeyTargetID])
	assert.Equal(t, "page", (*ev.Source.Metadata)[MetadataKeyTargetType])
	data := decodeCrashData(t, ev)
	assert.Equal(t, "crashed", data["status"])
	assert.Equal(t, float64(11), data["error_code"])
	assertSingleCrash(t, ec, cp, settleWait)

	// Reverse order with errorCode 0 (must serialize 0, not omit, and not duplicate).
	cp = ec.checkpoint()
	sendTargetCrash(t, srv, "target-crash", "killed", 0)
	sendInspectorCrash(t, srv, "sess-crash")
	ev = ec.waitForNew(t, EventPageCrashed, cp, 2*time.Second)
	data = decodeCrashData(t, ev)
	assert.Equal(t, "killed", data["status"])
	assert.Equal(t, float64(0), data["error_code"])
	assertSingleCrash(t, ec, cp, settleWait)

	// Late Target.targetCrashed after Inspector fallback flushed must not duplicate.
	cp = ec.checkpoint()
	sendInspectorCrash(t, srv, "sess-crash")
	ev = ec.waitForNew(t, EventPageCrashed, cp, 2*time.Second)
	assert.Equal(t, "Inspector.targetCrashed", *ev.Source.Event)
	sendTargetCrash(t, srv, "target-crash", "crashed", 11)
	assertSingleCrash(t, ec, cp, settleWait)

	// Target.targetDestroyed between Target.targetCrashed and trailing Inspector.targetCrashed must still dedup.
	cp = ec.checkpoint()
	sendTargetCrash(t, srv, "target-crash", "killed", 9)
	ec.waitForNew(t, EventPageCrashed, cp, 2*time.Second)
	srv.sendToMonitor(t, map[string]any{"method": "Target.targetDestroyed", "params": map[string]any{"targetId": "target-crash"}})
	sendInspectorCrash(t, srv, "sess-crash")
	assertSingleCrash(t, ec, cp, settleWait)

	// Detach -> Inspector -> Target recovers target identity and emits once.
	attachCrashTarget(t, srv, m, "sess-oopif-1", "target-oopif-1", "iframe", "https://frame1.example.com")
	cp = ec.checkpoint()
	srv.sendToMonitor(t, map[string]any{"method": "Target.detachedFromTarget", "params": map[string]any{"sessionId": "sess-oopif-1", "targetId": "target-oopif-1"}})
	sendInspectorCrash(t, srv, "sess-oopif-1")
	sendTargetCrash(t, srv, "target-oopif-1", "crashed", 0)
	ev = ec.waitForNew(t, EventPageCrashed, cp, 2*time.Second)
	data = decodeCrashData(t, ev)
	assert.Equal(t, "target-oopif-1", data["target_id"])
	assert.Equal(t, "iframe", data["target_type"])
	assert.Equal(t, "https://frame1.example.com", data["url"])
	assert.Equal(t, float64(0), data["error_code"])
	assert.Equal(t, "sess-oopif-1", (*ev.Source.Metadata)[MetadataKeyCDPSessionID])
	assertSingleCrash(t, ec, cp, settleWait)

	// Detach -> TargetDestroyed -> Target -> Inspector recovers cdp_session_id, target metadata, and deduplicates.
	attachCrashTarget(t, srv, m, "sess-oopif-2", "target-oopif-2", "iframe", "https://frame2.example.com")
	cp = ec.checkpoint()
	srv.sendToMonitor(t, map[string]any{"method": "Target.detachedFromTarget", "params": map[string]any{"sessionId": "sess-oopif-2", "targetId": "target-oopif-2"}})
	srv.sendToMonitor(t, map[string]any{"method": "Target.targetDestroyed", "params": map[string]any{"targetId": "target-oopif-2"}})
	sendTargetCrash(t, srv, "target-oopif-2", "crashed", 11)
	sendInspectorCrash(t, srv, "sess-oopif-2")
	ev = ec.waitForNew(t, EventPageCrashed, cp, 2*time.Second)
	data = decodeCrashData(t, ev)
	assert.Equal(t, "target-oopif-2", data["target_id"])
	assert.Equal(t, "iframe", data["target_type"])
	assert.Equal(t, "https://frame2.example.com", data["url"])
	assert.Equal(t, "crashed", data["status"])
	assert.Equal(t, float64(11), data["error_code"])
	assert.Equal(t, "sess-oopif-2", (*ev.Source.Metadata)[MetadataKeyCDPSessionID])
	assertSingleCrash(t, ec, cp, settleWait)

	// Unattached discovered target crashing while Target.attachToTarget is still in flight.
	t.Run("unattached_target", func(t *testing.T) {
		unattachedSrv := newTestServer(t)
		defer unattachedSrv.close()
		holdAttach := make(chan struct{})
		_, unattachedEC, unattachedCleanup := startMonitor(t, unattachedSrv, func(msg cdpMessage) any {
			if msg.Method == "Target.attachToTarget" {
				<-holdAttach
			}
			return nil
		})
		defer unattachedCleanup()
		defer close(holdAttach)

		cp := unattachedEC.checkpoint()
		unattachedSrv.sendToMonitor(t, map[string]any{
			"method": "Target.targetCreated",
			"params": map[string]any{"targetInfo": map[string]any{"targetId": "target-unattached", "type": "page", "url": "https://unattached.example.com", "attached": false}},
		})
		sendTargetCrash(t, unattachedSrv, "target-unattached", "oom", 9)
		ev := unattachedEC.waitForNew(t, EventPageCrashed, cp, 2*time.Second)
		data := decodeCrashData(t, ev)
		assert.Equal(t, "target-unattached", data["target_id"])
		assert.Equal(t, "page", data["target_type"])
		assert.Equal(t, "https://unattached.example.com", data["url"])
		assert.Equal(t, "oom", data["status"])
		assert.Equal(t, float64(9), data["error_code"])
		assert.Equal(t, "target-unattached", (*ev.Source.Metadata)[MetadataKeyTargetID])
		assert.Equal(t, "page", (*ev.Source.Metadata)[MetadataKeyTargetType])
		assert.NotContains(t, *ev.Source.Metadata, MetadataKeyCDPSessionID)
		assertSingleCrash(t, unattachedEC, cp, settleWait)
	})
}

func TestTargetCrashedCanceledOnTelemetryDisable(t *testing.T) {
	srv := newTestServer(t)
	defer srv.close()
	m, ec, cleanup := startMonitor(t, srv, nil)
	defer cleanup()

	attachCrashTarget(t, srv, m, "sess-cancel", "target-cancel", "page", "https://cancel.example.com")
	cp := ec.checkpoint()
	sendInspectorCrash(t, srv, "sess-cancel")
	require.Eventually(t, func() bool {
		m.crashes.mu.Lock()
		_, pending := m.crashes.pending["target-cancel"]
		m.crashes.mu.Unlock()
		return pending
	}, time.Second, time.Millisecond)

	require.NoError(t, m.SetTelemetry(false))
	ec.assertNone(t, EventPageCrashed, cp, crashReasonWait+50*time.Millisecond)
}

// A crash on a session the monitor never attached to still emits page_crashed,
// with target_type normalized to "other" in both data and source metadata.
func TestTargetCrashedUntracked(t *testing.T) {
	srv := newTestServer(t)
	defer srv.close()
	_, ec, cleanup := startMonitor(t, srv, nil)
	defer cleanup()

	sendInspectorCrash(t, srv, "sess-unknown")
	ev := ec.waitFor(t, EventPageCrashed, 2*time.Second)
	assert.Equal(t, events.Page, ev.Category)
	data := decodeCrashData(t, ev)
	assert.Equal(t, "other", data["target_type"])
	assert.Equal(t, "", data["target_id"])
	assert.Equal(t, "", data["url"])
	assert.Equal(t, "other", (*ev.Source.Metadata)[MetadataKeyTargetType])
}
