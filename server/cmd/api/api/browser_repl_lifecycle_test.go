package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/kernel/kernel-images/server/lib/oapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBrowserReplValidation(t *testing.T) {
	svc := newBrowserReplSvc(t)

	resp, err := svc.ExecuteBrowserRepl(context.Background(), oapi.ExecuteBrowserReplRequestObject{Body: nil})
	require.NoError(t, err)
	require.IsType(t, oapi.ExecuteBrowserRepl400JSONResponse{}, resp)

	empty := ""
	resp, err = svc.ExecuteBrowserRepl(context.Background(), oapi.ExecuteBrowserReplRequestObject{
		Body: &oapi.ExecuteBrowserReplJSONRequestBody{Code: empty},
	})
	require.NoError(t, err)
	require.IsType(t, oapi.ExecuteBrowserRepl400JSONResponse{}, resp)

	require.Nil(t, svc.browserRepl.child)
}

func TestBrowserReplPersistenceAndStableID(t *testing.T) {
	svc := newBrowserReplSvc(t)
	r := requireExec(t, svc, "var counter = 40; repl.write(JSON.stringify(counter + 2))", float64(42))
	require.NotEmpty(t, r.ReplId)
	require.Equal(t, r.ReplId, requireExec(t, svc, "repl.write(JSON.stringify(counter))", float64(40)).ReplId)
	requireExec(t, svc, "const added = await Promise.resolve(5); repl.write(JSON.stringify(added))", float64(5))
	requireExec(t, svc, "repl.write(JSON.stringify(added + counter))", float64(45))
	requireExec(t, svc, `const { readFileSync } = await import("fs"); repl.write(JSON.stringify(typeof readFileSync))`, "function")
	requireExec(t, svc, "repl.write(JSON.stringify(repl.id))", r.ReplId)
}

func TestBrowserReplReset(t *testing.T) {
	svc := newBrowserReplSvc(t)

	r1 := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: "var ephemeral = 1; ephemeral"})
	require.True(t, r1.Success)
	oldID := r1.ReplId
	oldPid := browserReplTestChild(t, svc).cmd.Process.Pid

	reset := true
	r2 := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: "", Reset: &reset})
	require.True(t, r2.Success)
	require.NotEmpty(t, r2.ReplId)
	require.NotEqual(t, oldID, r2.ReplId, "reset must generate a new CUID2")
	require.False(t, processAlive(oldPid), "reset must kill the previous REPL process")

	r3 := requireExec(t, svc, `repl.write(JSON.stringify(typeof ephemeral))`, "undefined")
	require.Equal(t, r2.ReplId, r3.ReplId)
}

func TestBrowserReplErrorKeepsREPL(t *testing.T) {
	svc := newBrowserReplSvc(t)
	failed := requireExecError(t, svc, "var survives = true; throw new Error('boom')", "boom")
	require.True(t, failed.ReplTerminated == nil || !*failed.ReplTerminated)
	require.Equal(t, failed.ReplId, requireExec(t, svc, "repl.write(JSON.stringify(survives))", true).ReplId)
}

func TestBrowserReplTimeoutTerminates(t *testing.T) {
	svc := newBrowserReplSvc(t)

	r1 := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: "1"})
	require.True(t, r1.Success)
	oldID := r1.ReplId
	oldPid := browserReplTestChild(t, svc).cmd.Process.Pid

	timeoutSec := 1
	start := time.Now()
	r2 := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{
		Code:       "while (true) {}",
		TimeoutSec: &timeoutSec,
	})
	elapsed := time.Since(start)

	require.False(t, r2.Success)
	require.Equal(t, oldID, r2.ReplId, "a timeout response carries the terminated REPL's ID")
	require.NotNil(t, r2.ReplTerminated)
	require.True(t, *r2.ReplTerminated)
	require.NotNil(t, r2.Error)
	require.Contains(t, *r2.Error, "execution timed out after 1000ms")
	require.Less(t, elapsed, 10*time.Second, "the parent must kill an uninterruptible loop promptly")
	require.False(t, processAlive(oldPid), "timeout must kill the REPL process")

	require.Nil(t, svc.browserRepl.child)

	r3 := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: "'fresh'"})
	require.True(t, r3.Success)
	require.NotEqual(t, oldID, r3.ReplId, "the next request lazily starts a fresh REPL")
}

func TestBrowserReplInterruptibleTimeoutTerminates(t *testing.T) {
	svc := newBrowserReplSvc(t)

	r1 := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: "1"})
	require.True(t, r1.Success)
	oldID := r1.ReplId
	oldPid := browserReplTestChild(t, svc).cmd.Process.Pid

	timeoutSec := 1
	start := time.Now()
	r2 := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{
		Code:       `setTimeout(() => repl.write("LEAKED-LATE-OUTPUT"), 2000); await new Promise(() => {})`,
		TimeoutSec: &timeoutSec,
	})
	elapsed := time.Since(start)

	require.False(t, r2.Success)
	require.NotNil(t, r2.Error)
	require.Contains(t, *r2.Error, "timed out")
	require.Equal(t, oldID, r2.ReplId, "a timeout response carries the terminated REPL's ID")
	require.NotNil(t, r2.ReplTerminated)
	require.True(t, *r2.ReplTerminated, "an interruptible timeout is still destructive")
	require.Less(t, elapsed, 15*time.Second, "a daemon-side timeout must answer promptly")
	require.False(t, processAlive(oldPid), "timeout must kill the REPL process")
	require.Nil(t, svc.browserRepl.child, "no replacement starts until the next request")

	time.Sleep(2500 * time.Millisecond)
	r3 := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: "'fresh'"})
	require.True(t, r3.Success)
	require.NotEqual(t, oldID, r3.ReplId, "the next request lazily starts a fresh REPL")
	if r3.Content != nil {
		for _, item := range *r3.Content {
			if txt, err := item.AsBrowserReplTextContent(); err == nil {
				require.NotContains(t, txt.Text, "LEAKED-LATE-OUTPUT",
					"output from a terminated execution must not leak into a later execution")
			}
		}
	}
}

