package api

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kernel/kernel-images/server/lib/logger"
)

func startFakeSupervisorSocket(t *testing.T, handler func(body string) (int, string)) (string, *[]string) {
	t.Helper()
	sockPath := filepath.Join(t.TempDir(), "supervisor.sock")
	ln, err := net.Listen("unix", sockPath)
	require.NoError(t, err)

	var mu sync.Mutex
	calls := &[]string{}

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPost, r.Method)
			require.Equal(t, "/RPC2", r.URL.Path)
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			body := string(raw)
			mu.Lock()
			*calls = append(*calls, body)
			mu.Unlock()
			status, resp := handler(body)
			w.Header().Set("Content-Type", "text/xml")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(resp))
		}),
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})

	prev := supervisorSocketPath
	supervisorSocketPath = sockPath
	t.Cleanup(func() { supervisorSocketPath = prev })
	return sockPath, calls
}

func xmlBoolResp(v bool) string {
	b := "0"
	if v {
		b = "1"
	}
	return `<?xml version='1.0'?><methodResponse><params><param><value><boolean>` + b + `</boolean></value></param></params></methodResponse>`
}

func xmlFaultResp(code int, msg string) string {
	return `<?xml version='1.0'?><methodResponse><fault><value><struct>` +
		`<member><name>faultCode</name><value><int>` + strconv.Itoa(code) + `</int></value></member>` +
		`<member><name>faultString</name><value><string>` + msg + `</string></value></member>` +
		`</struct></value></fault></methodResponse>`
}

func xmlProcessInfoResp(statename, description string) string {
	return `<?xml version='1.0'?><methodResponse><params><param><value><struct>` +
		`<member><name>name</name><value><string>chromium</string></value></member>` +
		`<member><name>statename</name><value><string>` + statename + `</string></value></member>` +
		`<member><name>description</name><value><string>` + description + `</string></value></member>` +
		`</struct></value></param></params></methodResponse>`
}

func TestStopChromium_XMLRPCSynchronousSkipsStatusCheck(t *testing.T) {
	_, calls := startFakeSupervisorSocket(t, func(body string) (int, string) {
		if strings.Contains(body, "supervisor.stopProcess") {
			assert.Contains(t, body, "<string>chromium</string>")
			assert.Contains(t, body, "<boolean>1</boolean>")
			return http.StatusOK, xmlBoolResp(true)
		}
		t.Errorf("unexpected RPC call: %s", body)
		return http.StatusInternalServerError, ""
	})

	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, nil))
	ctx := logger.AddToContext(context.Background(), log)

	svc := &ApiService{}
	require.NoError(t, svc.stopChromium(ctx))
	require.Len(t, *calls, 1, "synchronous stopProcess should skip follow-up getProcessInfo")

	logged := logBuf.String()
	assert.Contains(t, logged, "stopping chromium via supervisorctl")
	assert.Contains(t, logged, "chromium stopped")
	assert.Contains(t, logged, "outcome=success")
	assert.Contains(t, logged, "elapsed_ms=")
}

func TestStopChromium_XMLRPCNotRunningFault(t *testing.T) {
	for _, state := range []string{"STOPPED", "EXITED", "FATAL"} {
		t.Run(state, func(t *testing.T) {
			_, calls := startFakeSupervisorSocket(t, func(body string) (int, string) {
				switch {
				case strings.Contains(body, "supervisor.stopProcess"):
					return http.StatusOK, xmlFaultResp(supervisorFaultNotRunning, "NOT_RUNNING: chromium")
				case strings.Contains(body, "supervisor.getProcessInfo"):
					return http.StatusOK, xmlProcessInfoResp(state, "Not started")
				default:
					t.Errorf("unexpected RPC call: %s", body)
					return http.StatusInternalServerError, ""
				}
			})

			var logBuf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logBuf, nil))
			ctx := logger.AddToContext(context.Background(), log)

			svc := &ApiService{}
			require.NoError(t, svc.stopChromium(ctx))
			require.Len(t, *calls, 2, "NOT_RUNNING fault must verify state via getProcessInfo")

			logged := logBuf.String()
			assert.Contains(t, logged, "chromium stopped")
			assert.Contains(t, logged, "outcome=already_stopped")
			assert.Contains(t, logged, "chromium "+state+" Not started")
			assert.Contains(t, logged, "elapsed_ms=")
		})
	}
}

