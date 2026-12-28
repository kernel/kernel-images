package devtoolsproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/kernel/kernel-images/server/lib/events"
	oapi "github.com/kernel/kernel-images/server/lib/oapi"
	"github.com/kernel/kernel-images/server/lib/scaletozero"
	"github.com/kernel/kernel-images/server/lib/wsdrain"
	"github.com/kernel/kernel-images/server/lib/wsproxy"
)

func (u *UpstreamManager) setCurrent(url string) {
	u.publish(u.Current(), url)
}

func silentLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// testLogWriter wraps testing.T for slog output and can be stopped to avoid
// panics when the test goroutine logs after the test has completed.
type testLogWriter struct {
	t       *testing.T
	stopped atomic.Bool
}

func (tw *testLogWriter) Write(p []byte) (n int, err error) {
	if tw.stopped.Load() {
		// Test is done, discard logs to avoid panic
		return len(p), nil
	}
	tw.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

func (tw *testLogWriter) Stop() {
	tw.stopped.Store(true)
}

func newTestLogWriter(t *testing.T) *testLogWriter {
	return &testLogWriter{t: t}
}

func findBrowserBinary() (string, error) {
	candidates := []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable"}
	for _, name := range candidates {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("no chromium/chrome binary found")
}

func getFreePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func waitForCondition(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return cond()
}

func TestWaitForInitialTimeoutWhenLogMissing(t *testing.T) {
	mgr := NewUpstreamManager("/tmp/not-a-real-file-hopefully", silentLogger())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)
	if _, err := mgr.WaitForInitial(300 * time.Millisecond); err == nil {
		t.Fatalf("expected timeout error, got nil")
	}
}

const getVersionCommand = `{"id":1,"method":"Browser.getVersion"}`

func TestWebSocketProxyHandler_ProxiesEcho(t *testing.T) {
	// Start an echo websocket server as upstream
	echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			OriginPatterns: []string{"*"},
		})
		if err != nil {
			t.Fatalf("accept failed: %v", err)
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "")

		ctx := r.Context()
		for {
			mt, msg, err := c.Read(ctx)
			if err != nil {
				return
			}
			// echo back with path+query prefixed to verify preservation
			payload := []byte(r.URL.Path + "?" + r.URL.RawQuery + "|" + string(msg))
			if err := c.Write(ctx, mt, payload); err != nil {
				return
			}
		}
	}))
	defer echoSrv.Close()

	// Build ws URL for upstream
	u, _ := url.Parse(echoSrv.URL)
	u.Scheme = "ws"
	u.Path = "/echo"
	u.RawQuery = "k=v"

	logger := silentLogger()
	mgr := NewUpstreamManager("/dev/null", logger)
	// seed current upstream to echo server including path/query (bypass tailing)
	mgr.setCurrent((&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawQuery: u.RawQuery}).String())

	proxy := WebSocketProxyHandler(mgr, logger, false, scaletozero.NewNoopController(), nil, nil, nil, nil, nil)
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()

	// Connect to proxy with the same path/query and verify echo
	pu, _ := url.Parse(proxySrv.URL)
	pu.Scheme = "ws"
	// Provide a different client path/query; proxy should ignore these
	pu.Path = "/client"
	pu.RawQuery = "x=y"

	ctx := context.Background()
	conn, _, err := websocket.Dial(ctx, pu.String(), nil)
	if err != nil {
		t.Fatalf("dial proxy failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	msg := getVersionCommand
	if err := conn.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	_, resp, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	expectedPrefix := u.Path + "?" + u.RawQuery + "|"
	if !strings.HasPrefix(string(resp), expectedPrefix) || !strings.HasSuffix(string(resp), msg) {
		t.Fatalf("unexpected echo: %q", string(resp))
	}
}

func TestWebSocketProxyHandler_RegistryClosesClientWithGoingAway(t *testing.T) {
	echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "")
		ctx := r.Context()
		for {
			mt, msg, err := c.Read(ctx)
			if err != nil {
				return
			}
			if err := c.Write(ctx, mt, msg); err != nil {
				return
			}
		}
	}))
	defer echoSrv.Close()

	u, _ := url.Parse(echoSrv.URL)
	logger := silentLogger()
	mgr := NewUpstreamManager("/dev/null", logger)
	mgr.setCurrent((&url.URL{Scheme: "ws", Host: u.Host, Path: "/echo"}).String())

	reg := wsdrain.New()
	proxySrv := httptest.NewServer(WebSocketProxyHandler(mgr, logger, false, scaletozero.NewNoopController(), nil, nil, nil, nil, reg))
	defer proxySrv.Close()

	pu, _ := url.Parse(proxySrv.URL)
	pu.Scheme = "ws"
	ctx := context.Background()
	conn, _, err := websocket.Dial(ctx, pu.String(), nil)
	if err != nil {
		t.Fatalf("dial proxy failed: %v", err)
	}
	defer conn.Close(websocket.StatusInternalError, "")

	// Round-trip so the proxy session is fully established and registered.
	if err := conn.Write(ctx, websocket.MessageText, []byte(getVersionCommand)); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatalf("read failed: %v", err)
	}

	if n := reg.CloseAll(websocket.StatusGoingAway, "shutting down"); n != 1 {
		t.Fatalf("CloseAll closed %d conns, want 1", n)
	}

	// The client should observe a 1001 Going Away, not the 1000 the proxy's
	// own cleanup would otherwise send.
	_, _, err = conn.Read(ctx)
	if got := websocket.CloseStatus(err); got != websocket.StatusGoingAway {
		t.Fatalf("client close status = %v (err %v), want StatusGoingAway", got, err)
	}
}