func TestBrowserReplCrashRecovery(t *testing.T) {
	svc := newBrowserReplSvc(t)

	r1 := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: "var before = 1"})
	require.True(t, r1.Success)

	child := browserReplTestChild(t, svc)
	require.NoError(t, child.cmd.Process.Kill())
	deadline := time.Now().Add(5 * time.Second)
	for processAlive(child.cmd.Process.Pid) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}

	r2 := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: "'recovered'"})
	require.True(t, r2.Success, "error: %v", r2.Error)
	require.NotEqual(t, r1.ReplId, r2.ReplId, "crash recovery must use a new CUID2")
}

func TestBrowserReplShutdownKillsChild(t *testing.T) {
	svc := newBrowserReplSvc(t)

	r1 := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: "1"})
	require.True(t, r1.Success)
	pid := browserReplTestChild(t, svc).cmd.Process.Pid
	require.True(t, processAlive(pid))

	require.NoError(t, svc.Shutdown(context.Background()))

	deadline := time.Now().Add(5 * time.Second)
	for processAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	require.False(t, processAlive(pid), "API shutdown must kill the REPL child")
	require.Nil(t, svc.browserRepl.child)
}

func TestBrowserReplSerializesConcurrentRequests(t *testing.T) {
	svc := newBrowserReplSvc(t)

	r1 := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: "globalThis.seq = []; 1"})
	require.True(t, r1.Success)

	const n = 8
	results := make([]float64, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := svc.ExecuteBrowserRepl(context.Background(), oapi.ExecuteBrowserReplRequestObject{
				Body: &oapi.ExecuteBrowserReplJSONRequestBody{Code: "var concurrentValue = seq.push(seq.length) - 1; repl.write(JSON.stringify(concurrentValue))"},
			})
			assert.NoError(t, err)
			if typed, ok := resp.(oapi.ExecuteBrowserRepl200JSONResponse); ok && typed.Success && typed.Content != nil {
				text, textErr := (*typed.Content)[0].AsBrowserReplTextContent()
				assert.NoError(t, textErr)
				var v float64
				assert.NoError(t, json.Unmarshal([]byte(text.Text), &v))
				results[int(v)] = v
			}
		}()
	}
	wg.Wait()

	seen := map[int]bool{}
	for _, v := range results {
		seen[int(v)] = true
	}
	require.Len(t, seen, n, "expected %d distinct sequential values, got %v", n, results)
	for i := 0; i < n; i++ {
		require.True(t, seen[i], "missing sequence value %d in %v", i, results)
	}
}

func TestBrowserReplCancelledWhileQueuedDoesNotExecute(t *testing.T) {
	svc := newBrowserReplSvc(t)
	initial := requireExec(t, svc, `var cancelledDispatch = 0`, nil)

	firstDone := make(chan error, 1)
	go func() {
		_, err := svc.ExecuteBrowserRepl(context.Background(), oapi.ExecuteBrowserReplRequestObject{
			Body: &oapi.ExecuteBrowserReplJSONRequestBody{Code: `await new Promise(resolve => setTimeout(resolve, 500))`},
		})
		firstDone <- err
	}()
	require.Eventually(t, func() bool { return browserReplBusy(svc) }, time.Second, 10*time.Millisecond, "first execution never acquired admission")

	queuedCtx, cancel := context.WithCancel(context.Background())
	queuedDone := make(chan error, 1)
	go func() {
		_, err := svc.ExecuteBrowserRepl(queuedCtx, oapi.ExecuteBrowserReplRequestObject{
			Body: &oapi.ExecuteBrowserReplJSONRequestBody{Code: `cancelledDispatch = 1`},
		})
		queuedDone <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case err := <-queuedDone:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("cancelled queued request did not return promptly")
	}
	require.NoError(t, <-firstDone)
	checked := requireExec(t, svc, `repl.write(JSON.stringify(cancelledDispatch))`, float64(0))
	require.Equal(t, initial.ReplId, checked.ReplId, "queued cancellation must preserve healthy REPL state")
}

func TestBrowserReplResetKillsTermIgnoringDescendant(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process-group lifecycle is only enforced on Linux")
	}
	svc := newBrowserReplSvc(t)
	r := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: `
		var childProcess = await import("node:child_process");
		var stubbornChild = childProcess.spawn(process.execPath, ["-e", "process.on('SIGTERM', () => {}); setInterval(() => {}, 1000)"], {stdio: "ignore"});
		repl.write(JSON.stringify(stubbornChild.pid));
	`})
	require.True(t, r.Success, "error: %v", r.Error)
	pid := int(requireJSONWrite(t, r).(float64))
	require.True(t, processAlive(pid))

	reset := true
	fresh := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Reset: &reset})
	require.True(t, fresh.Success, "error: %v", fresh.Error)
	require.Eventually(t, func() bool { return !processAlive(pid) }, 3*time.Second, 20*time.Millisecond,
		"reset must kill descendants after the Node group leader exits")
}