func TestStopChromium_XMLRPCNotRunningWhileStoppingWaitsForStopped(t *testing.T) {
	var statusCalls atomic.Int32
	_, calls := startFakeSupervisorSocket(t, func(body string) (int, string) {
		switch {
		case strings.Contains(body, "supervisor.stopProcess"):
			return http.StatusOK, xmlFaultResp(supervisorFaultNotRunning, "NOT_RUNNING: chromium")
		case strings.Contains(body, "supervisor.getProcessInfo"):
			if statusCalls.Add(1) <= 2 {
				return http.StatusOK, xmlProcessInfoResp("STOPPING", "stopping now")
			}
			return http.StatusOK, xmlProcessInfoResp("STOPPED", "Dec 18 07:05 PM")
		default:
			t.Errorf("unexpected RPC call: %s", body)
			return http.StatusInternalServerError, ""
		}
	})

	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, nil))
	ctx := logger.AddToContext(context.Background(), log)

	svc := &ApiService{}
	require.NoError(t, svc.stopChromium(ctx))
	require.GreaterOrEqual(t, len(*calls), 3)

	logged := logBuf.String()
	assert.Contains(t, logged, "chromium stopped")
	assert.Contains(t, logged, "outcome=stopping_then_stopped")
	assert.Contains(t, logged, "chromium STOPPED Dec 18 07:05 PM")
}

func TestStopChromium_XMLRPCFaultFallsBackToStatus(t *testing.T) {
	_, calls := startFakeSupervisorSocket(t, func(body string) (int, string) {
		switch {
		case strings.Contains(body, "supervisor.stopProcess"):
			return http.StatusOK, xmlFaultResp(50, "FAILED: chromium")
		case strings.Contains(body, "supervisor.getProcessInfo"):
			return http.StatusOK, xmlProcessInfoResp("STOPPED", "Dec 18 07:00 PM")
		default:
			return http.StatusInternalServerError, ""
		}
	})

	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, nil))
	ctx := logger.AddToContext(context.Background(), log)

	svc := &ApiService{}
	require.NoError(t, svc.stopChromium(ctx))
	require.Len(t, *calls, 2)
	assert.Contains(t, logBuf.String(), "outcome=already_stopped")
}

func TestChromiumServiceStartAndStatus_XMLRPC(t *testing.T) {
	t.Run("start succeeds with wait=false", func(t *testing.T) {
		_, calls := startFakeSupervisorSocket(t, func(body string) (int, string) {
			assert.Contains(t, body, "supervisor.startProcess")
			assert.Contains(t, body, "<string>chromium</string>")
			assert.Contains(t, body, "<boolean>0</boolean>")
			return http.StatusOK, xmlBoolResp(true)
		})
		out, err := chromiumServiceStart(context.Background())
		require.NoError(t, err)
		assert.Contains(t, string(out), "started")
		assert.Len(t, *calls, 1)
	})

	t.Run("start handles ALREADY_STARTED fault", func(t *testing.T) {
		startFakeSupervisorSocket(t, func(body string) (int, string) {
			return http.StatusOK, xmlFaultResp(supervisorFaultAlreadyStarted, "ALREADY_STARTED: chromium")
		})
		out, err := chromiumServiceStart(context.Background())
		require.NoError(t, err)
		assert.Contains(t, string(out), "ALREADY_STARTED")
	})

	t.Run("start returns error on other fault", func(t *testing.T) {
		startFakeSupervisorSocket(t, func(body string) (int, string) {
			return http.StatusOK, xmlFaultResp(50, "SPAWN_ERROR: chromium")
		})
		_, err := chromiumServiceStart(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "SPAWN_ERROR")
	})

	t.Run("status parses statename and description", func(t *testing.T) {
		startFakeSupervisorSocket(t, func(body string) (int, string) {
			assert.Contains(t, body, "supervisor.getProcessInfo")
			return http.StatusOK, xmlProcessInfoResp("RUNNING", "pid 42, uptime 0:01:02")
		})
		status, line, err := chromiumServiceStatus(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "RUNNING", status)
		assert.Equal(t, "chromium RUNNING pid 42, uptime 0:01:02", line)
	})
}

func TestChromiumService_FallsBackToSupervisorctlWhenSocketAbsent(t *testing.T) {
	prev := supervisorSocketPath
	supervisorSocketPath = filepath.Join(t.TempDir(), "missing.sock")
	t.Cleanup(func() { supervisorSocketPath = prev })

	binDir := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "calls.log")
	script := "#!/bin/sh\necho \"$@\" >> " + logFile + "\ncase \"$*\" in *status*) echo \"chromium STOPPED\" ;; esac\nexit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "supervisorctl"), []byte(script), 0o755))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, confirmed, err := chromiumServiceStop(context.Background())
	require.NoError(t, err)
	assert.False(t, confirmed)

	status, line, err := chromiumServiceStatus(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "STOPPED", status)
	assert.Equal(t, "chromium STOPPED", line)

	_, err = chromiumServiceStart(context.Background())
	require.NoError(t, err)

	raw, err := os.ReadFile(logFile)
	require.NoError(t, err)
	logged := string(raw)
	assert.Contains(t, logged, "stop chromium")
	assert.Contains(t, logged, "status chromium")
	assert.Contains(t, logged, "start chromium")
}