func TestDialUpstreamWithRetry_RechecksCurrentAfterMissedUpdate(t *testing.T) {
	// Start a working websocket upstream.
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			OriginPatterns: []string{"*"},
		})
		if err != nil {
			t.Fatalf("accept failed: %v", err)
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "")

		mt, msg, err := c.Read(r.Context())
		if err != nil {
			return
		}
		if err := c.Write(r.Context(), mt, msg); err != nil {
			t.Fatalf("write failed: %v", err)
		}
	}))
	defer upstreamSrv.Close()

	freshURL, err := url.Parse(upstreamSrv.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	freshURL.Scheme = "ws"
	freshURL.Path = "/devtools/browser/fresh"

	stalePort, err := getFreePort()
	if err != nil {
		t.Fatalf("get stale port: %v", err)
	}
	staleURL := fmt.Sprintf("ws://127.0.0.1:%d/devtools/browser/stale", stalePort)

	logger := silentLogger()
	mgr := NewUpstreamManager("/dev/null", logger)
	urlCh, cancel := mgr.Subscribe()
	defer cancel()

	// Simulate the race window by advancing Current without broadcasting to the
	// subscriber channel. The retry path must re-check Current after the stale
	// dial fails instead of waiting forever for a missed notification.
	mgr.currentURL.Store(freshURL.String())

	ctx, ctxCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ctxCancel()

	conn, connectedURL, err := dialUpstreamWithRetry(ctx, mgr, urlCh, staleURL, nil, logger)
	if err != nil {
		t.Fatalf("dialUpstreamWithRetry failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	if connectedURL != freshURL.String() {
		t.Fatalf("expected to connect to %q, got %q", freshURL.String(), connectedURL)
	}

	if err := conn.Write(ctx, websocket.MessageText, []byte("ping")); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	_, msg, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if string(msg) != "ping" {
		t.Fatalf("expected echo %q, got %q", "ping", string(msg))
	}
}

// browserDetectTimeout bounds how long the test waits for the UpstreamManager
// to scrape the "DevTools listening on ws://..." line from a freshly launched
// browser. Chromium's cold-start time has a long tail on shared CI runners:
// across recent CI runs this same launch printed the line in ~6s on a warm
// runner but took 15-17s on a slow/contended one, and occasionally exceeded the
// previous 20s budget (failing at exactly ~20.15s — the timeout, not a missing
// line). 60s gives ample headroom for the slow tail while still failing fast if
// the browser truly never comes up.
const browserDetectTimeout = 60 * time.Second

func TestUpstreamManagerDetectsChromiumAndRestart(t *testing.T) {
	browser, err := findBrowserBinary()
	if err != nil {
		t.Skip("chromium/chrome not installed in environment")
	}

	logDir := t.TempDir()
	logPath := filepath.Join(logDir, "chromium.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatalf("open log file: %v", err)
	}
	defer logFile.Close()

	logWriter := newTestLogWriter(t)
	logger := slog.New(slog.NewTextHandler(logWriter, &slog.HandlerOptions{Level: slog.LevelDebug}))
	mgr := NewUpstreamManager(logPath, logger)
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		// Stop the log writer to prevent panics from background goroutine
		// logging after test completion
		logWriter.Stop()
		// Give the tail goroutine time to exit after context cancellation
		time.Sleep(100 * time.Millisecond)
	}()
	mgr.Start(ctx)

	startChromium := func(port int) (*exec.Cmd, error) {
		userDir := t.TempDir()
		chromiumArgs := []string{
			"--headless=new",
			"--remote-debugging-address=127.0.0.1",
			fmt.Sprintf("--remote-debugging-port=%d", port),
			"--no-first-run",
			"--no-default-browser-check",
			"--disable-gpu",
			"--disable-software-rasterizer",
			"--disable-dev-shm-usage",
			"--no-sandbox",
			"--disable-setuid-sandbox",
			fmt.Sprintf("--user-data-dir=%s", userDir),
			"about:blank",
		}

		// Use stdbuf to force line-buffering on stderr so the "DevTools listening"
		// line is flushed immediately. Without this, output to a file may be fully
		// buffered and the line might not appear until the buffer fills or the
		// process exits, causing the test to flake in CI.
		var cmd *exec.Cmd
		if stdbufPath, err := exec.LookPath("stdbuf"); err == nil {
			// stdbuf -oL -eL: line-buffer stdout (-oL) and stderr (-eL)
			args := append([]string{"-oL", "-eL", browser}, chromiumArgs...)
			t.Logf("starting chromium via stdbuf: %s %v", stdbufPath, args)
			cmd = exec.Command(stdbufPath, args...)
		} else {
			t.Logf("stdbuf not found, starting chromium directly: %s %v", browser, chromiumArgs)
			cmd = exec.Command(browser, chromiumArgs...)
		}

		cmd.Stdout = logFile
		cmd.Stderr = logFile
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		t.Logf("chromium started with PID %d", cmd.Process.Pid)
		return cmd, nil
	}

	port1, err := getFreePort()
	if err != nil {
		t.Fatalf("get free port: %v", err)
	}
	cmd1, err := startChromium(port1)
	if err != nil {
		t.Fatalf("start chromium 1: %v", err)
	}
	defer func() {
		_ = cmd1.Process.Kill()
		_, _ = cmd1.Process.Wait()
	}()

	// Wait for initial upstream containing port1
	ok := waitForCondition(browserDetectTimeout, func() bool {
		u := mgr.Current()
		return strings.Contains(u, fmt.Sprintf(":%d/", port1))
	})
	if !ok {
		// Read and log the contents of the log file for debugging
		logContents, readErr := os.ReadFile(logPath)
		if readErr != nil {
			t.Logf("failed to read log file: %v", readErr)
		} else {
			t.Logf("chromium log file contents (%d bytes):\n%s", len(logContents), string(logContents))
		}
		t.Fatalf("did not detect initial upstream for port %d; got: %q", port1, mgr.Current())
	}

	// Restart on a new port
	port2, err := getFreePort()
	if err != nil {
		t.Fatalf("get free port 2: %v", err)
	}
	t.Logf("killing first chromium instance to restart on port %d", port2)
	_ = cmd1.Process.Kill()
	_, _ = cmd1.Process.Wait()

	cmd2, err := startChromium(port2)
	if err != nil {
		t.Fatalf("start chromium 2: %v", err)
	}
	defer func() {
		_ = cmd2.Process.Kill()
		_, _ = cmd2.Process.Wait()
	}()

	// Expect manager to update to new port
	ok = waitForCondition(browserDetectTimeout, func() bool {
		u := mgr.Current()
		return strings.Contains(u, fmt.Sprintf(":%d/", port2))
	})
	if !ok {
		// Read and log the contents of the log file for debugging
		logContents, readErr := os.ReadFile(logPath)
		if readErr != nil {
			t.Logf("failed to read log file: %v", readErr)
		} else {
			t.Logf("chromium log file contents after restart (%d bytes):\n%s", len(logContents), string(logContents))
		}
		t.Fatalf("did not update upstream to port %d; got: %q", port2, mgr.Current())
	}
}

