package cdpmonitor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/kernel/kernel-images/server/lib/events"
	oapi "github.com/kernel/kernel-images/server/lib/oapi"
)

// exceptionMessage derives a human-readable message from a Runtime.exceptionThrown
// exception RemoteObject. CDP's exceptionDetails.text is only a generic prefix
// ("Uncaught" / "Uncaught (in promise)"); the real message lives here. Prefers the
// first line of the object's description (e.g. "Error: boom") since the full stack
// is already captured separately, falls back to the thrown value for non-Error
// throws, then to the generic text.
func exceptionMessage(exc json.RawMessage, fallback string) string {
	if len(exc) == 0 {
		return fallback
	}
	var o cdpRemoteObject
	if err := json.Unmarshal(exc, &o); err != nil {
		return fallback
	}
	if o.Description != "" {
		if i := strings.IndexByte(o.Description, '\n'); i >= 0 {
			return o.Description[:i]
		}
		return o.Description
	}
	// Symbol, BigInt, NaN, and ±Infinity throws carry no value/description; CDP
	// puts them here.
	if o.UnserializableValue != "" {
		return o.UnserializableValue
	}
	if len(o.Value) > 0 {
		var v any
		if json.Unmarshal(o.Value, &v) == nil {
			// A thrown JSON null unmarshals to nil, which %v renders as the
			// useless "<nil>"; fall back to the generic text instead.
			if v == nil {
				return fallback
			}
			return fmt.Sprintf("%v", v)
		}
		return string(o.Value)
	}
	return fallback
}

// logUnmarshalErr logs a Debug message when a handler can't parse CDP params.
// These indicate Chrome sent an unexpected params shape, rare and non-actionable
// at Warn/Error level, but useful in verbose mode.
func (m *Monitor) logUnmarshalErr(method string, err error) {
	m.log.Debug("cdpmonitor: failed to parse CDP params", "method", method, "err", err)
}

// publishEvent stamps common fields and publishes an event.
func (m *Monitor) publishEvent(eventType string, category oapi.TelemetryEventCategory, source oapi.BrowserEventSource, sourceEvent string, data json.RawMessage, sessionID string) {
	m.publishEventAt(time.Now(), eventType, category, source, sourceEvent, data, sessionID)
}

func (m *Monitor) publishEventAt(observedAt time.Time, eventType string, category oapi.TelemetryEventCategory, source oapi.BrowserEventSource, sourceEvent string, data json.RawMessage, sessionID string) {
	src := source
	src.Event = &sourceEvent
	if sessionID != "" {
		meta := make(map[string]string)
		if src.Metadata != nil {
			for k, v := range *src.Metadata {
				meta[k] = v
			}
		}
		meta[MetadataKeyCDPSessionID] = sessionID
		// Asynchronous network events carry the origin observed at request time.
		if _, snapshotted := meta[MetadataKeyTargetID]; !snapshotted {
			m.sessionsMu.RLock()
			info := m.sessions[sessionID]
			m.sessionsMu.RUnlock()
			for k, v := range targetMetadata(info) {
				meta[k] = v
			}
		}
		src.Metadata = &meta
	}
	m.publish(events.Event{
		Ts:       observedAt.UnixMicro(),
		Type:     eventType,
		Category: category,
		Source:   src,
		Data:     data,
	})
}

// decodeParams unmarshals msg.Params into dst, logging on failure.
// Returns true on success so dispatch can gate the handler call.
func (m *Monitor) decodeParams(method string, params json.RawMessage, dst any) bool {
	if err := json.Unmarshal(params, dst); err != nil {
		m.logUnmarshalErr(method, err)
		return false
	}
	return true
}

// dispatchEvent routes a CDP event to its handler.
func (m *Monitor) dispatchEvent(msg cdpMessage) {
	if msg.Method == "Network.loadingFinished" || msg.Method == "Network.loadingFailed" {
		var p struct {
			RequestID string `json:"requestId"`
			ErrorText string `json:"errorText"`
		}
		if m.decodeParams(msg.Method, msg.Params, &p) {
			if msg.Method == "Network.loadingFinished" {
				p.ErrorText = ""
			}
			m.network.terminal(msg.SessionID, p.RequestID, p.ErrorText)
		}
	}
	if !m.captureEnabled() || m.telemetryChanging.Load() || !m.telemetryMu.TryRLock() {
		return
	}
	defer m.telemetryMu.RUnlock()
	if !m.telemetryEnabled {
		return
	}
	ctx := m.telemetryCtx
	if ctx.Err() != nil {
		return
	}

	switch msg.Method {
	case "Runtime.consoleAPICalled":
		var p cdpRuntimeConsoleAPICalledParams
		if m.decodeParams(msg.Method, msg.Params, &p) {
			m.handleConsole(p, msg.SessionID)
		}
	case "Runtime.exceptionThrown":
		var p cdpRuntimeExceptionThrownParams
		if m.decodeParams(msg.Method, msg.Params, &p) {
			m.handleExceptionThrown(ctx, p, msg.SessionID)
		}
	case "Runtime.bindingCalled":
		var p cdpRuntimeBindingCalledParams
		if m.decodeParams(msg.Method, msg.Params, &p) {
			m.handleBindingCalled(p, msg.SessionID)
		}
	case "Network.requestWillBeSent":
		var p cdpNetworkRequestWillBeSentParams
		if m.decodeParams(msg.Method, msg.Params, &p) {
			m.handleNetworkRequest(p, msg.SessionID)
		}
	case "Network.requestWillBeSentExtraInfo":
		var p cdpNetworkRequestWillBeSentExtraInfoParams
		if m.decodeParams(msg.Method, msg.Params, &p) {
			m.handleRequestExtraInfo(p, msg.SessionID)
		}
	case "Network.responseReceived":
		var p cdpNetworkResponseReceivedParams
		if m.decodeParams(msg.Method, msg.Params, &p) {
			m.handleResponseReceived(p, msg.SessionID)
		}
	case "Network.loadingFinished":
		var p cdpNetworkLoadingFinishedParams
		if m.decodeParams(msg.Method, msg.Params, &p) {
			m.handleLoadingFinished(ctx, p, msg.SessionID)
		}
	case "Network.loadingFailed":
		var p cdpNetworkLoadingFailedParams
		if m.decodeParams(msg.Method, msg.Params, &p) {
			m.handleLoadingFailed(p, msg.SessionID)
		}
	case "Page.frameNavigated":
		var p cdpPageFrameNavigatedParams
		if m.decodeParams(msg.Method, msg.Params, &p) {
			m.handleFrameNavigated(p, msg.SessionID)
		}
	case "Page.domContentEventFired":
		var p cdpPageDomContentEventFiredParams
		if m.decodeParams(msg.Method, msg.Params, &p) {
			m.handleDOMContentLoaded(p, msg.SessionID)
		}
	case "Page.loadEventFired":
		var p cdpPageLoadEventFiredParams
		if m.decodeParams(msg.Method, msg.Params, &p) {
			m.handleLoadEventFired(ctx, p, msg.SessionID)
		}
	case "PerformanceTimeline.timelineEventAdded":
		var p cdpPerformanceTimelineEventAddedParams
		if m.decodeParams(msg.Method, msg.Params, &p) {
			m.handleTimelineEvent(p, msg.SessionID)
		}
	case "Inspector.targetCrashed":
		// No params; the crashed target is identified by the session it fires on.
		m.handleTargetCrashed(msg.SessionID)
	case "Target.targetCrashed":
		var p cdpTargetTargetCrashedParams
		if m.decodeParams(msg.Method, msg.Params, &p) {
			m.handleTargetDomainCrashed(p)
		}
	}
}

