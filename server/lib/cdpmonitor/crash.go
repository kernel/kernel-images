package cdpmonitor

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/kernel/kernel-images/server/lib/events"
	oapi "github.com/kernel/kernel-images/server/lib/oapi"
)

const (
	// crashReasonWait bounds how long Inspector.targetCrashed waits for a
	// companion Target.targetCrashed on the root session carrying status and
	// errorCode. Chromium emits both consecutively (~1 ms apart) for
	// frame-backed targets; workers only emit Inspector.targetCrashed and
	// publish without a reason when this timer elapses.
	crashReasonWait = 200 * time.Millisecond

	// recentCrashDedupWindow bounds one-shot deduplication between paired
	// Target.targetCrashed / Inspector.targetCrashed events and recent detaches.
	recentCrashDedupWindow = time.Second
)

type detachedSession struct {
	info       targetInfo
	detachedAt time.Time
}

type pendingCrash struct {
	observedAt time.Time
	sessionID  string
	info       targetInfo
	ctx        context.Context
	timer      *time.Timer
}

type recentCrash struct {
	fromTarget bool
	at         time.Time
}

type crashPublishFunc func(observedAt time.Time, sessionID string, info targetInfo, sourceEvent string, status *string, errorCode *int)

// crashTracker correlates CDP Inspector.targetCrashed (session-scoped, no
// params) with Target.targetCrashed (root-scoped, carries status + errorCode)
// so each crash emits one page_crashed event.
//
// Lock order: publishMu -> mu (never reversed).
type crashTracker struct {
	publish   crashPublishFunc
	publishMu sync.Mutex // fences fallback timer publication against reset()
	mu        sync.Mutex
	pending   map[string]*pendingCrash // targetID -> awaiting Target.targetCrashed
	recent    map[string]recentCrash   // targetID -> one-shot dedup for out-of-order/late pairs
}

func newCrashTracker(publish crashPublishFunc) *crashTracker {
	return &crashTracker{
		publish: publish,
		pending: make(map[string]*pendingCrash),
		recent:  make(map[string]recentCrash),
	}
}

func (c *crashTracker) consumeRecentLocked(targetID string, fromTarget bool, now time.Time) bool {
	rec, ok := c.recent[targetID]
	if !ok || rec.fromTarget != fromTarget {
		return false
	}
	delete(c.recent, targetID)
	return now.Sub(rec.at) <= recentCrashDedupWindow
}

func (c *crashTracker) recordRecentLocked(targetID string, fromTarget bool, now time.Time) {
	for id, rec := range c.recent {
		if now.Sub(rec.at) > recentCrashDedupWindow {
			delete(c.recent, id)
		}
	}
	c.recent[targetID] = recentCrash{fromTarget: fromTarget, at: now}
}

func (c *crashTracker) onInspectorCrash(ctx context.Context, observedAt time.Time, sessionID string, info targetInfo) {
	if info.targetID == "" {
		c.publish(observedAt, sessionID, info, "Inspector.targetCrashed", nil, nil)
		return
	}
	var prev *pendingCrash
	c.mu.Lock()
	if c.consumeRecentLocked(info.targetID, true, observedAt) {
		c.mu.Unlock()
		return
	}
	if existing := c.pending[info.targetID]; existing != nil {
		existing.timer.Stop()
		prev = existing
	}
	pc := &pendingCrash{observedAt: observedAt, sessionID: sessionID, info: info, ctx: ctx}
	pc.timer = time.AfterFunc(crashReasonWait, func() { c.flush(info.targetID, pc) })
	c.pending[info.targetID] = pc
	c.mu.Unlock()

	if prev != nil {
		c.publish(prev.observedAt, prev.sessionID, prev.info, "Inspector.targetCrashed", nil, nil)
	}
}

func (c *crashTracker) onTargetCrash(observedAt time.Time, p cdpTargetTargetCrashedParams, resolve func(string, time.Time) (string, targetInfo)) {
	if p.TargetID == "" {
		return
	}
	c.mu.Lock()
	if pc := c.pending[p.TargetID]; pc != nil {
		delete(c.pending, p.TargetID)
		pc.timer.Stop()
		c.mu.Unlock()
		c.publish(pc.observedAt, pc.sessionID, pc.info, "Target.targetCrashed", optPtr(p.Status), ptrOf(p.ErrorCode))
		return
	}
	if c.consumeRecentLocked(p.TargetID, false, observedAt) {
		c.mu.Unlock()
		return
	}
	c.recordRecentLocked(p.TargetID, true, observedAt)
	c.mu.Unlock()

	sessionID, info := resolve(p.TargetID, observedAt)
	c.publish(observedAt, sessionID, info, "Target.targetCrashed", optPtr(p.Status), ptrOf(p.ErrorCode))
}

