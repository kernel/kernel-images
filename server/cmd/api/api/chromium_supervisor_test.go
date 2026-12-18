package api

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeChromiumSupervisord struct {
	mu      sync.Mutex
	methods []string
}

func (f *fakeChromiumSupervisord) Methods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.methods...)
}

// useFakeSupervisor points the helpers at a fake supervisord socket and puts a
// fake supervisorctl on PATH that records its arguments and prints cliOut.
func useFakeSupervisor(t *testing.T, socket string, cliOut string) (cliLog string) {
	t.Helper()
	prev := chromiumSupervisorSocket
	chromiumSupervisorSocket = func() (string, bool) { return socket, true }
	t.Cleanup(func() { chromiumSupervisorSocket = prev })

	bin := t.TempDir()
	cliLog = filepath.Join(bin, "calls")
	script := "#!/bin/sh\necho \"$@\" >> " + cliLog + "\necho '" + cliOut + "'\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "supervisorctl"), []byte(script), 0o755))
	t.Setenv("PATH", bin)
	return cliLog
}

func serveFakeChromiumSupervisord(t *testing.T, handler func(w http.ResponseWriter, method string)) (*fakeChromiumSupervisord, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "sv")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)
	f := &fakeChromiumSupervisord{}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		method := strings.TrimPrefix(string(b)[strings.Index(string(b), "<methodName>"):], "<methodName>")
		method = method[:strings.Index(method, "<")]
		f.mu.Lock()
		f.methods = append(f.methods, method)
		f.mu.Unlock()
		handler(w, method)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return f, socket
}

func cliCalls(t *testing.T, path string) []string {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

const xmlTrue = `<methodResponse><params><param><value><boolean>1</boolean></value></param></params></methodResponse>`

func xmlState(state string) string {
	return `<methodResponse><params><param><value><struct><member><name>statename</name><value><string>` +
		state + `</string></value></member></struct></value></param></params></methodResponse>`
}

func TestRunChromiumSupervisorUsesSocket(t *testing.T) {
	f, socket := serveFakeChromiumSupervisord(t, func(w http.ResponseWriter, _ string) { io.WriteString(w, xmlTrue) })
	cliLog := useFakeSupervisor(t, socket, "")

	require.NoError(t, runChromiumSupervisor(context.Background(), "start"))
	require.NoError(t, runChromiumSupervisor(context.Background(), "stop"))
	assert.Equal(t, []string{"supervisor.startProcess", "supervisor.stopProcess"}, f.Methods())
	assert.Empty(t, cliCalls(t, cliLog))
}

func TestRunChromiumSupervisorFallsBackWhenSocketUnavailable(t *testing.T) {
	cliLog := useFakeSupervisor(t, filepath.Join(t.TempDir(), "missing.sock"), "chromium: started")

	require.NoError(t, runChromiumSupervisor(context.Background(), "start"))
	assert.Equal(t, []string{"-c " + supervisorCtlConf + " start chromium"}, cliCalls(t, cliLog))
}

func TestRunChromiumSupervisorDoesNotRepeatAmbiguousStart(t *testing.T) {
	_, socket := serveFakeChromiumSupervisord(t, func(w http.ResponseWriter, _ string) {
		conn, _, err := w.(http.Hijacker).Hijack()
		require.NoError(t, err)
		conn.Close()
	})
	cliLog := useFakeSupervisor(t, socket, "")

	require.Error(t, runChromiumSupervisor(context.Background(), "start"))
	assert.Empty(t, cliCalls(t, cliLog))
}

func TestRunChromiumSupervisorReturnsSpawnFault(t *testing.T) {
	_, socket := serveFakeChromiumSupervisord(t, func(w http.ResponseWriter, _ string) {
		io.WriteString(w, `<methodResponse><fault><value><struct><member><name>faultCode</name><value><int>50</int></value></member>`+
			`<member><name>faultString</name><value><string>SPAWN_ERROR: chromium</string></value></member></struct></value></fault></methodResponse>`)
	})
	cliLog := useFakeSupervisor(t, socket, "")

	err := runChromiumSupervisor(context.Background(), "start")
	require.ErrorContains(t, err, "SPAWN_ERROR")
	assert.Empty(t, cliCalls(t, cliLog))
}

func TestStopChromiumTreatsNotRunningAsStopped(t *testing.T) {
	f, socket := serveFakeChromiumSupervisord(t, func(w http.ResponseWriter, method string) {
		if method == "supervisor.stopProcess" {
			io.WriteString(w, `<methodResponse><fault><value><struct><member><name>faultCode</name><value><int>70</int></value></member>`+
				`<member><name>faultString</name><value><string>NOT_RUNNING: chromium</string></value></member></struct></value></fault></methodResponse>`)
			return
		}
		io.WriteString(w, xmlState("STOPPED"))
	})
	cliLog := useFakeSupervisor(t, socket, "")

	require.NoError(t, (&ApiService{}).stopChromium(context.Background()))
	assert.Equal(t, []string{"supervisor.stopProcess", "supervisor.getProcessInfo"}, f.Methods())
	assert.Empty(t, cliCalls(t, cliLog))
}

func TestStopChromiumConfirmsStoppedState(t *testing.T) {
	f, socket := serveFakeChromiumSupervisord(t, func(w http.ResponseWriter, method string) {
		if method == "supervisor.stopProcess" {
			io.WriteString(w, xmlTrue)
			return
		}
		io.WriteString(w, xmlState("STOPPED"))
	})
	useFakeSupervisor(t, socket, "")

	require.NoError(t, (&ApiService{}).stopChromium(context.Background()))
	assert.Equal(t, []string{"supervisor.stopProcess", "supervisor.getProcessInfo"}, f.Methods())
}

func TestChromiumSupervisorStatusFallsBackToCLI(t *testing.T) {
	cliLog := useFakeSupervisor(t, filepath.Join(t.TempDir(), "missing.sock"), "chromium                         RUNNING   pid 42, uptime 0:00:01")

	status, out, err := chromiumSupervisorStatus(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "RUNNING", status)
	assert.Contains(t, out, "pid 42")
	assert.Equal(t, []string{"-c " + supervisorCtlConf + " status chromium"}, cliCalls(t, cliLog))
}