func TestBrowserReplIdleCrashKillsDescendantsOnReplacement(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process-group lifecycle is only enforced on Linux")
	}
	svc := newBrowserReplSvc(t)
	r := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: `
		var childProcess = await import("node:child_process");
		var idleCrashChild = childProcess.spawn(process.execPath, ["-e", "setInterval(() => {}, 1000)"], {stdio: "ignore"});
		repl.write(JSON.stringify(idleCrashChild.pid));
	`})
	require.True(t, r.Success, "error: %v", r.Error)
	pid := int(requireJSONWrite(t, r).(float64))

	child := browserReplTestChild(t, svc)
	require.NotNil(t, child)
	require.NoError(t, child.cmd.Process.Kill())
	require.Eventually(t, func() bool { return !processAlive(child.cmd.Process.Pid) }, 3*time.Second, 20*time.Millisecond)

	fresh := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: `repl.write("fresh")`})
	require.True(t, fresh.Success, "error: %v", fresh.Error)
	require.NotEqual(t, r.ReplId, fresh.ReplId)
	require.Eventually(t, func() bool { return !processAlive(pid) }, 3*time.Second, 20*time.Millisecond,
		"replacing an unexpectedly exited REPL must kill its remaining process group")
}

func TestBrowserReplShutdownObservesDeadlineDuringExecution(t *testing.T) {
	svc := newBrowserReplSvc(t)
	executionDone := make(chan error, 1)
	go func() {
		_, err := svc.ExecuteBrowserRepl(context.Background(), oapi.ExecuteBrowserReplRequestObject{
			Body: &oapi.ExecuteBrowserReplJSONRequestBody{Code: `await new Promise(() => {})`},
		})
		executionDone <- err
	}()
	require.Eventually(t, func() bool { return browserReplBusy(svc) }, time.Second, 10*time.Millisecond, "execution never acquired admission")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	err := svc.Shutdown(shutdownCtx)
	require.Less(t, time.Since(start), 2*time.Second, "shutdown must not wait for the cell timeout")
	require.True(t, err == nil || errors.Is(err, context.DeadlineExceeded), "unexpected shutdown error: %v", err)

	select {
	case <-executionDone:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled execution did not unwind")
	}
	_, err = svc.ExecuteBrowserRepl(context.Background(), oapi.ExecuteBrowserReplRequestObject{
		Body: &oapi.ExecuteBrowserReplJSONRequestBody{Code: `repl.write("must not run")`},
	})
	require.ErrorIs(t, err, errBrowserReplShuttingDown, "shutdown must permanently stop admission")
}

func TestBrowserReplContentOrdering(t *testing.T) {
	svc := newBrowserReplSvc(t)

	code := `
		repl.write("a");
		console.log("b", 1);
		console.error("c");
		repl.write({ k: 1 });
		const png = Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==", "base64");
		await repl.emitImage(png);
		repl.write("after");
	`
	r := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: code})
	require.True(t, r.Success, "error: %v", r.Error)
	require.NotNil(t, r.Content)
	require.Len(t, *r.Content, 6)

	textAt := func(i int) oapi.BrowserReplTextContent {
		t.Helper()
		v, err := (*r.Content)[i].AsBrowserReplTextContent()
		require.NoError(t, err, "content item %d should be text", i)
		return v
	}

	require.Equal(t, "write", string(textAt(0).Channel))
	require.Equal(t, "a", textAt(0).Text)
	require.Equal(t, "stdout", string(textAt(1).Channel))
	require.Equal(t, "b 1", textAt(1).Text)
	require.Equal(t, "stderr", string(textAt(2).Channel))
	require.Equal(t, "c", textAt(2).Text)
	require.Equal(t, "write", string(textAt(3).Channel))
	require.Equal(t, "{ k: 1 }", textAt(3).Text)

	img, err := (*r.Content)[4].AsBrowserReplImageContent()
	require.NoError(t, err, "content item 4 should be an image")
	require.Equal(t, "image/png", img.MimeType)
	require.NotEmpty(t, img.DataB64)

	require.Equal(t, "write", string(textAt(5).Channel))
	require.Equal(t, "after", textAt(5).Text)
}

func TestBrowserReplImageValidation(t *testing.T) {
	svc := newBrowserReplSvc(t)

	r := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{
		Code: `await repl.emitImage("data:text/html;base64,PGI+eDwvYj4=")`,
	})
	require.False(t, r.Success)
	require.Contains(t, *r.Error, "image/*")

	r = executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{
		Code: `await repl.emitImage(Buffer.from("not an image at all"))`,
	})
	require.False(t, r.Success)
	require.Contains(t, *r.Error, "unrecognized image data")

	r = executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{
		Code: `await repl.emitImage({bytes: Buffer.from([137,80,78,71,0,0,0,0,0]), mimeType: "image/" + "x".repeat(1000)})`,
	})
	require.False(t, r.Success)
	require.Contains(t, *r.Error, "MIME type must be")

	r = executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{
		Code: fmt.Sprintf(`
			const png = Buffer.from(%q, "base64");
			const u8 = new Uint8Array(png);                       // context-realm Uint8Array
			await repl.emitImage(u8);                             // direct Uint8Array
			await repl.emitImage(u8.buffer);                      // direct ArrayBuffer (context realm)
			await repl.emitImage(new DataView(u8.buffer));        // DataView
			await repl.emitImage({ bytes: new Uint8Array(png) }); // bytes form
			await repl.emitImage({ bytes: u8.buffer, mimeType: "image/png" });
		`, fakeCDPTinyPNG),
	})
	require.True(t, r.Success, "error: %v", r.Error)
	require.NotNil(t, r.Content)
	imageCount := 0
	for _, item := range *r.Content {
		if img, err := item.AsBrowserReplImageContent(); err == nil && img.Type == "image" {
			imageCount++
			require.Equal(t, "image/png", img.MimeType)
		}
	}
	require.Equal(t, 5, imageCount, "every documented ImageInput form must emit an image")

	r = executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: "'alive'"})
	require.True(t, r.Success)
}