const (
	// crashReasonWait bounds how long an Inspector.targetCrashed event waits for
	// its companion Target.targetCrashed event on the root session, which carries
	// Chrome's termination status and error code. In Chromium both notifications
	// are emitted consecutively from RenderFrameDevToolsAgentHost::RenderProcessExited,
	// typically within 1 ms; workers only emit Inspector.targetCrashed and fall
	// back to publishing without a reason when this timer elapses.
	crashReasonWait = 200 * time.Millisecond

	// recentCrashDedupWindow bounds one-shot deduplication between paired
	// Target.targetCrashed and Inspector.targetCrashed notifications and recent
	// session detaches for the same crash.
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

func pruneCrashDedupLocked(m map[string]time.Time, now time.Time) {
	for id, ts := range m {
		if now.Sub(ts) > recentCrashDedupWindow {
			delete(m, id)
		}
	}
}

// handleTargetCrashed handles CDP Inspector.targetCrashed for sessionID.
// When the session maps to a known target ID, publication is deferred briefly so a
// companion Target.targetCrashed event can supply status and error_code without
// emitting duplicates.
func (m *Monitor) handleTargetCrashed(sessionID string) {
	ctx := m.telemetryCtx
	observedAt := time.Now()
	m.sessionsMu.Lock()
	info, tracked := m.sessions[sessionID]
	if !tracked {
		if detached, ok := m.recentDetachedSessions[sessionID]; ok {
			delete(m.recentDetachedSessions, sessionID)
			if observedAt.Sub(detached.detachedAt) <= recentCrashDedupWindow {
				info = detached.info
				tracked = true
			}
		}
	}
	m.sessionsMu.Unlock()

	// A crash on a session we never attached to shouldn't happen, but if it
	// does, still emit the event (the crash is real) rather than dropping it.
	if !tracked {
		m.log.Warn("cdpmonitor: target crashed on untracked session", "session", sessionID)
	}
	if info.targetID == "" {
		m.publishPageCrashed(observedAt, sessionID, info, "Inspector.targetCrashed", nil, nil)
		return
	}

	var prev *pendingCrash
	m.crashMu.Lock()
	if recent, ok := m.recentTargetCrashes[info.targetID]; ok {
		delete(m.recentTargetCrashes, info.targetID)
		if observedAt.Sub(recent) <= recentCrashDedupWindow {
			m.crashMu.Unlock()
			return
		}
	}
	if existing := m.pendingCrashes[info.targetID]; existing != nil {
		existing.timer.Stop()
		prev = existing
	}
	pc := &pendingCrash{
		observedAt: observedAt,
		sessionID:  sessionID,
		info:       info,
		ctx:        ctx,
	}
	pc.timer = time.AfterFunc(crashReasonWait, func() {
		m.flushPendingCrash(info.targetID, pc)
	})
	m.pendingCrashes[info.targetID] = pc
	m.crashMu.Unlock()

	if prev != nil {
		m.publishPageCrashed(prev.observedAt, prev.sessionID, prev.info, "Inspector.targetCrashed", nil, nil)
	}
}

// handleTargetDomainCrashed handles CDP Target.targetCrashed on the root session,
// supplying Chrome's termination status and error code. If Inspector.targetCrashed
// already arrived for this target, it cancels the pending fallback timer and
// publishes one enriched page_crashed event.
func (m *Monitor) handleTargetDomainCrashed(p cdpTargetTargetCrashedParams) {
	observedAt := time.Now()
	var pc *pendingCrash
	if p.TargetID != "" {
		m.crashMu.Lock()
		if existing := m.pendingCrashes[p.TargetID]; existing != nil {
			delete(m.pendingCrashes, p.TargetID)
			existing.timer.Stop()
			pc = existing
		} else if recent, ok := m.recentInspectorCrashes[p.TargetID]; ok {
			delete(m.recentInspectorCrashes, p.TargetID)
			if observedAt.Sub(recent) <= recentCrashDedupWindow {
				m.crashMu.Unlock()
				return
			}
			pruneCrashDedupLocked(m.recentTargetCrashes, observedAt)
			m.recentTargetCrashes[p.TargetID] = observedAt
		} else {
			pruneCrashDedupLocked(m.recentTargetCrashes, observedAt)
			m.recentTargetCrashes[p.TargetID] = observedAt
		}
		m.crashMu.Unlock()
	}

	var (
		sessionID       string
		info            targetInfo
		eventObservedAt time.Time
	)
	if pc != nil {
		sessionID = pc.sessionID
		info = pc.info
		eventObservedAt = pc.observedAt
	} else {
		eventObservedAt = observedAt
		m.sessionsMu.RLock()
		for id, candidate := range m.sessions {
			if candidate.targetID == p.TargetID {
				sessionID = id
				info = candidate
				break
			}
		}
		if info.targetID == "" {
			if target, ok := m.targets[p.TargetID]; ok {
				info = target
			} else {
				info = targetInfo{targetID: p.TargetID}
			}
		}
		m.sessionsMu.RUnlock()
	}

	m.publishPageCrashed(eventObservedAt, sessionID, info, "Target.targetCrashed", optPtr(p.Status), ptrOf(p.ErrorCode))
}

func (m *Monitor) flushPendingCrash(targetID string, pc *pendingCrash) {
	m.computedPublishMu.Lock()
	defer m.computedPublishMu.Unlock()
	m.crashMu.Lock()
	if m.pendingCrashes[targetID] != pc {
		m.crashMu.Unlock()
		return
	}
	delete(m.pendingCrashes, targetID)
	if pc.ctx.Err() != nil {
		m.crashMu.Unlock()
		return
	}
	now := time.Now()
	pruneCrashDedupLocked(m.recentInspectorCrashes, now)
	m.recentInspectorCrashes[targetID] = now
	m.crashMu.Unlock()
	m.publishPageCrashed(pc.observedAt, pc.sessionID, pc.info, "Inspector.targetCrashed", nil, nil)
}

func (m *Monitor) clearPendingCrashes() {
	m.crashMu.Lock()
	for id, pc := range m.pendingCrashes {
		pc.timer.Stop()
		delete(m.pendingCrashes, id)
	}
	clear(m.recentTargetCrashes)
	clear(m.recentInspectorCrashes)
	m.crashMu.Unlock()
}

func (m *Monitor) publishPageCrashed(observedAt time.Time, sessionID string, info targetInfo, sourceEvent string, status *string, errorCode *int) {
	// Fall back to "other" so target_type stays a valid BrowserTargetType rather
	// than an empty or unrecognized string.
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
	source := oapi.BrowserEventSource{Kind: oapi.Cdp}
	if info.targetID != "" {
		meta := targetMetadata(info)
		meta[MetadataKeyTargetType] = string(targetType)
		source.Metadata = &meta
	}
	m.publishEventAt(observedAt, EventPageCrashed, events.Page, source, sourceEvent, data, sessionID)
}

func (m *Monitor) handleConsole(p cdpRuntimeConsoleAPICalledParams, sessionID string) {
	text := ""
	if len(p.Args) > 0 {
		text = consoleArgString(p.Args[0])
	}
	argValues := make([]string, 0, len(p.Args))
	for _, a := range p.Args {
		argValues = append(argValues, consoleArgString(a))
	}
	eventType := EventConsoleLog
	if p.Type == "error" {
		eventType = EventConsoleError
	}
	cs := m.computedFor(sessionID)
	sid, tid, ttype, fid, lid, url, nseq := cs.currentNavCtxFields()
	var stackTrace *oapi.BrowserCallStack
	if len(p.StackTrace) > 0 {
		stackTrace = &oapi.BrowserCallStack{}
		_ = json.Unmarshal(p.StackTrace, stackTrace)
	}
	data, _ := json.Marshal(oapi.BrowserConsoleLogEventData{
		SessionId:  sid,
		TargetId:   tid,
		TargetType: oapi.BrowserTargetType(ttype),
		FrameId:    ptrOf(fid),
		LoaderId:   ptrOf(lid),
		Url:        ptrOf(url),
		NavSeq:     nseq,
		Level:      p.Type,
		Text:       text,
		Args:       ptrOf(argValues),
		StackTrace: stackTrace,
	})
	m.publishEvent(eventType, events.Console, oapi.BrowserEventSource{Kind: oapi.Cdp}, "Runtime.consoleAPICalled", data, sessionID)
}

func (m *Monitor) handleExceptionThrown(ctx context.Context, p cdpRuntimeExceptionThrownParams, sessionID string) {
	cs := m.computedFor(sessionID)
	sid, tid, ttype, fid, lid, url, nseq := cs.currentNavCtxFields()
	var stackTrace *oapi.BrowserCallStack
	if len(p.ExceptionDetails.StackTrace) > 0 {
		stackTrace = &oapi.BrowserCallStack{}
		_ = json.Unmarshal(p.ExceptionDetails.StackTrace, stackTrace)
	}
	// CDP's exceptionDetails.text is only a prefix ("Uncaught" / "Uncaught (in
	// promise)"). Append the error message so text reads like the console line,
	// e.g. "Uncaught Error: boom". An empty derived message keeps just the prefix
	// (passing "" as the fallback avoids a "Uncaught Uncaught" doubling).
	text := p.ExceptionDetails.Text
	if msg := exceptionMessage(p.ExceptionDetails.Exception, ""); msg != "" {
		text = strings.TrimSpace(text + " " + msg)
	}
	// source_url is the script file URL; distinct from nav context's url (the page URL).
	data, _ := json.Marshal(oapi.BrowserConsoleErrorEventData{
		SessionId:  sid,
		TargetId:   tid,
		TargetType: oapi.BrowserTargetType(ttype),
		FrameId:    ptrOf(fid),
		LoaderId:   ptrOf(lid),
		Url:        ptrOf(url),
		NavSeq:     nseq,
		Text:       text,
		Line:       ptrOf(p.ExceptionDetails.LineNumber),
		Column:     ptrOf(p.ExceptionDetails.ColumnNumber),
		SourceUrl:  ptrOf(p.ExceptionDetails.URL),
		StackTrace: stackTrace,
	})
	m.publishEvent(EventConsoleError, events.Console, oapi.BrowserEventSource{Kind: oapi.Cdp}, "Runtime.exceptionThrown", data, sessionID)
	m.tryScreenshot(ctx, "Runtime.exceptionThrown", sessionID)
}

// bindingMinInterval is the minimum time between accepted __kernelEvent binding
// calls per session. This caps throughput at 20 events/s per session, preventing
// a misbehaving page from flooding the event pipeline.
const bindingMinInterval = 50 * time.Millisecond

// bindingKeyMinInterval caps interaction_key at 1000 events/s. Typing produces
// keystrokes in bursts faster than other interaction events, and a dropped key
// leaves the recorded input incomplete, so keys get a higher cap; the cap still
// bounds a page that synthesises a keydown flood.
const bindingKeyMinInterval = time.Millisecond

// bindingIntervalFor returns the minimum spacing between accepted binding events
// of the given type.
func bindingIntervalFor(eventType string) time.Duration {
	if eventType == EventInteractionKey {
		return bindingKeyMinInterval
	}
	return bindingMinInterval
}

// handleBindingCalled processes __kernelEvent binding calls from the page.
func (m *Monitor) handleBindingCalled(p cdpRuntimeBindingCalledParams, sessionID string) {
	if p.Name != bindingName {
		return
	}

	payload := json.RawMessage(p.Payload)
	if !json.Valid(payload) {
		return
	}
	var header struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(payload, &header); err != nil {
		return
	}
	switch header.Type {
	case EventInteractionClick, EventInteractionKey, EventScrollSettled:
	default:
		return
	}

	// Rate-limit per (session, event type) so a misbehaving page cannot flood the
	// pipeline. interaction_key uses a higher cap (bindingKeyMinInterval); other
	// event types use bindingMinInterval.
	minInterval := bindingIntervalFor(header.Type)
	now := time.Now()
	rateKey := sessionID + ":" + header.Type
	m.bindingRateMu.Lock()
	last := m.bindingLastSeen[rateKey]
	if now.Sub(last) < minInterval {
		m.bindingRateMu.Unlock()
		return
	}
	m.bindingLastSeen[rateKey] = now
	m.bindingRateMu.Unlock()

	var payloadMap map[string]any
	_ = json.Unmarshal(payload, &payloadMap)
	cs := m.computedFor(sessionID)
	m.publishEvent(header.Type, events.Interaction, oapi.BrowserEventSource{Kind: oapi.Cdp}, "Runtime.bindingCalled", cs.navDataWith(payloadMap), sessionID)
}

// handleTimelineEvent processes PerformanceTimeline layout-shift and LCP events.
func (m *Monitor) handleTimelineEvent(p cdpPerformanceTimelineEventAddedParams, sessionID string) {
	switch p.Event.Type {
	case timelineEventLayoutShift:
		// source_frame_id is the frame where the shift occurred; distinct from nav
		// context's frame_id (the top-level navigated frame).
		cs := m.computedFor(sessionID)
		sid, tid, ttype, fid, lid, url, nseq := cs.currentNavCtxFields()
		payload := oapi.BrowserPageLayoutShiftEventData{
			SessionId:     sid,
			TargetId:      tid,
			TargetType:    oapi.BrowserTargetType(ttype),
			FrameId:       ptrOf(fid),
			LoaderId:      ptrOf(lid),
			Url:           ptrOf(url),
			NavSeq:        nseq,
			SourceFrameId: p.Event.FrameID,
			Time:          float32(p.Event.Time),
			Duration:      float32(p.Event.Duration),
		}
		var shift cdpLayoutShiftDetails
		if p.Event.LayoutShiftDetails != nil && json.Unmarshal(p.Event.LayoutShiftDetails, &shift) == nil {
			payload.LayoutShiftDetails = &struct {
				HadRecentInput *bool    `json:"had_recent_input,omitempty"`
				Value          *float32 `json:"value,omitempty"`
			}{
				Value:          ptrOf(float32(shift.Value)),
				HadRecentInput: ptrOf(shift.HadRecentInput),
			}
		}
		data, _ := json.Marshal(payload)
		m.publishEvent(EventLayoutShift, events.Page, oapi.BrowserEventSource{Kind: oapi.Cdp}, "PerformanceTimeline.timelineEventAdded", data, sessionID)
		if cs != nil {
			cs.onLayoutShift()
		}

	case timelineEventLCP:
		cs := m.computedFor(sessionID)
		sid, tid, ttype, fid, lid, url, nseq := cs.currentNavCtxFields()
		lcpPayload := oapi.BrowserPageLcpEventData{
			SessionId:     sid,
			TargetId:      tid,
			TargetType:    oapi.BrowserTargetType(ttype),
			FrameId:       ptrOf(fid),
			LoaderId:      ptrOf(lid),
			Url:           ptrOf(url),
			NavSeq:        nseq,
			SourceFrameId: p.Event.FrameID,
			Time:          float32(p.Event.Time),
		}
		var lcp cdpLcpDetails
		if p.Event.LcpDetails != nil && json.Unmarshal(p.Event.LcpDetails, &lcp) == nil {
			lcpPayload.LcpDetails = &struct {
				ElementId  *string  `json:"element_id,omitempty"`
				LoadTime   *float32 `json:"load_time,omitempty"`
				NodeId     *int     `json:"node_id,omitempty"`
				RenderTime *float32 `json:"render_time,omitempty"`
				Size       *float32 `json:"size,omitempty"`
				Url        *string  `json:"url,omitempty"`
			}{
				RenderTime: ptrOf(float32(lcp.RenderTime)),
				LoadTime:   ptrOf(float32(lcp.LoadTime)),
				Size:       ptrOf(float32(lcp.Size)),
				ElementId:  ptrOf(lcp.ElementID),
				Url:        ptrOf(lcp.URL),
				NodeId:     ptrOf(lcp.NodeID),
			}
		}
		data, _ := json.Marshal(lcpPayload)
		m.publishEvent(EventLCP, events.Page, oapi.BrowserEventSource{Kind: oapi.Cdp}, "PerformanceTimeline.timelineEventAdded", data, sessionID)
	}
}

// handleNetworkRequest publishes network_request events.
// NOTE: events include raw headers, post_data, and (on response) truncated
// bodies which may contain cookies, bearer tokens, or other credentials.
// This mirrors what CDP/DevTools itself exposes. Consumers should treat the
// event stream as privileged data; opt-in redaction can be added later.
func (m *Monitor) handleNetworkRequest(p cdpNetworkRequestWillBeSentParams, sessionID string) {
	observedAt := time.Now()
	// Extract only the initiator type; the stack trace is too verbose and dominates event size.
	var initiatorType string
	var raw struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(p.Initiator, &raw) == nil {
		initiatorType = raw.Type
	}

	m.sessionsMu.RLock()
	info := m.sessions[sessionID]
	m.sessionsMu.RUnlock()
	cs := m.computedFor(sessionID)
	var navSeq int64
	countedNavSeq := -1
	if cs != nil {
		countedNavSeq = cs.currentNavSeq()
		navSeq = int64(countedNavSeq)
	}

	// Redirects reuse the same requestId and fire additional requestWillBeSent
	// events, but only a single loadingFinished fires per chain. Only increment
	// netPending for genuinely new requests to avoid permanently inflating the
	// counter and blocking network_idle.
	key := networkRequestKey{sessionID, p.RequestID}
	m.pendReqMu.Lock()
	existing, isRedirect := m.pendingRequests[key]
	addedAt := existing.addedAt
	if !isRedirect {
		addedAt = time.Now()
	} else {
		navSeq = existing.navSeq
		countedNavSeq = existing.countedNavSeq
		cs = existing.countedState
		m.resolveNetworkHeadersLocked(existing.hop, p.RedirectHasExtraInfo)
	}
	m.pendingRequests[key] = networkReqState{
		sessionID:     sessionID,
		method:        p.Request.Method,
		url:           p.Request.URL,
		headers:       p.Request.Headers,
		postData:      p.Request.PostData,
		resourceType:  p.Type,
		loaderID:      p.LoaderID,
		frameID:       p.FrameID,
		navSeq:        navSeq,
		countedNavSeq: countedNavSeq,
		countedState:  cs,
		addedAt:       addedAt,
	}
	m.pendReqMu.Unlock()
	var hdrs oapi.BrowserHttpHeaders
	_ = json.Unmarshal(p.Request.Headers, &hdrs)
	payload := oapi.BrowserNetworkRequestEventData{
		SessionId:     sessionID,
		TargetId:      info.targetID,
		TargetType:    oapi.BrowserTargetType(info.targetType),
		FrameId:       ptrOf(p.FrameID),
		LoaderId:      ptrOf(p.LoaderID),
		Url:           ptrOf(p.Request.URL),
		NavSeq:        navSeq,
		RequestId:     p.RequestID,
		Method:        p.Request.Method,
		DocumentUrl:   p.DocumentURL,
		Headers:       hdrs,
		InitiatorType: initiatorType,
	}
	if p.Request.PostData != "" {
		payload.PostData = ptrOf(p.Request.PostData)
	}
	if p.Type != "" {
		payload.ResourceType = ptrOf(p.Type)
	}
	if isRedirect {
		payload.IsRedirect = ptrOf(true)
		payload.RedirectUrl = ptrOf(existing.url)
	}
	m.pendReqMu.Lock()
	requestInfo := info
	if p.DocumentURL != "" {
		requestInfo.url = p.DocumentURL
	}
	hop := m.queueNetworkRequestLocked(key, payload, requestInfo, observedAt)
	state := m.pendingRequests[key]
	state.hop = hop
	m.pendingRequests[key] = state
	m.pendReqMu.Unlock()
	var redirectPublished <-chan struct{}
	if isRedirect && len(p.RedirectResponse) != 0 {
		var response cdpNetworkResponse
		if json.Unmarshal(p.RedirectResponse, &response) == nil {
			existing.status, existing.statusText = response.Status, response.StatusText
			existing.resHeaders, existing.mimeType = response.Headers, response.MimeType
			redirectPublished = m.emitNetworkResponse(m.telemetryCtx, observedAt, key, existing, info, true)
		}
	}
	m.publishNetworkRequest(m.telemetryCtx, key, hop, redirectPublished)
	if !isRedirect && cs != nil {
		cs.onRequest()
	}
}

func (m *Monitor) handleResponseReceived(p cdpNetworkResponseReceivedParams, sessionID string) {
	observedAt := time.Now()
	key := networkRequestKey{sessionID, p.RequestID}
	m.pendReqMu.Lock()
	var (
		state networkReqState
		ok    bool
	)
	if st, present := m.pendingRequests[key]; present {
		st.status = p.Response.Status
		st.statusText = p.Response.StatusText
		st.resHeaders = p.Response.Headers
		st.mimeType = p.Response.MimeType
		m.resolveNetworkHeadersLocked(st.hop, p.HasExtraInfo)
		m.pendingRequests[key] = st
		state, ok = st, true
	}
	m.pendReqMu.Unlock()

	// Branded proxy error pages are served as 502, or as 403 when the
	// session's network policy blocks the destination, so gate detection on
	// those statuses exactly and leave every other response paying nothing
	// extra beyond the status compare.
	code, isProxyErr := "", false
	if p.Response.Status == 502 || p.Response.Status == 403 {
		code, isProxyErr = proxyErrorCode(p.Response.Headers)
	}
	if !isProxyErr {
		return
	}

	var (
		navSeq  int64
		method  string
		url     *string
		frame   *string
		loader  *string
		resType string
	)
	if ok {
		navSeq, method = state.navSeq, state.method
		url, frame, loader = optPtr(state.url), optPtr(state.frameID), optPtr(state.loaderID)
		resType = state.resourceType
	} else {
		// A branded response with no tracked pending request (e.g. in flight
		// when CDP attached) still carries its context on the params; fall back
		// to the current nav sequence like Network.loadingFailed so the event
		// stays correlateable by nav_seq.
		url, frame, loader = optPtr(p.Response.URL), optPtr(p.FrameID), optPtr(p.LoaderID)
		resType = p.Type
		if cs := m.computedFor(sessionID); cs != nil {
			navSeq = int64(cs.currentNavSeq())
		}
	}
	source := oapi.BrowserEventSource{Kind: oapi.Cdp}
	if state.hop != nil {
		source = state.hop.source
	}
	// Detaching a target removes its session while publication may still be waiting.
	m.sessionsMu.RLock()
	info := m.sessions[sessionID]
	m.sessionsMu.RUnlock()
	m.publishAfterNetworkRequest(state.hop, func() {
		m.publishProxyError(observedAt, source, info, sessionID, p.RequestID, code, p.Response.Status, navSeq, method, resType, url, frame, loader)
	})
}

func (m *Monitor) handleLoadingFinished(ctx context.Context, p cdpNetworkLoadingFinishedParams, sessionID string) {
	observedAt := time.Now()
	key := networkRequestKey{sessionID, p.RequestID}
	m.pendReqMu.Lock()
	state, ok := m.pendingRequests[key]
	if ok {
		delete(m.pendingRequests, key)
	}
	m.pendReqMu.Unlock()
	if !ok {
		return
	}
	m.sessionsMu.RLock()
	info := m.sessions[sessionID]
	m.sessionsMu.RUnlock()
	m.finishNetworkRequest(state)
	m.emitNetworkResponse(ctx, observedAt, key, state, info, false)
}

// fetchResponseBody retrieves and truncates the response body for textual resources.
func (m *Monitor) fetchResponseBody(ctx context.Context, requestID, sessionID string, state networkReqState) (string, error) {
	if !isTextualResource(state.resourceType, state.mimeType) {
		return "", nil
	}
	result, err := m.send(ctx, "Network.getResponseBody", map[string]any{
		"requestId": requestID,
	}, sessionID)
	if err != nil {
		return "", err
	}
	var resp struct {
		Body          string `json:"body"`
		Base64Encoded bool   `json:"base64Encoded"`
	}
	if err := json.Unmarshal(result, &resp); err != nil {
		return "", err
	}
	body := resp.Body
	if resp.Base64Encoded {
		decoded, err := base64.StdEncoding.DecodeString(body)
		if err != nil {
			return "", err
		}
		body = string(decoded)
	}
	return events.TruncateCaptured(body, bodyCapFor(state.mimeType)), nil
}

func (m *Monitor) handleLoadingFailed(p cdpNetworkLoadingFailedParams, sessionID string) {
	observedAt := time.Now()
	key := networkRequestKey{sessionID, p.RequestID}
	m.pendReqMu.Lock()
	state, ok := m.pendingRequests[key]
	if ok {
		delete(m.pendingRequests, key)
		m.resolveFailedHeadersLocked(state.hop)
	}
	m.pendReqMu.Unlock()

	m.sessionsMu.RLock()
	info := m.sessions[sessionID]
	m.sessionsMu.RUnlock()
	// Prefer the navSeq captured at requestWillBeSent time so request/failure
	// pairs share an epoch. For untracked requests (in flight at CDP attach),
	// fall back to the current navSeq.
	var nseq int64
	if ok {
		nseq = state.navSeq
	} else if cs := m.computedFor(sessionID); cs != nil {
		nseq = int64(cs.currentNavSeq())
	}
	failPayload := oapi.BrowserNetworkLoadingFailedEventData{
		SessionId:  sessionID,
		TargetId:   info.targetID,
		TargetType: oapi.BrowserTargetType(info.targetType),
		NavSeq:     nseq,
		RequestId:  p.RequestID,
		ErrorText:  p.ErrorText,
		Canceled:   p.Canceled,
	}
	if ok {
		failPayload.Url = ptrOf(state.url)
		failPayload.LoaderId = ptrOf(state.loaderID)
		failPayload.FrameId = ptrOf(state.frameID)
		if state.resourceType != "" {
			failPayload.ResourceType = ptrOf(state.resourceType)
		}
	}
	data, _ := json.Marshal(failPayload)
	source := oapi.BrowserEventSource{Kind: oapi.Cdp}
	if state.hop != nil {
		source = state.hop.source
	}
	m.publishAfterNetworkRequest(state.hop, func() {
		m.publishEventAt(observedAt, EventNetworkLoadingFailed, events.Network, source, "Network.loadingFailed", data, sessionID)
	})

	if ok {
		m.finishNetworkRequest(state)
	}
}

// proxyErrorHeader is the response header the metro egress host-proxy sets on
// branded error pages to signal a proxy-layer failure or refusal to automation
// clients.
const proxyErrorHeader = "x-kernel-proxy-error"

// proxyErrorCode returns the X-Kernel-Proxy-Error header value from a CDP
// response header map, if present. Callers gate on the branded statuses before
// reaching here, so the full header map decode is already off the common path.
func proxyErrorCode(resHeaders json.RawMessage) (string, bool) {
	if len(resHeaders) == 0 {
		return "", false
	}
	var hdrs map[string]any
	if err := json.Unmarshal(resHeaders, &hdrs); err != nil {
		return "", false
	}
	for k, v := range hdrs {
		if strings.EqualFold(k, proxyErrorHeader) {
			if s, ok := v.(string); ok {
				return s, true
			}
		}
	}
	return "", false
}

// proxyErrorMinInterval bounds proxy_error volume: proxy failures repeat per
// request during an outage, and a single typed signal per code is enough to
// alert on while keeping the fixed-capacity ring usable at peak.
const proxyErrorMinInterval = time.Second

// proxyErrorRateLimited reports whether a proxy_error for the given session,
// code, and resource type should be dropped. At most one event per
// session+code+resource_type per interval is emitted; the interval is a
// sampling bound, not a per-URL dedup. Callers pass the published code, so
// header values outside the enum share the single unknown slot and cannot grow
// the map with arbitrary header text.
func (m *Monitor) proxyErrorRateLimited(sessionID, code, resourceType string) bool {
	now := time.Now()
	key := sessionID + ":" + code + ":" + resourceType
	m.proxyRateMu.Lock()
	defer m.proxyRateMu.Unlock()
	last, ok := m.proxyLastEmit[key]
	if ok && now.Sub(last) < proxyErrorMinInterval {
		return true
	}
	m.proxyLastEmit[key] = now
	return false
}

// publishProxyError emits a typed proxy_error event for a branded proxy-layer
// failure observed on the browser's network path (a 502 or 403 response
// carrying the X-Kernel-Proxy-Error header). The code is the header value when
// the published enum lists it. The metro egress proxy gains codes on its own
// release cadence, so a value this image does not know is reported as unknown
// with the sanitized header value in raw_code rather than dropped.
func (m *Monitor) publishProxyError(observedAt time.Time, source oapi.BrowserEventSource, info targetInfo, sessionID, requestID, code string, status int, navSeq int64, method, resourceType string, url, frameID, loaderID *string) {
	var rawCode *string
	if code == proxyErrorUnknownCode || !oapi.BrowserProxyErrorEventDataCode(code).Valid() {
		raw := sanitizeProxyErrorRawCode(code)
		m.log.Warn("cdpmonitor: proxy_error with unknown code, emitting as unknown", "raw_code", raw)
		code = proxyErrorUnknownCode
		rawCode = &raw
	}
	if m.proxyErrorRateLimited(sessionID, code, resourceType) {
		return
	}
	data, _ := json.Marshal(oapi.BrowserProxyErrorEventData{
		SessionId:    sessionID,
		TargetId:     info.targetID,
		TargetType:   oapi.BrowserTargetType(info.targetType),
		NavSeq:       navSeq,
		RequestId:    requestID,
		Url:          url,
		FrameId:      frameID,
		LoaderId:     loaderID,
		Method:       optPtr(method),
		Status:       status,
		Code:         oapi.BrowserProxyErrorEventDataCode(code),
		RawCode:      rawCode,
		ResourceType: optPtr(resourceType),
	})
	m.publishEventAt(observedAt, EventProxyError, events.Network, source, "Network.responseReceived", data, sessionID)
}

func (m *Monitor) handleFrameNavigated(p cdpPageFrameNavigatedParams, sessionID string) {
	// Pre-fetch target info and computedState before acquiring pendReqMu to
	// avoid a pendReqMu → sessionsMu ordering cycle.
	m.sessionsMu.Lock()
	info, tracked := m.sessions[sessionID]
	cs := m.computedStates[sessionID]
	// Chromium uses an OOPIF's root frame ID as its target ID; that root can
	// still have a parentId, unlike a top-level page's root.
	if tracked && (p.Frame.ParentID == "" || p.Frame.ID == info.targetID) {
		info.url = p.Frame.URL
		m.sessions[sessionID] = info
		if info.targetID != "" && info.targetType != "worker" {
			m.targets[info.targetID] = info
		}
	}
	m.sessionsMu.Unlock()

	if info.targetType == "iframe" && p.Frame.ParentID == "" {
		p.Frame.ParentID = info.parentFrameID
	}
	data, _ := json.Marshal(oapi.BrowserPageNavigationEventData{
		SessionId:     sessionID,
		TargetId:      info.targetID,
		TargetType:    oapi.BrowserTargetType(info.targetType),
		Url:           p.Frame.URL,
		FrameId:       p.Frame.ID,
		ParentFrameId: ptrOf(p.Frame.ParentID),
		LoaderId:      p.Frame.LoaderID,
	})
	m.publishEvent(EventNavigation, events.Page, oapi.BrowserEventSource{Kind: oapi.Cdp}, "Page.frameNavigated", data, sessionID)

	// An OOPIF's local root can omit parentId. Only page targets can own
	// top-level navigation state and screenshot triggers.
	if p.Frame.ParentID == "" && info.targetType == targetTypePage {
		m.mainSessionID.Store(sessionID)

		navCtx := navContext{
			sessionID:  sessionID,
			targetID:   info.targetID,
			targetType: info.targetType,
			frameID:    p.Frame.ID,
			loaderID:   p.Frame.LoaderID,
			url:        p.Frame.URL,
		}

		m.pendReqMu.Lock()
		inflight := 0
		nextSeq := -1
		if cs != nil {
			nextSeq = cs.currentNavSeq() + 1
		}
		for key, req := range m.pendingRequests {
			if req.sessionID != sessionID {
				continue
			}
			req.countedNavSeq = -1
			if cs != nil && req.loaderID == p.Frame.LoaderID {
				req.countedNavSeq = nextSeq
				req.countedState = cs
				inflight++
			}
			m.pendingRequests[key] = req
		}
		if cs != nil {
			if err := cs.resetOnNavigation(inflight, navCtx); err != nil {
				m.log.Error("cdpmonitor: failed to build nav event payload", "err", err)
			}
		}
		m.pendReqMu.Unlock()
	}
}

func (m *Monitor) handleDOMContentLoaded(p cdpPageDomContentEventFiredParams, sessionID string) {
	cs := m.computedFor(sessionID)
	sid, tid, ttype, fid, lid, url, nseq := cs.currentNavCtxFields()
	data, _ := json.Marshal(oapi.BrowserPageDomContentLoadedEventData{
		SessionId:    sid,
		TargetId:     tid,
		TargetType:   oapi.BrowserTargetType(ttype),
		FrameId:      ptrOf(fid),
		LoaderId:     ptrOf(lid),
		Url:          ptrOf(url),
		NavSeq:       nseq,
		CdpTimestamp: float32(p.Timestamp),
	})
	m.publishEvent(EventDOMContentLoaded, events.Page, oapi.BrowserEventSource{Kind: oapi.Cdp}, "Page.domContentEventFired", data, sessionID)
	if cs != nil {
		cs.onDOMContentLoaded()
	}
}

func (m *Monitor) handleLoadEventFired(ctx context.Context, p cdpPageLoadEventFiredParams, sessionID string) {
	cs := m.computedFor(sessionID)
	sid, tid, ttype, fid, lid, url, nseq := cs.currentNavCtxFields()
	data, _ := json.Marshal(oapi.BrowserPageLoadEventData{
		SessionId:    sid,
		TargetId:     tid,
		TargetType:   oapi.BrowserTargetType(ttype),
		FrameId:      ptrOf(fid),
		LoaderId:     ptrOf(lid),
		Url:          ptrOf(url),
		NavSeq:       nseq,
		CdpTimestamp: float32(p.Timestamp),
	})
	m.publishEvent(EventPageLoad, events.Page, oapi.BrowserEventSource{Kind: oapi.Cdp}, "Page.loadEventFired", data, sessionID)
	if cs != nil {
		cs.onPageLoad()
	}
	if m.mainSessionID.Load() == sessionID {
		m.tryScreenshot(ctx, "Page.loadEventFired", sessionID)
	}
}

// handleAttachedToTarget stores the new session then enables domains and injects script.
// The outer message sessionID (root session) is unused; the child session we
// attached to is in p.SessionID.
func (m *Monitor) handleAttachedToTarget(ctx context.Context, p cdpTargetAttachedToTargetParams) {
	m.sessionsMu.Lock()
	if _, exists := m.sessions[p.SessionID]; exists {
		m.sessionsMu.Unlock()
		return
	}
	info := targetInfo{
		title:         p.TargetInfo.Title,
		openerID:      p.TargetInfo.OpenerID,
		targetID:      p.TargetInfo.TargetID,
		url:           p.TargetInfo.URL,
		targetType:    p.TargetInfo.Type,
		parentFrameID: p.TargetInfo.ParentFrameID,
	}
	m.sessions[p.SessionID] = info
	if info.targetID != "" && info.targetType != "worker" {
		m.targets[info.targetID] = info
	}
	m.sessionsMu.Unlock()
	if !m.telemetryChanging.Load() && m.telemetryMu.TryRLock() {
		m.preparePageCapture(p.SessionID, info)
		m.telemetryMu.RUnlock()
	}

	// Network setup runs independently of optional capture configuration.
	m.captureWg.Go(func() {
		if _, err := m.send(ctx, "Network.enable", nil, p.SessionID); err != nil {
			m.sessionsMu.RLock()
			_, exists := m.sessions[p.SessionID]
			m.sessionsMu.RUnlock()
			if exists && ctx.Err() == nil {
				m.log.Warn("cdpmonitor: Network.enable failed", "err", err)
				m.lifeMu.Lock()
				if m.conn != nil {
					m.conn.cancel()
				}
				m.lifeMu.Unlock()
			}
			return
		}
		m.telemetryMu.RLock()
		defer m.telemetryMu.RUnlock()
		if err := m.cleanupAttachedTarget(ctx, p.SessionID, info); err != nil {
			m.lifeMu.Lock()
			if m.conn != nil {
				m.conn.cancel()
			}
			m.lifeMu.Unlock()
			return
		}
		m.sessionsMu.Lock()
		if _, exists := m.sessions[p.SessionID]; exists {
			m.networkReady[p.SessionID] = true
		}
		m.sessionsMu.Unlock()
		m.enableOptionalCapture(m.telemetryCtx, p.SessionID, info)
	})
}

func (m *Monitor) handleDetachedFromTarget(p cdpTargetDetachedFromTargetParams) {
	if p.SessionID == "" {
		return
	}
	now := time.Now()
	m.sessionsMu.Lock()
	cs := m.computedStates[p.SessionID]
	if info, ok := m.sessions[p.SessionID]; ok && info.targetID != "" {
		for id, detached := range m.recentDetachedSessions {
			if now.Sub(detached.detachedAt) > recentCrashDedupWindow {
				delete(m.recentDetachedSessions, id)
			}
		}
		m.recentDetachedSessions[p.SessionID] = detachedSession{info: info, detachedAt: now}
	}
	delete(m.sessions, p.SessionID)
	delete(m.networkReady, p.SessionID)
	delete(m.optionalSessions, p.SessionID)
	delete(m.computedStates, p.SessionID)
	m.sessionsMu.Unlock()
	if cs != nil {
		cs.stop()
	}
	m.pendReqMu.Lock()
	for key, request := range m.pendingRequests {
		if request.sessionID == p.SessionID {
			delete(m.pendingRequests, key)
		}
	}
	for key := range m.networkExchanges {
		if key.sessionID == p.SessionID {
			delete(m.networkExchanges, key)
		}
	}
	m.pendReqMu.Unlock()
}