func TestUpstreamManagerSubscriberGetsLatest(t *testing.T) {
	logger := silentLogger()
	mgr := NewUpstreamManager("/dev/null", logger)

	updates, cancel := mgr.Subscribe()
	defer cancel()

	// Fill buffer with an older value, then immediately update to a newer value.
	// The subscriber buffer size is 1, so the second send should replace the
	// buffered value instead of being dropped.
	mgr.setCurrent("ws://old")
	mgr.setCurrent("ws://new")

	select {
	case v := <-updates:
		if v != "ws://new" {
			t.Fatalf("expected latest update 'ws://new', got %q", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for update")
	}

	// Subsequent updates should still be delivered normally.
	mgr.setCurrent("ws://newer")
	select {
	case v := <-updates:
		if v != "ws://newer" {
			t.Fatalf("expected next update 'ws://newer', got %q", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for next update")
	}
}

// recordingPublisher captures published events for assertion.
type recordingPublisher struct {
	mu     sync.Mutex
	events []events.Event
}

func (rp *recordingPublisher) publish(ev events.Event) (events.Envelope, bool) {
	rp.mu.Lock()
	defer rp.mu.Unlock()
	rp.events = append(rp.events, ev)
	return events.Envelope{Event: ev}, true
}

func (rp *recordingPublisher) snapshot() []events.Event {
	rp.mu.Lock()
	defer rp.mu.Unlock()
	out := make([]events.Event, len(rp.events))
	copy(out, rp.events)
	return out
}

func TestWebSocketProxyHandler_EmitsConnectAndDisconnect(t *testing.T) {
	echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			t.Errorf("accept failed: %v", err)
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "")
		for {
			mt, msg, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if err := c.Write(r.Context(), mt, msg); err != nil {
				return
			}
		}
	}))
	defer echoSrv.Close()

	u, _ := url.Parse(echoSrv.URL)
	u.Scheme = "ws"
	u.Path = "/devtools/browser/x"

	logger := silentLogger()
	mgr := NewUpstreamManager("/dev/null", logger)
	mgr.setCurrent(u.String())

	rp := &recordingPublisher{}
	proxySrv := httptest.NewServer(WebSocketProxyHandler(mgr, logger, false, scaletozero.NewNoopController(), rp.publish, controlOn, nil, nil, nil))
	defer proxySrv.Close()

	pu, _ := url.Parse(proxySrv.URL)
	pu.Scheme = "ws"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, pu.String(), nil)
	if err != nil {
		t.Fatalf("dial proxy failed: %v", err)
	}

	// 3 round trips => 6 messages relayed by the proxy.
	for i := 0; i < 3; i++ {
		if err := conn.Write(ctx, websocket.MessageText, []byte(getVersionCommand)); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		if _, _, err := conn.Read(ctx); err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
	}

	_ = conn.Close(websocket.StatusNormalClosure, "bye")

	if !waitForCondition(2*time.Second, func() bool { return len(rp.snapshot()) >= 2 }) {
		t.Fatalf("expected 2 events, got %d", len(rp.snapshot()))
	}

	captured := rp.snapshot()
	if got := captured[0].Type; got != "cdp_connect" {
		t.Fatalf("first event type = %q, want cdp_connect", got)
	}
	if got := captured[0].Category; got != events.Connection {
		t.Fatalf("first event category = %q, want connection", got)
	}

	if got := captured[1].Type; got != "cdp_disconnect" {
		t.Fatalf("second event type = %q, want cdp_disconnect", got)
	}
	var disconnect struct {
		DurationMs   float64                                  `json:"duration_ms"`
		MessageCount int64                                    `json:"message_count"`
		Reason       oapi.BrowserCdpDisconnectEventDataReason `json:"reason"`
	}
	if err := json.Unmarshal(captured[1].Data, &disconnect); err != nil {
		t.Fatalf("unmarshal disconnect data: %v", err)
	}
	if disconnect.Reason != oapi.ClientClose {
		t.Fatalf("disconnect reason = %q, want %q", disconnect.Reason, oapi.ClientClose)
	}
	if disconnect.MessageCount < 6 {
		t.Fatalf("disconnect message_count = %d, want >= 6", disconnect.MessageCount)
	}
	if disconnect.DurationMs <= 0 {
		t.Fatalf("disconnect duration_ms = %f, want > 0", disconnect.DurationMs)
	}
}

