package cdpmonitor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/kernel/kernel-images/server/lib/events"
	"github.com/stretchr/testify/require"
)

// TestInteractionCaptureOnAlreadyLoadedPage is a real-browser integration test
// covering interaction capture on a page that is already loaded when the monitor
// attaches (equivalent to enabling the interaction category mid-session). Input
// is driven without a re-navigation, and interaction events must still be
// captured.
//
// It exercises the real Monitor against a real headless Chromium, so it covers
// the current-document injection (Runtime.evaluate in injectScript) and the
// keystroke rate-limit exemption end to end.
//
// Opt-in: set KERNEL_CDPMONITOR_CHROME_E2E=1 with a chromium binary on PATH; it
// skips otherwise so normal unit runs never launch a browser. This is the only
// coverage that drives the injected listeners against a real browser, so run it
// (locally or in a CI job that sets the flag) before relying on the injection path.
func TestInteractionCaptureOnAlreadyLoadedPage(t *testing.T) {
	if os.Getenv("KERNEL_CDPMONITOR_CHROME_E2E") == "" {
		t.Skip("set KERNEL_CDPMONITOR_CHROME_E2E=1 to run the real-Chromium interaction test")
	}
	chrome := findChromium(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	browserWS := launchChromium(t, ctx, chrome)
	cdp := dialCDP(t, ctx, browserWS)
	defer cdp.close()

	// Load a page with an input, a button, and a custom role="textbox" password
	// control BEFORE the monitor attaches, so the document is already live when
	// interaction tracking is injected.
	const page = `data:text/html,<html><body><input id=name type=text style="width:300px;height:40px"/><div id=custom role=textbox tabindex=0 type=password style="width:300px;height:40px"></div><button id=go style="width:200px;height:80px">Go</button></body></html>`
	targetID := cdp.call(t, ctx, "", "Target.createTarget", map[string]any{"url": page}).targetID(t)
	sessionID := cdp.call(t, ctx, "", "Target.attachToTarget", map[string]any{"targetId": targetID, "flatten": true}).sessionID(t)
	cdp.call(t, ctx, sessionID, "Runtime.enable", nil)
	cdp.call(t, ctx, sessionID, "Page.enable", nil)

	// Start the real monitor pointing at the same browser endpoint.
	ec := newEventCollector()
	m := New(&staticUpstream{url: browserWS}, ec.publishFn(), 99, discardLogger, nil)
	require.NoError(t, m.Start(ctx))
	defer m.Stop()

	// Wait for interaction.js to be injected into the already-loaded document's
	// isolated world, and verify the main world exposes none of its globals.
	require.Eventually(t, func() bool {
		return cdp.interactionInjected(ctx, sessionID)
	}, 15*time.Second, 100*time.Millisecond, "interaction.js was not injected into the already-loaded document")
	require.True(t, cdp.evalBool(ctx, sessionID, `
		window.__kernelEvent === undefined &&
		window.__kernelEventInjected === undefined &&
		window.__kernelEventOwner === undefined &&
		window.__kernelEventCleanup === undefined &&
		Object.getOwnPropertyNames(window).every(k => !k.startsWith('__kernel'))
	`), "main world must not expose interaction telemetry globals")

	// Keystrokes in a custom role="textbox" with type="password" attribute must
	// still be suppressed from the isolated world.
	cdp.call(t, ctx, sessionID, "Runtime.evaluate", map[string]any{"expression": "document.getElementById('custom').focus()"})
	cdp.call(t, ctx, sessionID, "Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "text": "s", "key": "s"})
	cdp.call(t, ctx, sessionID, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "s"})
	time.Sleep(3 * bindingKeyMinInterval)

	// Focus the input and drive a click plus rapid typing WITHOUT navigating.
	rect := cdp.evalRect(t, ctx, sessionID, "#go")
	cdp.call(t, ctx, sessionID, "Runtime.evaluate", map[string]any{"expression": "document.getElementById('name').focus()"})

	cdp.call(t, ctx, sessionID, "Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": rect.cx(), "y": rect.cy(), "button": "left", "clickCount": 1})
	cdp.call(t, ctx, sessionID, "Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": rect.cx(), "y": rect.cy(), "button": "left", "clickCount": 1})

	const typed = "hello"
	for _, r := range typed {
		s := string(r)
		cdp.call(t, ctx, sessionID, "Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "text": s, "key": s})
		cdp.call(t, ctx, sessionID, "Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": s})
		// Space keystrokes above the interaction_key rate cap so none are dropped.
		time.Sleep(3 * bindingKeyMinInterval)
	}

	// The click must be captured (proves listeners are attached to the current doc).
	ec.waitFor(t, EventInteractionClick, 5*time.Second)

	// Every non-sensitive keystroke must be captured and the custom password
	// control's keystroke must be suppressed.
	require.Eventually(t, func() bool {
		ec.mu.Lock()
		defer ec.mu.Unlock()
		count := 0
		for _, ev := range ec.events {
			if ev.Type == EventInteractionKey {
				count++
			}
		}
		return count >= len(typed)
	}, 5*time.Second, 50*time.Millisecond, "expected all keystrokes to be captured")
	ec.mu.Lock()
	for _, ev := range ec.events {
		if ev.Type == EventInteractionKey {
			require.NotContains(t, string(ev.Data), `"selector":"#custom"`, "custom role=textbox password keystroke must be suppressed")
		}
	}
	ec.mu.Unlock()
}

