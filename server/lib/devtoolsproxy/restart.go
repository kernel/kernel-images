package devtoolsproxy

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/kernel/kernel-images/server/lib/cdpclient"
)

// ProbeRestart verifies the new browser before publishing a directly discovered
// URL to the proxy and its subscribers. The log watcher still handles initial
// startup and restarts that weren't initiated by the API.
func (u *UpstreamManager) ProbeRestart(ctx context.Context, previous string) bool {
	current := u.Current()
	candidate := current
	if current == previous {
		candidate = browserURL(ctx, previous)
	}
	if candidate == "" || candidate == previous {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c, err := cdpclient.Dial(probeCtx, candidate)
	if err != nil {
		return false
	}
	defer c.Close()
	if _, err := c.GetBrowserVersion(probeCtx); err != nil {
		u.logger.Debug("browser version probe failed", "err", err)
		return false
	}
	return u.publish(current, candidate)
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
	current := u.Current()
	if current == endpoint {
		return
	}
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
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		if live := browserURL(ctx, endpoint); live != "" {
			return live == endpoint
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
}