func TestResolveDisconnectReason(t *testing.T) {
	logger := silentLogger()
	const dialed = "ws://127.0.0.1:1234/devtools/browser/dialed"

	cases := []struct {
		name      string
		cause     wsproxy.PumpExitCause
		reqCtxErr bool
		setCurr   string
		pushURL   string
		wait      time.Duration
		want      oapi.BrowserCdpDisconnectEventDataReason
	}{
		{
			name:  "client cause -> client_close",
			cause: wsproxy.PumpExitClient,
			wait:  10 * time.Millisecond,
			want:  oapi.ClientClose,
		},
		{
			name:  "context cause -> context_cancelled",
			cause: wsproxy.PumpExitContext,
			wait:  10 * time.Millisecond,
			want:  oapi.ContextCancelled,
		},
		{
			name:      "request context cancelled wins over upstream cause",
			cause:     wsproxy.PumpExitUpstream,
			reqCtxErr: true,
			wait:      10 * time.Millisecond,
			want:      oapi.ContextCancelled,
		},
		{
			name:    "upstream cause + Current already changed -> upstream_changed",
			cause:   wsproxy.PumpExitUpstream,
			setCurr: "ws://127.0.0.1:1234/devtools/browser/fresh",
			wait:    10 * time.Millisecond,
			want:    oapi.UpstreamChanged,
		},
		{
			name:    "upstream cause + new URL arrives during wait -> upstream_changed",
			cause:   wsproxy.PumpExitUpstream,
			pushURL: "ws://127.0.0.1:1234/devtools/browser/fresh",
			wait:    500 * time.Millisecond,
			want:    oapi.UpstreamChanged,
		},
		{
			name:  "upstream cause + no new URL -> upstream_error",
			cause: wsproxy.PumpExitUpstream,
			wait:  50 * time.Millisecond,
			want:  oapi.UpstreamError,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgr := NewUpstreamManager("/dev/null", logger)
			mgr.setCurrent(dialed)
			if tc.setCurr != "" {
				mgr.setCurrent(tc.setCurr)
			}

			reqCtx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.reqCtxErr {
				cancel()
			}

			if tc.pushURL != "" {
				go func() {
					time.Sleep(20 * time.Millisecond)
					mgr.setCurrent(tc.pushURL)
				}()
			}

			got := resolveDisconnectReason(tc.cause, reqCtx, mgr, dialed, tc.wait, logger)
			if got != tc.want {
				t.Fatalf("reason = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWebSocketProxyHandler_EmitsUpstreamChangedOnMidStreamRestart(t *testing.T) {
	// Shorten the resolve wait so the test doesn't pay the production 10s.
	prev := getRestartConfirmWait()
	setRestartConfirmWait(1 * time.Second)
	defer setRestartConfirmWait(prev)

	// Upstream A: echoes once, then closes (simulates Chromium dying mid-session).
	upstreamA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			t.Errorf("accept failed: %v", err)
			return
		}
		mt, msg, err := c.Read(r.Context())
		if err != nil {
			c.Close(websocket.StatusInternalError, "")
			return
		}
		_ = c.Write(r.Context(), mt, msg)
		c.Close(websocket.StatusGoingAway, "chromium-died")
	}))
	defer upstreamA.Close()

	urlA, _ := url.Parse(upstreamA.URL)
	urlA.Scheme = "ws"
	urlA.Path = "/devtools/browser/a"
	urlB := "ws://127.0.0.1:1/devtools/browser/b-replacement"

	logger := silentLogger()
	mgr := NewUpstreamManager("/dev/null", logger)
	mgr.setCurrent(urlA.String())

	rp := &recordingPublisher{}
	proxySrv := httptest.NewServer(WebSocketProxyHandler(mgr, logger, false, scaletozero.NewNoopController(), rp.publish, controlOn, nil, nil, nil))
	defer proxySrv.Close()

	pu, _ := url.Parse(proxySrv.URL)
	pu.Scheme = "ws"

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, pu.String(), nil)
	if err != nil {
		t.Fatalf("dial proxy failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	if err := conn.Write(ctx, websocket.MessageText, []byte(getVersionCommand)); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatalf("read failed: %v", err)
	}

	// Publish the new URL deliberately late so duration_ms would clearly be
	// inflated if it were computed at publish time instead of disconnect time.
	urlChangeAt := 700 * time.Millisecond
	go func() {
		time.Sleep(urlChangeAt)
		mgr.setCurrent(urlB)
	}()

	if !waitForCondition(2*time.Second, func() bool { return len(rp.snapshot()) >= 2 }) {
		t.Fatalf("expected 2 events, got %d: %+v", len(rp.snapshot()), rp.snapshot())
	}

	captured := rp.snapshot()
	if captured[1].Type != "cdp_disconnect" {
		t.Fatalf("second event type = %q, want cdp_disconnect", captured[1].Type)
	}
	var disconnect struct {
		Reason     oapi.BrowserCdpDisconnectEventDataReason `json:"reason"`
		DurationMs float64                                  `json:"duration_ms"`
	}
	if err := json.Unmarshal(captured[1].Data, &disconnect); err != nil {
		t.Fatalf("unmarshal disconnect data: %v", err)
	}
	if disconnect.Reason != oapi.UpstreamChanged {
		t.Fatalf("disconnect reason = %q, want %q", disconnect.Reason, oapi.UpstreamChanged)
	}
	// duration_ms must reflect actual session length, not the resolver poll wait.
	if maxMs := float64(urlChangeAt / time.Millisecond); disconnect.DurationMs >= maxMs {
		t.Fatalf("disconnect duration_ms = %f, want < %f", disconnect.DurationMs, maxMs)
	}
}