func findChromium(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "chrome"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	t.Skip("no chromium binary found on PATH")
	return ""
}

func launchChromium(t *testing.T, ctx context.Context, chrome string, extraArgs ...string) string {
	t.Helper()
	dir := t.TempDir()
	args := []string{
		"--headless=new", "--no-sandbox", "--disable-gpu",
		"--remote-debugging-port=0", "--user-data-dir=" + dir,
	}
	args = append(args, extraArgs...)
	args = append(args, "about:blank")
	cmd := exec.CommandContext(ctx, chrome, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stderr, stderrWriter, err := os.Pipe()
	require.NoError(t, err)
	defer stderrWriter.Close()
	t.Cleanup(func() { _ = stderr.Close() })
	cmd.Stderr = stderrWriter
	require.NoError(t, cmd.Start())
	_ = stderrWriter.Close()
	t.Cleanup(func() {
		// Stop renderer/worker children before TempDir cleanup, not just Chrome's parent.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})

	// Cold Chrome startup on CI can exceed 20 seconds; capture assertions keep
	// their own deadlines after the browser is ready.
	deadline := time.Now().Add(time.Minute)
	if parentDeadline, ok := ctx.Deadline(); ok && parentDeadline.Before(deadline) {
		deadline = parentDeadline
	}
	url, err := readDevToolsURL(stderr, deadline)
	require.NoError(t, err)
	go func() { _, _ = io.Copy(io.Discard, stderr) }()
	return url
}

func readDevToolsURL(stderr *os.File, deadline time.Time) (string, error) {
	if err := stderr.SetReadDeadline(deadline); err != nil {
		return "", err
	}
	defer stderr.SetReadDeadline(time.Time{})
	buf := make([]byte, 4096)
	var out []byte
	for {
		n, readErr := stderr.Read(buf)
		out = append(out, buf[:n]...)
		if url := extractDevToolsURL(out); url != "" {
			return url, nil
		}
		if readErr != nil {
			return "", fmt.Errorf("chromium did not report a DevTools URL: %w; stderr:\n%s", readErr, out)
		}
		if len(out) > 64*1024 {
			out = out[len(out)-64*1024:]
		}
	}
}

func extractDevToolsURL(b []byte) string {
	i := strings.Index(string(b), "ws://")
	if i < 0 {
		return ""
	}
	rest := string(b)[i:]
	if end := strings.IndexAny(rest, "\r\n "); end >= 0 {
		return rest[:end]
	}
	return ""
}

// staticUpstream is an UpstreamProvider that always returns the same URL.
type staticUpstream struct{ url string }

func (u *staticUpstream) Current() string { return u.url }
func (u *staticUpstream) Subscribe() (<-chan string, func()) {
	ch := make(chan string)
	return ch, func() {}
}

// cdpConn is a minimal CDP client used only by this test to create targets and
// drive input. It is independent of the Monitor's own connection.
type cdpConn struct {
	conn    *websocket.Conn
	nextID  atomic.Int64
	mu      sync.Mutex
	replies sync.Map // id -> chan json.RawMessage
}

func dialCDP(t *testing.T, ctx context.Context, url string) *cdpConn {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, url, nil)
	require.NoError(t, err)
	conn.SetReadLimit(8 * 1024 * 1024)
	c := &cdpConn{conn: conn}
	go func() {
		for {
			_, b, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var msg struct {
				ID *int64 `json:"id"`
			}
			if json.Unmarshal(b, &msg) == nil && msg.ID != nil {
				if ch, ok := c.replies.Load(*msg.ID); ok {
					// Non-blocking: the waiter may have already timed out and
					// deleted its entry.
					select {
					case ch.(chan json.RawMessage) <- b:
					default:
					}
				}
			}
		}
	}()
	return c
}

func (c *cdpConn) close() { _ = c.conn.Close(websocket.StatusNormalClosure, "") }

type cdpResult struct {
	raw json.RawMessage
}

// roundtrip sends a command and waits for its reply. Shared by call (which fails
// the test on error) and evalBool (which tolerates errors while polling).
func (c *cdpConn) roundtrip(ctx context.Context, sessionID, method string, params map[string]any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan json.RawMessage, 1)
	c.replies.Store(id, ch)
	defer c.replies.Delete(id)

	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if sessionID != "" {
		msg["sessionId"] = sessionID
	}
	c.mu.Lock()
	err := wsjson.Write(ctx, c.conn, msg)
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case raw := <-ch:
		return raw, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *cdpConn) call(t *testing.T, ctx context.Context, sessionID, method string, params map[string]any) cdpResult {
	t.Helper()
	raw, err := c.roundtrip(ctx, sessionID, method, params)
	require.NoError(t, err, "cdp call %s", method)
	return cdpResult{raw: raw}
}

func (r cdpResult) targetID(t *testing.T) string {
	var resp struct {
		Result struct {
			TargetID string `json:"targetId"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(r.raw, &resp))
	require.NotEmpty(t, resp.Result.TargetID)
	return resp.Result.TargetID
}

func (r cdpResult) sessionID(t *testing.T) string {
	var resp struct {
		Result struct {
			SessionID string `json:"sessionId"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(r.raw, &resp))
	require.NotEmpty(t, resp.Result.SessionID)
	return resp.Result.SessionID
}

// interactionInjected reports whether interaction.js is active in the top
// frame's isolated world for sessionID.
func (c *cdpConn) interactionInjected(ctx context.Context, sessionID string) bool {
	return c.interactionInjectedInFrame(ctx, sessionID, "")
}

// interactionInjectedInChildFrame reports whether interaction.js is active in
// the child frame whose URL contains urlSubstr.
func (c *cdpConn) interactionInjectedInChildFrame(ctx context.Context, sessionID, urlSubstr string) bool {
	frameID := c.findFrameID(ctx, sessionID, urlSubstr)
	if frameID == "" {
		return false
	}
	return c.interactionInjectedInFrame(ctx, sessionID, frameID)
}

func (c *cdpConn) findFrameID(ctx context.Context, sessionID, urlSubstr string) string {
	raw, err := c.roundtrip(ctx, sessionID, "Page.getFrameTree", nil)
	if err != nil {
		return ""
	}
	type frameTree struct {
		Frame struct {
			ID  string `json:"id"`
			URL string `json:"url"`
		} `json:"frame"`
		ChildFrames []frameTree `json:"childFrames"`
	}
	var resp struct {
		Result struct {
			FrameTree frameTree `json:"frameTree"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return ""
	}
	if urlSubstr == "" {
		return resp.Result.FrameTree.Frame.ID
	}
	var walk func(ft frameTree) string
	walk = func(ft frameTree) string {
		for _, child := range ft.ChildFrames {
			if strings.Contains(child.Frame.URL, urlSubstr) {
				return child.Frame.ID
			}
			if id := walk(child); id != "" {
				return id
			}
		}
		return ""
	}
	return walk(resp.Result.FrameTree)
}

// requireInteractionInjected asserts whether interaction.js is active in
// frameURL's isolated world (empty frameURL targets the session's root frame),
// failing the test on any CDP or evaluation error rather than returning false.
func (c *cdpConn) requireInteractionInjected(t *testing.T, ctx context.Context, sessionID, frameURL string, want bool) {
	t.Helper()
	frameID := c.findFrameID(ctx, sessionID, frameURL)
	require.NotEmpty(t, frameID, "missing frame id for %q", frameURL)
	worldRaw := c.call(t, ctx, sessionID, "Page.createIsolatedWorld", map[string]any{
		"frameId":   frameID,
		"worldName": interactionWorldName,
	})
	var world struct {
		Error  json.RawMessage `json:"error"`
		Result struct {
			ExecutionContextID int `json:"executionContextId"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(worldRaw.raw, &world))
	require.Empty(t, world.Error)
	require.NotZero(t, world.Result.ExecutionContextID)
	raw := c.call(t, ctx, sessionID, "Runtime.evaluate", map[string]any{
		"expression":    `typeof window.__kernelEventCleanup === 'function'`,
		"contextId":     world.Result.ExecutionContextID,
		"returnByValue": true,
	})
	var resp struct {
		Error  json.RawMessage `json:"error"`
		Result struct {
			ExceptionDetails json.RawMessage `json:"exceptionDetails"`
			Result           struct {
				Value bool `json:"value"`
			} `json:"result"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(raw.raw, &resp))
	require.Empty(t, resp.Error)
	require.Empty(t, resp.Result.ExceptionDetails)
	require.Equal(t, want, resp.Result.Result.Value)
}

func (c *cdpConn) interactionInjectedInFrame(ctx context.Context, sessionID, frameID string) bool {
	if frameID == "" {
		frameID = c.findFrameID(ctx, sessionID, "")
		if frameID == "" {
			return false
		}
	}
	worldRaw, err := c.roundtrip(ctx, sessionID, "Page.createIsolatedWorld", map[string]any{
		"frameId":   frameID,
		"worldName": interactionWorldName,
	})
	if err != nil {
		return false
	}
	var world struct {
		Result struct {
			ExecutionContextID int `json:"executionContextId"`
		} `json:"result"`
	}
	if err := json.Unmarshal(worldRaw, &world); err != nil || world.Result.ExecutionContextID == 0 {
		return false
	}
	raw, err := c.roundtrip(ctx, sessionID, "Runtime.evaluate", map[string]any{
		"expression":    `typeof window.__kernelEventCleanup === 'function'`,
		"contextId":     world.Result.ExecutionContextID,
		"returnByValue": true,
	})
	if err != nil {
		return false
	}
	var resp struct {
		Result struct {
			Result struct {
				Value bool `json:"value"`
			} `json:"result"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return false
	}
	return resp.Result.Result.Value
}

// evalBool is a readiness poll: any transport or parse error reads as "not ready
// yet" so the caller retries, rather than failing the test on a transient miss.
func (c *cdpConn) evalBool(ctx context.Context, sessionID, expr string) bool {
	raw, err := c.roundtrip(ctx, sessionID, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true})
	if err != nil {
		return false
	}
	var resp struct {
		Result struct {
			Result struct {
				Value bool `json:"value"`
			} `json:"result"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return false
	}
	return resp.Result.Result.Value
}

type domRect struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"width"`
	H float64 `json:"height"`
}

func (r domRect) cx() float64 { return r.X + r.W/2 }
func (r domRect) cy() float64 { return r.Y + r.H/2 }

func (c *cdpConn) evalRect(t *testing.T, ctx context.Context, sessionID, selector string) domRect {
	t.Helper()
	expr := fmt.Sprintf("(function(){var r=document.querySelector(%q).getBoundingClientRect();return JSON.stringify({x:r.x,y:r.y,width:r.width,height:r.height});})()", selector)
	res := c.call(t, ctx, sessionID, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true})
	var resp struct {
		Result struct {
			Result struct {
				Value string `json:"value"`
			} `json:"result"`
		} `json:"result"`
	}
	require.NoError(t, json.Unmarshal(res.raw, &resp))
	var rect domRect
	require.NoError(t, json.Unmarshal([]byte(resp.Result.Result.Value), &rect))
	return rect
}

// TestProxyErrorE2E drives a real browser to a stub origin that serves a branded
// 502, or a 403 for network_policy_denied, with the X-Kernel-Proxy-Error header
// and asserts the CDP collector emits a proxy_error telemetry event. It
// exercises the image-side detection (Network.responseReceived header
// classification) end to end through a real browser, without needing the metro
// host-proxy. The stub echoes the code query parameter as the header value so
// each case drives a different code.
func TestProxyErrorE2E(t *testing.T) {
	if os.Getenv("KERNEL_CDPMONITOR_CHROME_E2E") == "" {
		t.Skip("set KERNEL_CDPMONITOR_CHROME_E2E=1 to run the real-Chromium proxy error test")
	}
	chrome := findChromium(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// The stub brands only requests that name a code, so the browser's own
	// favicon fetch cannot produce a second proxy_error.
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := r.URL.Query().Get("code")
		if code == "" {
			http.NotFound(w, r)
			return
		}
		status := http.StatusBadGateway
		if code == "network_policy_denied" {
			status = http.StatusForbidden
		}
		w.Header().Set("X-Kernel-Proxy-Error", code)
		w.WriteHeader(status)
		fmt.Fprintln(w, "<html><body>proxy error</body></html>")
	}))
	defer stub.Close()

	browserWS := launchChromium(t, ctx, chrome)
	cdp := dialCDP(t, ctx, browserWS)
	defer cdp.close()

	ec := newEventCollector()
	m := New(&staticUpstream{url: browserWS}, ec.publishFn(), 99, discardLogger, nil)
	require.NoError(t, m.Start(ctx))
	defer m.Stop()

	cases := []struct {
		name, header, code string
		rawCode            any
		status             int
	}{
		{"published code", "provider_blacklisted", "provider_blacklisted", nil, http.StatusBadGateway},
		{"code published after the first release", "restricted_route_unavailable", "restricted_route_unavailable", nil, http.StatusBadGateway},
		{"code this image does not know", "Some-Future Code", "unknown", "some_future_code", http.StatusBadGateway},
		{"network policy denial", "network_policy_denied", "network_policy_denied", nil, http.StatusForbidden},
		{"route proxy unavailable", "destination_route_unavailable", "destination_route_unavailable", nil, http.StatusBadGateway},
		{"incomplete origin response", "origin_response_incomplete", "origin_response_incomplete", nil, http.StatusBadGateway},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp := ec.checkpoint()
			// A fresh page target the monitor auto-attaches to and enables Network on.
			targetID := cdp.call(t, ctx, "", "Target.createTarget", map[string]any{"url": "about:blank"}).targetID(t)
			ec.waitForNew(t, EventTabOpened, cp, 5*time.Second)

			// Drive navigation from a separate flat session on the same target.
			sessionID := cdp.call(t, ctx, "", "Target.attachToTarget", map[string]any{"targetId": targetID, "flatten": true}).sessionID(t)
			cdp.call(t, ctx, sessionID, "Page.enable", nil)
			cdp.call(t, ctx, sessionID, "Page.navigate", map[string]any{"url": stub.URL + "/?code=" + url.QueryEscape(tc.header)})

			ev := ec.waitForNew(t, EventProxyError, cp, 10*time.Second)
			require.Equal(t, events.Network, ev.Category)
			require.Equal(t, "Network.responseReceived", *ev.Source.Event)
			var data map[string]any
			require.NoError(t, json.Unmarshal(ev.Data, &data))
			require.Equal(t, tc.code, data["code"])
			require.Equal(t, tc.rawCode, data["raw_code"])
			if tc.rawCode == nil {
				require.NotContains(t, data, "raw_code")
			}
			require.Equal(t, float64(tc.status), data["status"])
		})
	}
}