func TestBrowserReplTruncation(t *testing.T) {
	svc := newBrowserReplSvc(t)

	r := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{
		Code: `repl.write("x".repeat(400 * 1024)); "ok"`,
	})
	require.True(t, r.Success)
	require.NotNil(t, r.ContentTruncated)
	require.True(t, *r.ContentTruncated)
	require.NotNil(t, r.Content)
	v, err := (*r.Content)[0].AsBrowserReplTextContent()
	require.NoError(t, err)
	require.LessOrEqual(t, len(v.Text), 256*1024)

}

func TestBrowserReplImageSizeLimits(t *testing.T) {
	svc := newBrowserReplSvc(t)

	const pngHeader = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

	r := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{
		Code: fmt.Sprintf(`const big = Buffer.concat([Buffer.from("%s", "base64"), Buffer.alloc(9 * 1024 * 1024)]); await repl.emitImage(big)`, pngHeader),
	})
	require.False(t, r.Success)
	require.NotNil(t, r.Error)
	require.Contains(t, *r.Error, "per-image limit")

	r = executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{
		Code: fmt.Sprintf(`
			const mk = () => Buffer.concat([Buffer.from("%s", "base64"), Buffer.alloc(6 * 1024 * 1024)]);
			await repl.emitImage(mk());
			await repl.emitImage(mk());
			await repl.emitImage(mk());
			"done"
		`, pngHeader),
	})
	require.True(t, r.Success, "error: %v", r.Error)
	require.NotNil(t, r.ContentTruncated)
	require.True(t, *r.ContentTruncated)
	require.NotNil(t, r.Content)
	images := 0
	sawDropNote := false
	for _, item := range *r.Content {
		if img, err := item.AsBrowserReplImageContent(); err == nil && img.Type == "image" {
			images++
		}
		if txt, err := item.AsBrowserReplTextContent(); err == nil && strings.Contains(txt.Text, "aggregate response image limit") {
			sawDropNote = true
		}
	}
	require.Equal(t, 2, images, "the third 6 MiB image exceeds the 16 MiB aggregate limit")
	require.True(t, sawDropNote, "a stderr note records the dropped image")
}

func TestBrowserReplRequestWireLimitIsNonDestructive(t *testing.T) {
	svc := newBrowserReplSvc(t)

	initial := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: "repl.id"})
	require.True(t, initial.Success, "initial request failed: %v", initial.Error)

	maxBodyCode := strings.Repeat("a", maxBrowserReplBodyBytes-64)
	body, err := json.Marshal(oapi.ExecuteBrowserReplJSONRequestBody{Code: maxBodyCode})
	require.NoError(t, err)
	require.LessOrEqual(t, len(body), maxBrowserReplBodyBytes)
	resp, err := svc.ExecuteBrowserRepl(context.Background(), oapi.ExecuteBrowserReplRequestObject{
		Body: &oapi.ExecuteBrowserReplJSONRequestBody{Code: maxBodyCode},
	})
	require.NoError(t, err)
	badRequest, ok := resp.(oapi.ExecuteBrowserRepl400JSONResponse)
	require.True(t, ok, "expected a clean 400, got %T", resp)
	require.Contains(t, badRequest.Message, "code too large")

	stillAlive := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: "repl.id"})
	require.True(t, stillAlive.Success, "REPL did not survive oversized request: %v", stillAlive.Error)
	require.Equal(t, initial.ReplId, stillAlive.ReplId)

	htmlCode := `"` + strings.Repeat("<", 1_300_000) + `"`
	htmlBody := []byte(`{"code":` + strconv.Quote(htmlCode) + `}`)
	require.LessOrEqual(t, len(htmlBody), maxBrowserReplBodyBytes)
	prepared, err := prepareBrowserReplRequest(htmlCode, 60*time.Second)
	require.NoError(t, err)
	require.LessOrEqual(t, len(prepared.bytes)-1, maxBrowserReplRequestLineBytes)
	htmlResult := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: htmlCode})
	require.True(t, htmlResult.Success, "HTML-heavy request failed: %v", htmlResult.Error)
	require.Equal(t, initial.ReplId, htmlResult.ReplId)

	oversizedHTMLCode := strings.Repeat("<", maxBrowserReplBodyBytes-64)
	rawHTMLBody := []byte(`{"code":"` + oversizedHTMLCode + `"}`)
	require.LessOrEqual(t, len(rawHTMLBody), maxBrowserReplBodyBytes)
	resp, err = svc.ExecuteBrowserRepl(context.Background(), oapi.ExecuteBrowserReplRequestObject{
		Body: &oapi.ExecuteBrowserReplJSONRequestBody{Code: oversizedHTMLCode},
	})
	require.NoError(t, err)
	badRequest, ok = resp.(oapi.ExecuteBrowserRepl400JSONResponse)
	require.True(t, ok, "expected a clean HTML-heavy 400, got %T", resp)
	require.Contains(t, badRequest.Message, "code too large")
	stillAlive = executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: "repl.id"})
	require.True(t, stillAlive.Success, "REPL did not survive HTML-heavy request: %v", stillAlive.Error)
	require.Equal(t, initial.ReplId, stillAlive.ReplId)
}