func (c *crashTracker) flush(targetID string, pc *pendingCrash) {
	c.publishMu.Lock()
	defer c.publishMu.Unlock()
	c.mu.Lock()
	if c.pending[targetID] != pc {
		c.mu.Unlock()
		return
	}
	delete(c.pending, targetID)
	if pc.ctx.Err() != nil {
		c.mu.Unlock()
		return
	}
	c.recordRecentLocked(targetID, false, time.Now())
	c.mu.Unlock()
	c.publish(pc.observedAt, pc.sessionID, pc.info, "Inspector.targetCrashed", nil, nil)
}

func (c *crashTracker) reset() {
	c.mu.Lock()
	for id, pc := range c.pending {
		pc.timer.Stop()
		delete(c.pending, id)
	}
	c.pending = make(map[string]*pendingCrash)
	c.recent = make(map[string]recentCrash)
	c.mu.Unlock()
	c.publishMu.Lock()
	c.publishMu.Unlock()
}

func targetInfoFromCDP(t cdpTargetTargetInfo) targetInfo {
	return targetInfo{
		title:         t.Title,
		openerID:      t.OpenerID,
		targetID:      t.TargetID,
		url:           t.URL,
		targetType:    t.Type,
		parentFrameID: t.ParentFrameID,
	}
}

// recordTargetLocked tracks latest target info for crash attribution on
// unattached targets. Dedicated workers are excluded because Chrome does not
// emit root-level Target.targetDestroyed or Target.targetCrashed for them.
func (m *Monitor) recordTargetLocked(info targetInfo) {
	if info.targetID != "" && info.targetType != string(oapi.BrowserTargetTypeWorker) {
		m.targets[info.targetID] = info
	}
}

func (m *Monitor) handleTargetCrashed(ctx context.Context, sessionID string) {
	observedAt := time.Now()
	m.sessionsMu.Lock()
	info, tracked := m.sessions[sessionID]
	if !tracked {
		if detached, ok := m.recentDetachedSessions[sessionID]; ok {
			delete(m.recentDetachedSessions, sessionID)
			if observedAt.Sub(detached.detachedAt) <= recentCrashDedupWindow {
				info, tracked = detached.info, true
			}
		}
	}
	m.sessionsMu.Unlock()

	if !tracked {
		m.log.Warn("cdpmonitor: target crashed on untracked session", "session", sessionID)
	}
	m.crashes.onInspectorCrash(ctx, observedAt, sessionID, info)
}

func (m *Monitor) handleTargetDomainCrashed(p cdpTargetTargetCrashedParams) {
	m.crashes.onTargetCrash(time.Now(), p, m.resolveCrashedTarget)
}

func (m *Monitor) resolveCrashedTarget(targetID string, now time.Time) (string, targetInfo) {
	m.sessionsMu.RLock()
	defer m.sessionsMu.RUnlock()
	for id, candidate := range m.sessions {
		if candidate.targetID == targetID {
			return id, candidate
		}
	}
	// Keep the detached entry in place so a trailing Inspector.targetCrashed on
	// the same session can still recover targetID and deduplicate.
	for id, detached := range m.recentDetachedSessions {
		if detached.info.targetID == targetID && now.Sub(detached.detachedAt) <= recentCrashDedupWindow {
			return id, detached.info
		}
	}
	if target, ok := m.targets[targetID]; ok {
		return "", target
	}
	return "", targetInfo{targetID: targetID}
}

func (m *Monitor) publishPageCrashed(observedAt time.Time, sessionID string, info targetInfo, sourceEvent string, status *string, errorCode *int) {
	targetType := oapi.BrowserTargetType(info.targetType)
	if !targetType.Valid() {
		targetType = oapi.BrowserTargetTypeOther
	}
	data, _ := json.Marshal(oapi.BrowserPageCrashedEventData{
		TargetId:   info.targetID,
		TargetType: targetType,
		Url:        info.url,
		Status:     status,
		ErrorCode:  errorCode,
	})
	meta := targetMetadata(info)
	meta[MetadataKeyTargetType] = string(targetType)
	m.publishEventAt(observedAt, EventPageCrashed, events.Page, oapi.BrowserEventSource{Kind: oapi.Cdp, Metadata: &meta}, sourceEvent, data, sessionID)
}
