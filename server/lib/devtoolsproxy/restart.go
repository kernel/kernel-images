package devtoolsproxy

import (
	"context"
	"net/url"
	"strings"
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
	if hint != "" && responsive(context.Background(), hint) {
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
	// Follow a port change announced by Chromium rather than querying the
	// previous port, which might still be serving a different browser.
	address := hint
	if address == "" {
		address = r.previous
	}
	candidate := browserURL(ctx, address)
	if candidate == "" || candidate == r.previous {
		candidate = hint
	}
	if candidate == "" || candidate == r.previous || !responsive(ctx, candidate) {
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

func responsive(ctx context.Context, endpoint string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c, err := cdpclient.Dial(ctx, endpoint)
	if err != nil {
		return false
	}
	defer c.Close()
	_, err = c.GetBrowserVersion(ctx)
	return err == nil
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
	base, _, ok := strings.Cut(current, "/devtools/browser/")
	if current != lastLogged && ok && strings.HasPrefix(endpoint, base+"/devtools/browser/") {
		if !confirmLog(ctx, endpoint) {
			return
		}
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
			return responsive(ctx, endpoint)
		case <-time.After(50 * time.Millisecond):
		}
	}
}