func TestBrowserReplTimeoutSecValidation(t *testing.T) {
	svc := newBrowserReplSvc(t)

	for _, v := range []int{-5, 0, 301, 100000} {
		resp, err := svc.ExecuteBrowserRepl(context.Background(), oapi.ExecuteBrowserReplRequestObject{
			Body: &oapi.ExecuteBrowserReplJSONRequestBody{Code: "1", TimeoutSec: &v},
		})
		require.NoError(t, err)
		require.IsType(t, oapi.ExecuteBrowserRepl400JSONResponse{}, resp, "timeout_sec=%d must be rejected", v)
	}
	require.Nil(t, svc.browserRepl.child, "invalid requests must not start a REPL")

	for _, v := range []int{1, 300} {
		r := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Code: "1", TimeoutSec: &v})
		require.True(t, r.Success, "timeout_sec=%d must be accepted: %v", v, r.Error)
	}
}

type fakeCDPTarget struct {
	ID    string
	Type  string
	Title string
	URL   string
}

type fakeCDPServer struct {
	t *testing.T

	mu           sync.Mutex
	targets      []fakeCDPTarget
	nextSeq      int
	conns        map[*websocket.Conn]struct{}
	queuedEvents []map[string]any

	lastKeyEvent map[string]any

	frozen                          atomic.Bool
	hangSession                     atomic.Bool
	failNextAttach                  atomic.Int32
	closeNextConnsAfterFirstCommand atomic.Int32
	dropNextCreateTargetResponse    atomic.Bool
	dropNextNavigateResponse        atomic.Bool
	totalConns                      atomic.Int32
	attachCount                     atomic.Int32
	detachCount                     atomic.Int32

	rendererHrefs      map[string]string
	rendererLoaderIDs  map[string]string
	pendingHrefPolls   map[string]int
	pendingLoaderIDs   map[string]string
	delayCommit        atomic.Bool
	hangMouseWheel     atomic.Bool
	sawScrollBy        atomic.Bool
	swallowNextWheel   bool
	delayedWheelMs     atomic.Int64
	activatedTargets   []string
	scrollY            int64
	maxScrollY         int64
	wheelDispatchCount int
	screenshotData     string

	http *httptest.Server
}

const fakeCDPTinyPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

func newFakeCDPServer(t *testing.T) *fakeCDPServer {
	t.Helper()
	f := &fakeCDPServer{
		t:                 t,
		conns:             map[*websocket.Conn]struct{}{},
		rendererHrefs:     map[string]string{"target-page-1": "https://example.com/"},
		rendererLoaderIDs: map[string]string{"target-page-1": "loader-initial"},
		pendingHrefPolls:  map[string]int{},
		pendingLoaderIDs:  map[string]string{},
		screenshotData:    fakeCDPTinyPNG,
		targets: []fakeCDPTarget{
			{ID: "target-page-1", Type: "page", Title: "Example Domain", URL: "https://example.com/"},
			{ID: "target-internal-1", Type: "page", Title: "New Tab", URL: "chrome://newtab/"},
			{ID: "target-frame-1", Type: "iframe", Title: "Frame", URL: "https://frame.example.com/widget"},
		},
	}
	f.http = httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(f.http.Close)
	return f
}

func (f *fakeCDPServer) wsURL() string {
	return "ws" + strings.TrimPrefix(f.http.URL, "http") + "/devtools/browser/fake"
}

func (f *fakeCDPServer) Restart() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for conn := range f.conns {
		_ = conn.Close(websocket.StatusGoingAway, "chromium restart")
	}
}

func (f *fakeCDPServer) connCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.conns)
}

func (f *fakeCDPServer) lastKeyEventParams() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastKeyEvent
}

func (f *fakeCDPServer) handler(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	f.totalConns.Add(1)
	f.mu.Lock()
	f.conns[conn] = struct{}{}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		delete(f.conns, conn)
		f.mu.Unlock()
		conn.CloseNow()
	}()

	ctx := r.Context()
	for {
		_, msg, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var req struct {
			ID        int             `json:"id"`
			Method    string          `json:"method"`
			Params    json.RawMessage `json:"params"`
			SessionID string          `json:"sessionId"`
		}
		if err := json.Unmarshal(msg, &req); err != nil || req.ID == 0 {
			continue
		}
		if f.closeNextConnsAfterFirstCommand.Load() > 0 {
			f.closeNextConnsAfterFirstCommand.Add(-1)
			return
		}
		if req.SessionID != "" && f.hangSession.Load() {
			continue
		}
		if req.Method == "Input.dispatchMouseEvent" && f.hangMouseWheel.Load() &&
			strings.Contains(string(req.Params), "mouseWheel") {
			continue
		}
		result, events, dispatchErr := f.dispatch(req.Method, req.Params, req.SessionID)
		if req.Method == "Target.createTarget" && f.dropNextCreateTargetResponse.CompareAndSwap(true, false) {
			return
		}
		if req.Method == "Page.navigate" && f.dropNextNavigateResponse.CompareAndSwap(true, false) {
			return
		}
		var resp map[string]any
		if dispatchErr != nil {
			resp = map[string]any{"id": req.ID, "error": map[string]any{"code": -32601, "message": dispatchErr.Error()}}
		} else {
			resp = map[string]any{"id": req.ID, "result": result}
		}
		data, _ := json.Marshal(resp)
		if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
			return
		}
		for _, ev := range events {
			data, _ := json.Marshal(ev)
			if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
				return
			}
		}
		for _, ev := range f.takeQueuedEvents() {
			data, _ := json.Marshal(ev)
			if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
				return
			}
		}
	}
}