func TestPageCrashedReasonE2E(t *testing.T) {
	if os.Getenv("KERNEL_CDPMONITOR_CHROME_E2E") == "" {
		t.Skip("set KERNEL_CDPMONITOR_CHROME_E2E=1 to run the real-Chromium page crash test")
	}
	chrome := findChromium(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintln(w, "<html><body>crash target</body></html>")
	}))
	defer stub.Close()

	browserWS := launchChromium(t, ctx, chrome)
	cdp := dialCDP(t, ctx, browserWS)
	defer cdp.close()

	ec := newEventCollector()
	m := New(&staticUpstream{url: browserWS}, ec.publishFn(), 99, discardLogger, nil)
	require.NoError(t, m.Start(ctx))
	defer m.Stop()
	require.Eventually(t, func() bool { return m.NetworkSnapshot().Up }, 10*time.Second, 20*time.Millisecond)

	cases := []struct {
		name       string
		trigger    func(t *testing.T, sessionID string)
		wantStatus string
		wantCode   int
	}{
		{
			name: "sigterm",
			trigger: func(t *testing.T, sessionID string) {
				raw, err := cdp.roundtrip(ctx, sessionID, "Page.navigate", map[string]any{"url": "chrome://kill"})
				if err != nil {
					t.Logf("Page.navigate(chrome://kill) error: %v", err)
				} else if len(raw) > 0 {
					t.Logf("Page.navigate(chrome://kill) response: %s", raw)
				}
			},
			wantStatus: "killed",
			wantCode:   int(syscall.SIGTERM),
		},
		{
			name: "sigkill",
			trigger: func(t *testing.T, _ string) {
				// SIGKILL bypasses Crashpad (which can hang in headless CI containers on
				// chrome://crash) and exercises the same signal the Linux OOM killer sends.
				raw := cdp.call(t, ctx, "", "SystemInfo.getProcessInfo", nil).raw
				var resp struct {
					Result struct {
						ProcessInfo []struct {
							Type string `json:"type"`
							ID   int    `json:"id"`
						} `json:"processInfo"`
					} `json:"result"`
				}
				require.NoError(t, json.Unmarshal(raw, &resp))
				killed := 0
				for _, p := range resp.Result.ProcessInfo {
					if p.Type == "renderer" && p.ID > 0 {
						if err := syscall.Kill(p.ID, syscall.SIGKILL); err == nil {
							killed++
						}
					}
				}
				require.Positive(t, killed, "expected at least one renderer process to kill")
			},
			wantStatus: "killed",
			wantCode:   int(syscall.SIGKILL),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			targetID := cdp.call(t, ctx, "", "Target.createTarget", map[string]any{"url": stub.URL}).targetID(t)
			sessionID := cdp.call(t, ctx, "", "Target.attachToTarget", map[string]any{"targetId": targetID, "flatten": true}).sessionID(t)
			require.Eventually(t, func() bool {
				return m.NetworkSnapshot().Up && cdp.evalBool(ctx, sessionID, fmt.Sprintf(`location.href === %q && document.readyState === 'complete'`, stub.URL+"/")) && cdp.interactionInjected(ctx, sessionID)
			}, 15*time.Second, 50*time.Millisecond)

			crashCP := ec.checkpoint()
			tc.trigger(t, sessionID)

			var ev events.Event
			require.Eventually(t, func() bool {
				ec.mu.Lock()
				defer ec.mu.Unlock()
				for i := crashCP; i < len(ec.events); i++ {
					cand := ec.events[i]
					if cand.Type == EventPageCrashed && cand.Source.Metadata != nil && (*cand.Source.Metadata)[MetadataKeyTargetID] == targetID {
						ev = cand
						return true
					}
				}
				return false
			}, 10*time.Second, 20*time.Millisecond, "timeout waiting for page_crashed on target %s", targetID)

			require.Equal(t, events.Page, ev.Category)
			require.Equal(t, "Target.targetCrashed", *ev.Source.Event)
			require.NotNil(t, ev.Source.Metadata)
			require.Equal(t, targetID, (*ev.Source.Metadata)[MetadataKeyTargetID])
			require.Equal(t, "page", (*ev.Source.Metadata)[MetadataKeyTargetType])
			require.NotEmpty(t, (*ev.Source.Metadata)[MetadataKeyCDPSessionID])

			var data map[string]any
			require.NoError(t, json.Unmarshal(ev.Data, &data))
			require.Equal(t, targetID, data["target_id"])
			require.Equal(t, "page", data["target_type"])
			require.Equal(t, stub.URL+"/", data["url"])
			require.Equal(t, tc.wantStatus, data["status"])
			require.Equal(t, float64(tc.wantCode), data["error_code"])

			time.Sleep(crashReasonWait + 50*time.Millisecond)
			ec.mu.Lock()
			count := 0
			for i := crashCP; i < len(ec.events); i++ {
				cand := ec.events[i]
				if cand.Type == EventPageCrashed && cand.Source.Metadata != nil && (*cand.Source.Metadata)[MetadataKeyTargetID] == targetID {
					count++
				}
			}
			ec.mu.Unlock()
			require.Equal(t, 1, count, "expected exactly one page_crashed event for target %s", targetID)
		})
	}
}
