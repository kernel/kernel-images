package devtoolsproxy

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/kernel/kernel-images/server/lib/cdpclient"
)

// Restart holds log announcements until the new browser answers CDP.
// The API serializes managed restarts under chromiumConfigMu.
type Restart struct {
	manager  *UpstreamManager
	previous string
	hint     string // protected by manager.subsMu
}

// BeginRestart must be called before starting Chromium.
func (u *UpstreamManager) BeginRestart() *Restart {
	u.subsMu.Lock()
	defer u.subsMu.Unlock()
	u.restart = &Restart{manager: u, previous: u.Current()}
	return u.restart
}

// Close restores log discovery if the start failed or timed out.
func (r *Restart) Close() {
	u := r.manager
	u.subsMu.Lock()
	if u.restart != r {
		u.subsMu.Unlock()
		return
	}
	hint := r.hint
	u.restart = nil
	u.subsMu.Unlock()
	// A failed supervisor command can still leave a running replacement. The
	// watcher already consumed its announcement; don't wait for another one.
	if hint != "" && hint != r.previous && checkVersion(context.Background(), hint) == nil {
		// Let an in-flight log confirmation finish first. Only a published
		// replacement supersedes recovery, not a rejected stale announcement.
		u.logMu.Lock()
		defer u.logMu.Unlock()
		u.subsMu.Lock()
		defer u.subsMu.Unlock()
		if u.restart == nil && u.Current() == r.previous {
			u.setCurrentLocked(hint)
		}
	}
}

// Probe keeps polling the browser port even if an intermediate log URL
// disappeared before it could serve a command.
func (r *Restart) Probe(ctx context.Context) bool {
	u := r.manager
	u.subsMu.Lock()
	hint := r.hint
	u.subsMu.Unlock()
	candidate := r.findBrowser(ctx, hint)
	if candidate == "" {
		return false
	}
	u.subsMu.Lock()
	defer u.subsMu.Unlock()
	// A newer announcement during the round trip invalidates this probe.
	if u.restart != r || (r.hint != hint && r.hint != candidate) {
		return false
	}
	u.restart = nil
	u.setCurrentLocked(candidate)
	return true
}

// Prefer the announced listener, but don't let a dead intermediate browser
// hide a new one on the original port. Check each listener at most once.
func (r *Restart) findBrowser(ctx context.Context, hint string) string {
	if hint != "" && hint != r.previous {
		candidate := browserURL(ctx, hint)
		if candidate == "" || candidate == r.previous {
			candidate = hint
		}
		err := checkVersion(ctx, candidate)
		if err == nil {
			return candidate
		}
		// A listener accepting connections can still be initializing CDP.
		// Only fall back across ports for a refused connection.
		if sameListener(hint, r.previous) || !errors.Is(err, syscall.ECONNREFUSED) {
			return ""
		}
	}
	candidate := browserURL(ctx, r.previous)
	if candidate != "" && candidate != r.previous && checkVersion(ctx, candidate) == nil {
		return candidate
	}
	return ""
}

func sameListener(a, b string) bool {
	base, _, ok := strings.Cut(a, "/devtools/browser/")
	return ok && strings.HasPrefix(b, base+"/devtools/browser/")
}

func checkVersion(ctx context.Context, endpoint string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c, err := cdpclient.Dial(ctx, endpoint)
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.GetBrowserVersion(ctx)
	return err
}

func browserURL(ctx context.Context, previous string) string {
	p, err := url.Parse(previous)
	if err != nil || p.Scheme != "ws" || (p.Hostname() != "127.0.0.1" && p.Hostname() != "::1") {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	endpoint, err := cdpclient.BrowserWebSocketURL(ctx, "http://"+p.Host+"/json/version")
	prefix := "ws://" + p.Host + "/devtools/browser/"
	id, ok := strings.CutPrefix(endpoint, prefix)
	if err != nil || !ok || id == "" || strings.ContainsAny(id, "/?#") {
		return ""
	}
	return endpoint
}

func (u *UpstreamManager) observeLog(ctx context.Context, lastLogged, endpoint string) {
	u.logMu.Lock()
	defer u.logMu.Unlock()
	u.subsMu.Lock()
	current := u.Current()
	if current == endpoint {
		u.subsMu.Unlock()
		return
	}
	if u.restart != nil {
		u.restart.hint = endpoint
		u.subsMu.Unlock()
		return
	}
	u.subsMu.Unlock()
	// Direct discovery can advance through several browsers while tail sleeps.
	// Until tail catches up, only accept a conflicting line if Chrome confirms it.
	if current != "" && current != lastLogged && !confirmLog(ctx, endpoint) {
		return
	}
	u.publish(current, endpoint)
}

func confirmLog(ctx context.Context, endpoint string) bool {
	checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		if live := browserURL(checkCtx, endpoint); live != "" {
			return live == endpoint
		}
		select {
		case <-checkCtx.Done():
			return checkVersion(ctx, endpoint) == nil
		case <-time.After(50 * time.Millisecond):
		}
	}
}