func (f *fakeCDPServer) queueEvent(ev map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queuedEvents = append(f.queuedEvents, ev)
}

func (f *fakeCDPServer) takeQueuedEvents() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	evs := f.queuedEvents
	f.queuedEvents = nil
	return evs
}

// fakeHelperGlobalObjectID is the object ID of every helper world's global.
const fakeHelperGlobalObjectID = "helper-global"

func (f *fakeCDPServer) dispatch(method string, params json.RawMessage, sessionID string) (any, []map[string]any, error) {
	switch method {
	case "Target.getTargets":
		f.mu.Lock()
		defer f.mu.Unlock()
		infos := make([]map[string]any, 0, len(f.targets))
		for _, tgt := range f.targets {
			infos = append(infos, map[string]any{
				"targetId": tgt.ID,
				"type":     tgt.Type,
				"title":    tgt.Title,
				"url":      tgt.URL,
				"attached": true,
			})
		}
		return map[string]any{"targetInfos": infos}, nil, nil
	case "Target.attachToTarget":
		f.attachCount.Add(1)
		var p struct {
			TargetID string `json:"targetId"`
		}
		_ = json.Unmarshal(params, &p)
		if f.failNextAttach.Load() > 0 {
			f.failNextAttach.Add(-1)
			return nil, nil, fmt.Errorf("No target with given id found")
		}
		sid := "session-" + p.TargetID
		ev := map[string]any{
			"method":    "Page.loadEventFired",
			"params":    map[string]any{"timestamp": 1},
			"sessionId": sid,
		}
		return map[string]any{"sessionId": sid}, []map[string]any{ev}, nil
	case "Target.detachFromTarget":
		f.detachCount.Add(1)
		return map[string]any{}, nil, nil
	case "Target.activateTarget":
		var p struct {
			TargetID string `json:"targetId"`
		}
		_ = json.Unmarshal(params, &p)
		f.mu.Lock()
		f.activatedTargets = append(f.activatedTargets, p.TargetID)
		f.mu.Unlock()
		return map[string]any{}, nil, nil
	case "Target.createTarget":
		var p struct {
			URL string `json:"url"`
		}
		_ = json.Unmarshal(params, &p)
		if p.URL == "" {
			p.URL = "about:blank"
		}
		f.mu.Lock()
		f.nextSeq++
		id := fmt.Sprintf("target-created-%d", f.nextSeq)
		f.targets = append(f.targets, fakeCDPTarget{ID: id, Type: "page", Title: p.URL, URL: p.URL})
		if f.delayCommit.Load() {
			f.rendererHrefs[id] = "about:blank"
			f.rendererLoaderIDs[id] = "loader-initial"
			f.pendingHrefPolls[id] = 3
		} else {
			f.rendererHrefs[id] = p.URL
			f.rendererLoaderIDs[id] = "loader-initial"
		}
		f.mu.Unlock()
		return map[string]any{"targetId": id}, nil, nil
	case "Target.closeTarget":
		var p struct {
			TargetID string `json:"targetId"`
		}
		_ = json.Unmarshal(params, &p)
		f.mu.Lock()
		for i, tgt := range f.targets {
			if tgt.ID == p.TargetID {
				f.targets = append(f.targets[:i], f.targets[i+1:]...)
				break
			}
		}
		f.mu.Unlock()
		return map[string]any{}, nil, nil
	case "Page.enable", "DOM.enable", "Runtime.enable", "Network.enable":
		return map[string]any{}, nil, nil
	case "Page.createIsolatedWorld":
		return map[string]any{"executionContextId": 1}, nil, nil
	case "Page.addScriptToEvaluateOnNewDocument":
		return map[string]any{"identifier": "script-1"}, nil, nil
	case "Page.removeScriptToEvaluateOnNewDocument":
		return map[string]any{}, nil, nil
	case "Page.getFrameTree":
		targetID := strings.TrimPrefix(sessionID, "session-")
		f.mu.Lock()
		if remaining, ok := f.pendingHrefPolls[targetID]; ok {
			if remaining > 1 {
				f.pendingHrefPolls[targetID] = remaining - 1
			} else {
				delete(f.pendingHrefPolls, targetID)
				for _, tgt := range f.targets {
					if tgt.ID == targetID {
						f.rendererHrefs[targetID] = tgt.URL
						break
					}
				}
				if loaderID, exists := f.pendingLoaderIDs[targetID]; exists {
					f.rendererLoaderIDs[targetID] = loaderID
					delete(f.pendingLoaderIDs, targetID)
				}
			}
		}
		href := f.rendererHrefs[targetID]
		loaderID := f.rendererLoaderIDs[targetID]
		f.mu.Unlock()
		return map[string]any{"frameTree": map[string]any{"frame": map[string]any{
			"id": "frame-1", "loaderId": loaderID, "url": href,
		}}}, nil, nil
	case "Accessibility.getFullAXTree":
		return map[string]any{"nodes": []any{
			map[string]any{
				"backendDOMNodeId": 77,
				"role":             map[string]any{"value": "button"},
				"name":             map[string]any{"value": "  Search   flights  "},
				"properties":       []any{map[string]any{"name": "disabled", "value": map[string]any{"value": false}}},
			},
			map[string]any{
				"backendDOMNodeId": 78,
				"role":             map[string]any{"value": "textbox"},
				"name":             map[string]any{"value": "Destination"},
				"value":            map[string]any{"value": "SFO"},
			},
			map[string]any{"backendDOMNodeId": 79, "ignored": true},
			map[string]any{"role": map[string]any{"value": "StaticText"}},
		}}, nil, nil
	case "Page.navigate":
		var p struct {
			URL string `json:"url"`
		}
		_ = json.Unmarshal(params, &p)
		if sessionID != "" && p.URL != "" {
			targetID := strings.TrimPrefix(sessionID, "session-")
			f.mu.Lock()
			if f.delayCommit.Load() {
				f.pendingHrefPolls[targetID] = 3
				f.pendingLoaderIDs[targetID] = "loader-1"
			} else {
				f.rendererHrefs[targetID] = p.URL
				f.rendererLoaderIDs[targetID] = "loader-1"
			}
			for i := range f.targets {
				if f.targets[i].ID == targetID {
					f.targets[i].URL = p.URL
					break
				}
			}
			f.mu.Unlock()
		}
		return map[string]any{"frameId": "frame-1", "loaderId": "loader-1"}, nil, nil
	case "Page.getLayoutMetrics":
		return map[string]any{
			"cssLayoutViewport": map[string]any{"clientWidth": 800, "clientHeight": 600},
			"cssContentSize":    map[string]any{"width": 800, "height": 2000},
		}, nil, nil
	case "Page.captureScreenshot":
		f.mu.Lock()
		data := f.screenshotData
		f.mu.Unlock()
		return map[string]any{"data": data}, nil, nil
	case "Input.dispatchMouseEvent", "Input.insertText":
		if method == "Input.dispatchMouseEvent" && strings.Contains(string(params), "mouseWheel") {
			var p struct {
				DeltaY float64 `json:"deltaY"`
			}
			_ = json.Unmarshal(params, &p)
			f.mu.Lock()
			f.wheelDispatchCount++
			swallow := f.swallowNextWheel
			if swallow {
				f.swallowNextWheel = false
			}
			delayMs := f.delayedWheelMs.Load()
			if !swallow && delayMs <= 0 {
				f.scrollY += int64(p.DeltaY)
			}
			f.mu.Unlock()
			if !swallow && delayMs > 0 {
				delta := int64(p.DeltaY)
				time.AfterFunc(time.Duration(delayMs)*time.Millisecond, func() {
					f.mu.Lock()
					f.scrollY += delta
					f.mu.Unlock()
				})
			}
		}
		return map[string]any{}, nil, nil
	case "Input.dispatchKeyEvent":
		var p map[string]any
		_ = json.Unmarshal(params, &p)
		f.mu.Lock()
		f.lastKeyEvent = p
		f.mu.Unlock()
		return map[string]any{}, nil, nil
	case "DOM.getDocument":
		return map[string]any{"root": map[string]any{"nodeId": 1}}, nil, nil
	case "DOM.resolveNode":
		var p struct {
			BackendNodeID int `json:"backendNodeId"`
		}
		_ = json.Unmarshal(params, &p)
		if p.BackendNodeID <= 0 {
			return nil, nil, fmt.Errorf("No node with given id found")
		}
		return map[string]any{"object": map[string]any{"objectId": fmt.Sprintf("backend-node-%d", p.BackendNodeID)}}, nil, nil
	case "DOM.querySelector":
		return map[string]any{"nodeId": 42}, nil, nil
	case "DOM.setFileInputFiles", "Runtime.releaseObject":
		return map[string]any{}, nil, nil
	case "Runtime.callFunctionOn":
		var p struct {
			ObjectID            string `json:"objectId"`
			FunctionDeclaration string `json:"functionDeclaration"`
		}
		_ = json.Unmarshal(params, &p)
		if p.ObjectID == fakeHelperGlobalObjectID {
			// Helper-world evaluations wrap an expression as
			// `function () { return (<expr>\n); }`.
			if f.frozen.Load() {
				return nil, nil, fmt.Errorf("renderer is frozen behind a modal dialog")
			}
			expr, ok := strings.CutPrefix(p.FunctionDeclaration, "function () { return (")
			if !ok {
				return map[string]any{}, nil, nil
			}
			expr, _ = strings.CutSuffix(expr, "\n); }")
			return map[string]any{
				"result": map[string]any{"type": "object", "value": f.evalExpression(expr, sessionID)},
			}, nil, nil
		}
		var value any = true
		switch {
		case strings.Contains(p.FunctionDeclaration, "resolveBackendClickTarget"):
			value = map[string]any{"status": "ready", "x": 30, "y": 40}
		case strings.Contains(p.FunctionDeclaration, "resolveBackendFillTarget"):
			value = map[string]any{"status": "ready"}
		}
		return map[string]any{"result": map[string]any{"type": "object", "value": value}}, nil, nil
	case "Runtime.evaluate":
		if f.frozen.Load() {
			return nil, nil, fmt.Errorf("renderer is frozen behind a modal dialog")
		}
		var p struct {
			Expression string `json:"expression"`
		}
		_ = json.Unmarshal(params, &p)
		// The helper world's lookup returns its global only where its marker
		// is defined; this fake has one world, so it always is.
		if strings.HasPrefix(p.Expression, "(delete this[") {
			return map[string]any{"result": map[string]any{"type": "object", "objectId": fakeHelperGlobalObjectID}}, nil, nil
		}
		return map[string]any{
			"result": map[string]any{"type": "object", "value": f.evalExpression(p.Expression, sessionID)},
		}, nil, nil
	}
	return nil, nil, fmt.Errorf("fake CDP: unhandled method %s", method)
}

