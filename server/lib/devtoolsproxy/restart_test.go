package devtoolsproxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

func answerVersion(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	var req struct {
		ID     int
		Method string
	}
	if wsjson.Read(r.Context(), c, &req) == nil && req.Method == "Browser.getVersion" {
		_ = wsjson.Write(r.Context(), c, map[string]any{"id": req.ID, "result": map[string]string{"product": "Chrome/test"}})
	}
}

func TestRestartLogFallback(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })
	mux.HandleFunc("/devtools/browser/new", answerVersion)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/browser/"
	previous := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://%s/devtools/browser/old"}`, r.Host)
	}))
	defer previous.Close()
	for _, scenario := range []string{"failed start", "different port", "delayed log"} {
		t.Run(scenario, func(t *testing.T) {
			mgr := NewUpstreamManager("", silentLogger())
			old := base + "old"
			if scenario == "different port" {
				old = "ws" + strings.TrimPrefix(previous.URL, "http") + "/devtools/browser/old"
			}
			mgr.setCurrent(old)
			updates, cancel := mgr.Subscribe()
			defer cancel()
			restart := mgr.BeginRestart()
			defer restart.Close()
			mgr.observeLog(t.Context(), base+"older", base+"new")
			require.Equal(t, old, mgr.Current())
			require.Empty(t, updates)
			if scenario == "failed start" {
				restart.Close()
			} else {
				require.True(t, restart.Probe(t.Context()))
			}
			require.Equal(t, base+"new", mgr.Current())
			require.Len(t, updates, 1)
			require.Equal(t, base+"new", <-updates)
			mgr.observeLog(t.Context(), base+"new", base+"recovered")
			require.Equal(t, base+"recovered", mgr.Current())
		})
	}
}

func TestRestartDeadHintOnDifferentPort(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://%s/devtools/browser/other"}`, r.Host)
			return
		}
		http.NotFound(w, r)
	}))
	defer dead.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://%s/devtools/browser/live"}`, r.Host)
	})
	mux.HandleFunc("/devtools/browser/live", answerVersion)
	live := httptest.NewServer(mux)
	defer live.Close()
	base := "ws" + strings.TrimPrefix(live.URL, "http") + "/devtools/browser/"
	mgr := NewUpstreamManager("", silentLogger())
	mgr.setCurrent(base + "old")
	restart := mgr.BeginRestart()
	defer restart.Close()
	stale := "ws" + strings.TrimPrefix(dead.URL, "http") + "/devtools/browser/dead"
	mgr.observeLog(t.Context(), base+"old", stale)
	require.True(t, restart.Probe(t.Context()))
	require.Equal(t, base+"live", mgr.Current())
	mgr.observeLog(t.Context(), stale, stale)
	require.Equal(t, base+"live", mgr.Current())
}

func TestRestartCloseCannotOvertakeNewLog(t *testing.T) {
	probing, confirming := make(chan struct{}), make(chan struct{}, 1)
	releaseProbe, releaseLog := make(chan struct{}), make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/devtools/browser/intermediate", func(w http.ResponseWriter, r *http.Request) {
		close(probing)
		select {
		case <-releaseProbe:
		case <-r.Context().Done():
			return
		}
		answerVersion(w, r)
	})
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		select {
		case confirming <- struct{}{}:
		default:
		}
		select {
		case <-releaseLog:
		case <-r.Context().Done():
			return
		}
		fmt.Fprintf(w, `{"webSocketDebuggerUrl":"ws://%s/devtools/browser/latest"}`, r.Host)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/browser/"
	mgr := NewUpstreamManager("", silentLogger())
	mgr.setCurrent(base + "old")
	updates, cancel := mgr.Subscribe()
	defer cancel()
	restart := mgr.BeginRestart()
	mgr.observeLog(t.Context(), base+"old", base+"intermediate")
	done := make(chan struct{})
	go func() { restart.Close(); close(done) }()
	select {
	case <-probing:
	case <-time.After(time.Second):
		t.Fatal("no recovery probe")
	}
	observed := make(chan struct{})
	go func() { mgr.observeLog(t.Context(), base+"intermediate", base+"latest"); close(observed) }()
	select {
	case <-confirming:
	case <-time.After(time.Second):
		t.Fatal("no log confirmation")
	}
	close(releaseProbe)
	<-done
	early := len(updates)
	close(releaseLog)
	<-observed
	require.Zero(t, early)
	require.Equal(t, base+"latest", mgr.Current())
	require.Len(t, updates, 1)
	require.Equal(t, base+"latest", <-updates)
}
