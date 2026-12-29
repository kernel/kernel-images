package api

import (
	"bufio"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	oapi "github.com/kernel/kernel-images/server/lib/oapi"
)

func TestLogsStream_PathFollow(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc := &ApiService{}

	// create temp log file
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "app.log")
	if err := os.WriteFile(logPath, []byte("initial\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	// start streaming with follow=true from end of file
	follow := true
	resp, err := svc.LogsStream(ctx, oapi.LogsStreamRequestObject{Params: oapi.LogsStreamParams{Source: "path", Follow: &follow, Path: &logPath}})
	if err != nil {
		t.Fatalf("LogsStream error: %v", err)
	}
	r200, ok := resp.(oapi.LogsStream200TexteventStreamResponse)
	if !ok {
		t.Fatalf("unexpected response type: %T", resp)
	}

	// write another line after starting
	go func() {
		time.Sleep(100 * time.Millisecond)
		f, _ := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
		defer f.Close()
		_, _ = f.WriteString("hello world\n")
	}()

	reader := bufio.NewReader(r200.Body)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for SSE line")
		}
		line, err := reader.ReadString('\n')
		if err != nil {
			continue
		}
		if strings.HasPrefix(line, "data: ") {
			payload := strings.TrimPrefix(line, "data: ")
			if strings.Contains(payload, "hello world") {
				break
			}
		}
	}
}

func TestLogsStream_NoFollowEnds(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	svc := &ApiService{}
	follow := false
	for name, tc := range map[string]struct {
		content string
		want    []string
	}{
		"trailing newline":    {"one\ntwo\n", []string{"one", "two"}},
		"no trailing newline": {"one\ntwo", []string{"one", "two"}},
		"empty file":          {"", nil},
	} {
		logPath := filepath.Join(t.TempDir(), "app.log")
		if err := os.WriteFile(logPath, []byte(tc.content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		resp, err := svc.LogsStream(ctx, oapi.LogsStreamRequestObject{Params: oapi.LogsStreamParams{Source: "path", Follow: &follow, Path: &logPath}})
		if err != nil {
			t.Fatalf("LogsStream error: %v", err)
		}
		body, err := io.ReadAll(resp.(oapi.LogsStream200TexteventStreamResponse).Body)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if ctx.Err() != nil {
			t.Fatalf("%s: stream was still open after 5s", name)
		}
		if got := strings.Count(string(body), "data: "); got != len(tc.want) {
			t.Fatalf("%s: got %d events, want %d: %q", name, got, len(tc.want), body)
		}
		for _, line := range tc.want {
			if !strings.Contains(string(body), `"message":"`+line+`"`) {
				t.Fatalf("%s: missing line %q in %q", name, line, body)
			}
		}
	}
}
