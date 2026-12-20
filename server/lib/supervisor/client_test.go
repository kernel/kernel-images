package supervisor

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeSupervisord struct {
	socket string
	mu     sync.Mutex
	calls  []string
}

func (f *fakeSupervisord) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func startFake(t *testing.T, handler func(w http.ResponseWriter, body string)) *fakeSupervisord {
	t.Helper()
	dir, err := os.MkdirTemp("", "sv")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	f := &fakeSupervisord{socket: filepath.Join(dir, "s.sock")}
	ln, err := net.Listen("unix", f.socket)
	require.NoError(t, err)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.calls = append(f.calls, string(b))
		f.mu.Unlock()
		handler(w, string(b))
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return f
}

func okBool(w http.ResponseWriter, _ string) {
	io.WriteString(w, `<?xml version='1.0'?><methodResponse><params><param><value><boolean>1</boolean></value></param></params></methodResponse>`)
}

func fault(code, msg string) func(http.ResponseWriter, string) {
	return func(w http.ResponseWriter, _ string) {
		io.WriteString(w, `<?xml version='1.0'?><methodResponse><fault><value><struct>`+
			`<member><name>faultCode</name><value><int>`+code+`</int></value></member>`+
			`<member><name>faultString</name><value><string>`+msg+`</string></value></member>`+
			`</struct></value></fault></methodResponse>`)
	}
}

func TestStartAndStopSendWait(t *testing.T) {
	f := startFake(t, okBool)
	c := &Client{SocketPath: f.socket}
	require.NoError(t, c.StartProcess(context.Background(), "chromium"))
	require.NoError(t, c.StopProcess(context.Background(), "chromium"))
	calls := f.Calls()
	require.Len(t, calls, 2)
	assert.Contains(t, calls[0], "<methodName>supervisor.startProcess</methodName>")
	assert.Contains(t, calls[0], "<string>chromium</string>")
	assert.Contains(t, calls[0], "<boolean>1</boolean>")
	assert.Contains(t, calls[1], "<methodName>supervisor.stopProcess</methodName>")
}

func TestProcessState(t *testing.T) {
	f := startFake(t, func(w http.ResponseWriter, _ string) {
		io.WriteString(w, `<methodResponse><params><param><value><struct>`+
			`<member><name>name</name><value><string>chromium</string></value></member>`+
			`<member><name>state</name><value><int>0</int></value></member>`+
			`<member><name>statename</name><value><string>STOPPED</string></value></member>`+
			`</struct></value></param></params></methodResponse>`)
	})
	state, err := (&Client{SocketPath: f.socket}).ProcessState(context.Background(), "chromium")
	require.NoError(t, err)
	assert.Equal(t, "STOPPED", state)
	assert.NotContains(t, f.Calls()[0], "<boolean>")
}

func TestFaults(t *testing.T) {
	f := startFake(t, fault("70", "NOT_RUNNING: chromium"))
	err := (&Client{SocketPath: f.socket}).StopProcess(context.Background(), "chromium")
	require.Error(t, err)
	assert.True(t, IsFault(err, FaultNotRunning))
	assert.False(t, errors.Is(err, ErrUnavailable))
	assert.Contains(t, err.Error(), "NOT_RUNNING")
}

func TestFalseAndMalformedResponses(t *testing.T) {
	f := startFake(t, func(w http.ResponseWriter, body string) {
		if strings.Contains(body, "startProcess") {
			io.WriteString(w, `<methodResponse><params><param><value><boolean>0</boolean></value></param></params></methodResponse>`)
			return
		}
		io.WriteString(w, `not xml`)
	})
	c := &Client{SocketPath: f.socket}
	assert.ErrorContains(t, c.StartProcess(context.Background(), "chromium"), "returned false")
	err := c.StopProcess(context.Background(), "chromium")
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrUnavailable))
}

func TestHTTPError(t *testing.T) {
	f := startFake(t, func(w http.ResponseWriter, _ string) { w.WriteHeader(http.StatusUnauthorized) })
	err := (&Client{SocketPath: f.socket}).StartProcess(context.Background(), "chromium")
	require.ErrorContains(t, err, "401")
	assert.False(t, errors.Is(err, ErrUnavailable))
}

func TestMissingSocketIsUnavailable(t *testing.T) {
	err := (&Client{SocketPath: filepath.Join(t.TempDir(), "missing.sock")}).StartProcess(context.Background(), "chromium")
	assert.ErrorIs(t, err, ErrUnavailable)
}

func TestCancelAfterSendIsNotUnavailable(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	f := startFake(t, func(w http.ResponseWriter, _ string) { <-release })
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := (&Client{SocketPath: f.socket}).StartProcess(ctx, "chromium")
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, errors.Is(err, ErrUnavailable))
	assert.Less(t, time.Since(start), 2*time.Second)
	assert.Len(t, f.Calls(), 1)
}

func TestSocketFromConfig(t *testing.T) {
	write := func(s string) string {
		p := filepath.Join(t.TempDir(), "supervisord.conf")
		require.NoError(t, os.WriteFile(p, []byte(s), 0o644))
		return p
	}
	socket, ok := SocketFromConfig(write("[unix_http_server]\nfile=/other.sock\n\n[supervisorctl]\n; comment\nserverurl = unix:///var/run/supervisor.sock\n"))
	assert.True(t, ok)
	assert.Equal(t, "/var/run/supervisor.sock", socket)

	_, ok = SocketFromConfig(write("[supervisorctl]\nserverurl=http://127.0.0.1:9001\n"))
	assert.False(t, ok)
	_, ok = SocketFromConfig(write("[supervisorctl]\nserverurl=unix:///s.sock\nusername=u\n"))
	assert.False(t, ok)
	_, ok = SocketFromConfig(write("[unix_http_server]\nfile=/s.sock\n"))
	assert.False(t, ok)
	_, ok = SocketFromConfig(filepath.Join(t.TempDir(), "missing.conf"))
	assert.False(t, ok)
}
