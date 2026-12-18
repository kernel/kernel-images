package devtoolsproxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/stretchr/testify/require"
)

func TestRestartConflictingLogDuringProbe(t *testing.T) {
	mgr := NewUpstreamManager("", silentLogger())
	var advanced atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		id := "first"
		if advanced.Load() {
			id = "second"
		}
		fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://%s/devtools/browser/%s"}`, r.Host, id)
	})
	mux.HandleFunc("/devtools/browser/{id}", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		var req struct {
			ID     int
			Method string
		}
		if wsjson.Read(r.Context(), c, &req) != nil || req.Method != "Browser.getVersion" {
			return
		}
		if r.PathValue("id") == "first" {
			// A newer browser announces itself before the old one replies.
			advanced.Store(true)
			prefix := "ws://" + r.Host + "/devtools/browser/"
			mgr.observeLog(r.Context(), prefix+"dead", prefix+"second")
		}
		_ = wsjson.Write(r.Context(), c, map[string]any{"id": req.ID, "result": map[string]string{"product": "Chrome/test"}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/browser/"
	mgr.setCurrent(base + "old")
	updates, cancel := mgr.Subscribe()
	defer cancel()
	restart := mgr.BeginRestart()
	defer restart.Close()
	mgr.observeLog(t.Context(), base+"old", base+"dead")
	require.Equal(t, base+"old", mgr.Current())
	require.False(t, restart.Probe(t.Context()))
	require.True(t, advanced.Load(), "a dead log URL must not disable direct discovery")
	require.Equal(t, base+"old", mgr.Current())
	require.Empty(t, updates)
	require.True(t, restart.Probe(t.Context()))
	require.Equal(t, base+"second", mgr.Current())
	require.Len(t, updates, 1)
	require.Equal(t, base+"second", <-updates)
}

func TestFailedRestartReleasesLogWatcher(t *testing.T) {
	mgr := NewUpstreamManager("", silentLogger())
	mgr.setCurrent("ws://old")
	restart := mgr.BeginRestart()
	mgr.observeLog(t.Context(), "ws://old", "ws://pending")
	require.Equal(t, "ws://old", mgr.Current())
	restart.Close()
	mgr.observeLog(t.Context(), "ws://pending", "ws://recovered")
	require.Equal(t, "ws://recovered", mgr.Current())
}