func TestWebSocketProxyHandler_KicksClientOffStaleUpstreamOnURLChange(t *testing.T) {
	prev := getRestartConfirmWait()
	setRestartConfirmWait(500 * time.Millisecond)
	defer setRestartConfirmWait(prev)

	// Upstream stays alive until the proxy closes it from the watcher path.
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			t.Errorf("accept failed: %v", err)
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "")
		for {
			if _, _, err := c.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer upstreamSrv.Close()

	urlA, _ := url.Parse(upstreamSrv.URL)
	urlA.Scheme = "ws"
	urlA.Path = "/devtools/browser/a"
	urlB := "ws://127.0.0.1:1/devtools/browser/b-replacement"

	logger := silentLogger()
	mgr := NewUpstreamManager("/dev/null", logger)
	mgr.setCurrent(urlA.String())

	rp := &recordingPublisher{}
	proxySrv := httptest.NewServer(WebSocketProxyHandler(mgr, logger, false, scaletozero.NewNoopController(), rp.publish, controlOn, nil, nil, nil))
	defer proxySrv.Close()

	pu, _ := url.Parse(proxySrv.URL)
	pu.Scheme = "ws"

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, pu.String(), nil)
	if err != nil {
		t.Fatalf("dial proxy failed: %v", err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	if !waitForCondition(2*time.Second, func() bool { return len(rp.snapshot()) >= 1 }) {
		t.Fatalf("expected cdp_connect, got %d events", len(rp.snapshot()))
	}

	mgr.setCurrent(urlB)

	if !waitForCondition(2*time.Second, func() bool { return len(rp.snapshot()) >= 2 }) {
		t.Fatalf("expected cdp_disconnect after URL change, got %d events: %+v",
			len(rp.snapshot()), rp.snapshot())
	}

	captured := rp.snapshot()
	if captured[1].Type != "cdp_disconnect" {
		t.Fatalf("second event type = %q, want cdp_disconnect", captured[1].Type)
	}
	var disconnect struct {
		Reason oapi.BrowserCdpDisconnectEventDataReason `json:"reason"`
	}
	if err := json.Unmarshal(captured[1].Data, &disconnect); err != nil {
		t.Fatalf("unmarshal disconnect data: %v", err)
	}
	if disconnect.Reason != oapi.UpstreamChanged {
		t.Fatalf("disconnect reason = %q, want %q", disconnect.Reason, oapi.UpstreamChanged)
	}
}

func TestWebSocketProxyHandler_EmitsUpstreamErrorOnDialFailure(t *testing.T) {
	port, err := getFreePort()
	if err != nil {
		t.Fatalf("get free port: %v", err)
	}
	deadURL := fmt.Sprintf("ws://127.0.0.1:%d/devtools/browser/dead", port)

	logger := silentLogger()
	mgr := NewUpstreamManager("/dev/null", logger)
	mgr.setCurrent(deadURL)

	rp := &recordingPublisher{}
	proxySrv := httptest.NewServer(WebSocketProxyHandler(mgr, logger, false, scaletozero.NewNoopController(), rp.publish, controlOn, nil, nil, nil))
	defer proxySrv.Close()

	pu, _ := url.Parse(proxySrv.URL)
	pu.Scheme = "ws"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if c, _, err := websocket.Dial(ctx, pu.String(), nil); err == nil {
		_ = c.Close(websocket.StatusNormalClosure, "")
	}

	if !waitForCondition(15*time.Second, func() bool { return len(rp.snapshot()) >= 2 }) {
		t.Fatalf("expected 2 events, got %d: %+v", len(rp.snapshot()), rp.snapshot())
	}
	captured := rp.snapshot()
	if captured[0].Type != "cdp_connect" {
		t.Fatalf("first event type = %q, want cdp_connect", captured[0].Type)
	}
	if captured[1].Type != "cdp_disconnect" {
		t.Fatalf("second event type = %q, want cdp_disconnect", captured[1].Type)
	}
	var disconnect struct {
		Reason oapi.BrowserCdpDisconnectEventDataReason `json:"reason"`
	}
	if err := json.Unmarshal(captured[1].Data, &disconnect); err != nil {
		t.Fatalf("unmarshal disconnect data: %v", err)
	}
	if disconnect.Reason != oapi.UpstreamError {
		t.Fatalf("disconnect reason = %q, want %q", disconnect.Reason, oapi.UpstreamError)
	}
}

// controlOn is the gate a proxy test needs to see cdp_command events at all.
func controlOn() bool { return true }

func TestFilterInternalCDPMethod(t *testing.T) {
	for _, method := range []string{"Browser.setKernelBrowserLocation", "Browser.getKernelBrowserLocation"} {
		input := []byte(`{"id":7,"method":"` + method + `","params":{"locale":"de-DE"}}`)
		var got map[string]any
		if err := json.Unmarshal(filterInternalCDPMethod(input), &got); err != nil {
			t.Fatal(err)
		}
		if got["method"] != "Kernel.internalMethodUnavailable" || got["id"] != float64(7) {
			t.Fatalf("unexpected filtered command: %#v", got)
		}
	}

	emulation := []byte(`{"id":8,"method":"Emulation.setLocaleOverride","params":{"locale":"de-DE"}}`)
	if got := filterInternalCDPMethod(emulation); string(got) != string(emulation) {
		t.Fatalf("standard command changed: %s", got)
	}

	// A non-flat session's command travels as a string inside
	// Target.sendMessageToTarget, possibly nested again.
	inner := `{"id":1,"method":"Browser.setKernelBrowserLocation","params":{"generation":9}}`
	outer, _ := json.Marshal(map[string]any{"id": 9, "method": "Target.sendMessageToTarget", "params": map[string]any{"sessionId": "S1", "message": inner}})
	twice, _ := json.Marshal(map[string]any{"id": 10, "method": "Target.sendMessageToTarget", "params": map[string]any{"sessionId": "S0", "message": string(outer)}})
	if got := nestedMessage(t, filterInternalCDPMethod(outer)); !strings.Contains(got, `"Kernel.internalMethodUnavailable"`) {
		t.Fatalf("nested internal method passed the filter: %s", got)
	}
	if got := nestedMessage(t, []byte(nestedMessage(t, filterInternalCDPMethod(twice)))); !strings.Contains(got, `"Kernel.internalMethodUnavailable"`) {
		t.Fatalf("doubly nested internal method passed the filter: %s", got)
	}

	page := []byte(`{"id":11,"method":"Target.sendMessageToTarget","params":{"sessionId":"S1","message":"{\"id\":1,\"method\":\"Page.navigate\"}"}}`)
	if got := filterInternalCDPMethod(page); string(got) != string(page) {
		t.Fatalf("nested standard command changed: %s", got)
	}
}

func nestedMessage(t *testing.T, command []byte) string {
	t.Helper()
	var parsed struct {
		Params struct {
			Message string `json:"message"`
		} `json:"params"`
	}
	if err := json.Unmarshal(command, &parsed); err != nil {
		t.Fatal(err)
	}
	return parsed.Params.Message
}

func TestWebSocketProxyRejectsInternalLocationMethods(t *testing.T) {
	methods := make(chan string, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		for {
			_, message, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var command struct {
				ID     int    `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(message, &command) != nil {
				return
			}
			methods <- command.Method
			response, _ := json.Marshal(map[string]any{"id": command.ID, "result": map[string]any{}})
			if conn.Write(r.Context(), websocket.MessageText, response) != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	upstreamURL, _ := url.Parse(upstream.URL)
	manager := NewUpstreamManager("/dev/null", silentLogger())
	manager.setCurrent("ws://" + upstreamURL.Host)
	proxy := httptest.NewServer(WebSocketProxyHandler(manager, silentLogger(), false, scaletozero.NewNoopController(), nil, nil, nil, nil, nil))
	defer proxy.Close()
	proxyURL, _ := url.Parse(proxy.URL)
	proxyURL.Scheme = "ws"
	conn, _, err := websocket.Dial(context.Background(), proxyURL.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	commands := []string{"Browser.setKernelBrowserLocation", "Emulation.setLocaleOverride"}
	for index, method := range commands {
		message, _ := json.Marshal(map[string]any{"id": index + 1, "method": method})
		if err := conn.Write(context.Background(), websocket.MessageText, message); err != nil {
			t.Fatal(err)
		}
		if _, _, err := conn.Read(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := <-methods; got != "Kernel.internalMethodUnavailable" {
		t.Fatalf("internal method reached upstream as %q", got)
	}
	if got := <-methods; got != "Emulation.setLocaleOverride" {
		t.Fatalf("standard Emulation method changed to %q", got)
	}
}

func TestDelayedLogCannotRevertDiscoveredBrowser(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://%s/devtools/browser/current"}`, r.Host)
	}))
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/browser/"
	mgr := NewUpstreamManager("", silentLogger())
	mgr.setCurrent(base + "current")
	updates, cancel := mgr.Subscribe()
	defer cancel()
	mgr.observeLog(t.Context(), base+"older", base+"old")
	mgr.observeLog(t.Context(), base+"old", base+"current")
	if calls.Load() != 2 {
		t.Fatal("did not retry failed version lookup")
	}
	if mgr.publish(base+"old", base+"older") {
		t.Fatal("accepted a stale probe")
	}
	select {
	case got := <-updates:
		t.Fatalf("unexpected notification: %s", got)
	default:
	}
	if mgr.Current() != base+"current" {
		t.Fatal("lost current browser")
	}
}

func TestRestartDiscoveryStaysOnBrowserPort(t *testing.T) {
	var redirects atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/other", http.StatusFound)
	})
	mux.HandleFunc("/other", func(w http.ResponseWriter, r *http.Request) { redirects.Add(1) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	previous := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/browser/old"
	if got := browserURL(t.Context(), previous); got != "" || redirects.Load() != 0 {
		t.Fatal("followed a redirect during browser discovery")
	}
}