func (f *fakeCDPServer) evalExpression(expr string, sessionID string) any {
	switch {
	case expr == "location.href":
		targetID := strings.TrimPrefix(sessionID, "session-")
		f.mu.Lock()
		defer f.mu.Unlock()
		if remaining, ok := f.pendingHrefPolls[targetID]; ok {
			if remaining > 1 {
				f.pendingHrefPolls[targetID] = remaining - 1
				return f.rendererHrefs[targetID]
			}
			delete(f.pendingHrefPolls, targetID)
			url := ""
			for _, tgt := range f.targets {
				if tgt.ID == targetID {
					url = tgt.URL
					break
				}
			}
			f.rendererHrefs[targetID] = url
			if loaderID, exists := f.pendingLoaderIDs[targetID]; exists {
				f.rendererLoaderIDs[targetID] = loaderID
				delete(f.pendingLoaderIDs, targetID)
			}
			return url
		}
		if href, ok := f.rendererHrefs[targetID]; ok {
			return href
		}
		return "about:blank"
	case strings.Contains(expr, "scrollingElement"):
		f.mu.Lock()
		defer f.mu.Unlock()
		return map[string]any{
			"x":    0,
			"y":    f.scrollY,
			"maxX": 0,
			"maxY": f.maxScrollY,
		}
	case strings.Contains(expr, "window.scrollBy"):
		f.sawScrollBy.Store(true)
		return true
	case strings.Contains(expr, "location.href"):
		return map[string]any{
			"url":         "https://example.com/",
			"title":       "Example Domain",
			"viewport":    map[string]any{"width": 800, "height": 600},
			"scroll":      map[string]any{"x": 0, "y": 0},
			"page":        map[string]any{"width": 800, "height": 2000},
			"ready_state": "complete",
		}
	case expr == "document.readyState":
		return "complete"
	case strings.HasPrefix(expr, "(function elementState"):
		return !strings.Contains(expr, `"#never"`)
	case strings.HasPrefix(expr, "(function resolveFillTarget"):
		return map[string]any{"status": "ready"}
	case strings.HasPrefix(expr, "(async function resolveClickTarget"):
		return map[string]any{"status": "ready", "x": 10, "y": 20}
	case strings.HasPrefix(expr, "(function (selector, value)"),
		strings.HasPrefix(expr, "(function (selector, key, opts)"):
		return true
	default:
		return expr
	}
}

func TestBrowserReplIdempotencyKey(t *testing.T) {
	svc := newBrowserReplSvc(t)
	initial := requireExec(t, svc, `var keyedRuns = 0`, nil)

	execute := func(ctx context.Context, key, code string) (oapi.ExecuteBrowserReplResponseObject, error) {
		return svc.ExecuteBrowserRepl(ctx, oapi.ExecuteBrowserReplRequestObject{
			Params: oapi.ExecuteBrowserReplParams{IdempotencyKey: &key},
			Body:   &oapi.ExecuteBrowserReplJSONRequestBody{Code: code},
		})
	}
	const code = `keyedRuns++; await new Promise(resolve => setTimeout(resolve, 300)); repl.write(JSON.stringify(keyedRuns))`

	// Without a key, a disconnect mid-execution destroys the REPL. With one,
	// the execution finishes and the retry gets its result.
	ctx, cancel := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() {
		_, err := execute(ctx, "k1", code)
		firstDone <- err
	}()
	require.Eventually(t, func() bool { return browserReplBusy(svc) }, time.Second, 10*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-firstDone, context.Canceled)

	resp, err := execute(context.Background(), "k1", code)
	require.NoError(t, err)
	retried, ok := resp.(oapi.ExecuteBrowserRepl200JSONResponse)
	require.True(t, ok, "expected 200, got %T", resp)
	require.True(t, retried.Success, "execution failed: %v", retried.Error)
	assert.Nil(t, retried.ReplTerminated)
	assert.Equal(t, initial.ReplId, retried.ReplId)
	requireExec(t, svc, `repl.write(JSON.stringify(keyedRuns))`, float64(1))

	resp, err = execute(context.Background(), "k1", `keyedRuns++`)
	require.NoError(t, err)
	assert.IsType(t, oapi.ExecuteBrowserRepl422JSONResponse{}, resp)
	requireExec(t, svc, `repl.write(JSON.stringify(keyedRuns))`, float64(1))
}

// Aborting a hung keyed cell frees the REPL once the abandon grace period
// passes, instead of after the cell's timeout.
func TestBrowserReplAbandonedKeyedCellIsTerminated(t *testing.T) {
	svc := newBrowserReplSvc(t)
	svc.browserRepl.idempotent.abandonGrace = 200 * time.Millisecond
	initial := requireExec(t, svc, `var before = 1`, nil)

	key := "hung"
	timeoutSec := 300
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := svc.ExecuteBrowserRepl(ctx, oapi.ExecuteBrowserReplRequestObject{
			Params: oapi.ExecuteBrowserReplParams{IdempotencyKey: &key},
			Body:   &oapi.ExecuteBrowserReplJSONRequestBody{Code: `await new Promise(() => {})`, TimeoutSec: &timeoutSec},
		})
		done <- err
	}()
	require.Eventually(t, func() bool { return browserReplBusy(svc) }, time.Second, 10*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)

	start := time.Now()
	reset := true
	fresh := executeBrowserRepl(t, svc, &oapi.ExecuteBrowserReplJSONRequestBody{Reset: &reset})
	assert.Less(t, time.Since(start), 10*time.Second)
	assert.NotEqual(t, initial.ReplId, fresh.ReplId)
}
