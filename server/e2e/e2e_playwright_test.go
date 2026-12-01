package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	instanceoapi "github.com/kernel/kernel-images/server/lib/oapi"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPlaywrightExecuteAPI(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("docker not available: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	c := NewTestContainer(t, headlessImage)
	require.NoError(t, c.Start(ctx, ContainerConfig{
		Env: map[string]string{
			"CHROMIUM_FLAGS": "--enable-features=WebMCP,WebMCPTesting,DevToolsWebMCPSupport",
		},
	}), "failed to start container")
	defer c.Stop(ctx)

	require.NoError(t, c.WaitReady(ctx), "api not ready")
	require.NoError(t, c.WaitBrowser(ctx), "browser not ready")

	client, err := c.APIClient()
	require.NoError(t, err)

	playwrightCode := `
		await page.goto('https://example.com');
		const title = await page.title();
		return title;
	`

	t.Log("executing playwright code")
	req := instanceoapi.ExecutePlaywrightCodeJSONRequestBody{
		Code: playwrightCode,
	}

	rsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, req)
	require.NoError(t, err, "playwright execute request error: %v", err)
	require.Equal(t, http.StatusOK, rsp.StatusCode(), "unexpected status for playwright execute: %s body=%s", rsp.Status(), string(rsp.Body))
	require.NotNil(t, rsp.JSON200, "expected JSON200 response, got nil")

	if !rsp.JSON200.Success {
		var errorMsg string
		if rsp.JSON200.Error != nil {
			errorMsg = *rsp.JSON200.Error
		}
		var stdout, stderr string
		if rsp.JSON200.Stdout != nil {
			stdout = *rsp.JSON200.Stdout
		}
		if rsp.JSON200.Stderr != nil {
			stderr = *rsp.JSON200.Stderr
		}
		t.Logf("error=%s stdout=%s stderr=%s", errorMsg, stdout, stderr)
	}

	require.True(t, rsp.JSON200.Success, "expected success=true, got success=false. Error: %s", func() string {
		if rsp.JSON200.Error != nil {
			return *rsp.JSON200.Error
		}
		return "nil"
	}())
	require.NotNil(t, rsp.JSON200.Result, "expected result to be non-nil")

	resultBytes, err := json.Marshal(rsp.JSON200.Result)
	require.NoError(t, err, "failed to marshal result: %v", err)
	resultStr := string(resultBytes)
	t.Logf("result=%s", resultStr)
	require.Contains(t, resultStr, "Example Domain", "expected result to contain 'Example Domain'")

	t.Log("playwright execute API test passed")

	t.Log("verifying @playwright/test assertions in the Playwright execution scope")
	expectRsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, instanceoapi.ExecutePlaywrightCodeJSONRequestBody{
		Code: `
			const { expect } = await import('@playwright/test');
			await page.setContent('<h1>hello kernel</h1><button>Click me</button>');
			await expect(page.locator('h1')).toHaveText('hello kernel');
			await expect(page.locator('button')).toBeVisible();
			let attempts = 0;
			await expect.poll(() => ++attempts).toBeGreaterThan(2);
			return attempts;
		`,
	})
	require.NoError(t, err, "@playwright/test execute request error: %v", err)
	require.Equal(t, http.StatusOK, expectRsp.StatusCode(), "unexpected status for @playwright/test execute: %s body=%s", expectRsp.Status(), string(expectRsp.Body))
	require.NotNil(t, expectRsp.JSON200, "expected JSON200 response, got nil")
	require.True(t, expectRsp.JSON200.Success, "expected @playwright/test execution to succeed, got error: %s", func() string {
		if expectRsp.JSON200.Error != nil {
			return *expectRsp.JSON200.Error
		}
		return "nil"
	}())
	require.EqualValues(t, 3, expectRsp.JSON200.Result, "expected expect.poll to run until the condition passed")

	t.Log("verifying WebMCP helpers in the Playwright execution scope")
	webmcpRsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, instanceoapi.ExecutePlaywrightCodeJSONRequestBody{
		Code: `
			const tools = await webmcp.listTools();
			let failure;
			try {
				await webmcp.invokeTool('wmcp_missing', {});
			} catch (error) {
				failure = {
					name: error.name,
					statusCode: error.statusCode,
					code: error.code ?? null,
					invocationId: error.invocationId ?? null,
					message: error.body?.message,
				};
			}
			return { frozen: Object.isFrozen(webmcp), tools, failure };
		`,
	})
	require.NoError(t, err, "WebMCP helper request error: %v", err)
	require.Equal(t, http.StatusOK, webmcpRsp.StatusCode(), "unexpected status: %s body=%s", webmcpRsp.Status(), string(webmcpRsp.Body))
	require.NotNil(t, webmcpRsp.JSON200)
	require.True(t, webmcpRsp.JSON200.Success, "expected WebMCP helper execution to succeed")
	helperResultBytes, err := json.Marshal(webmcpRsp.JSON200.Result)
	require.NoError(t, err)
	var helperResult struct {
		Frozen  bool  `json:"frozen"`
		Tools   []any `json:"tools"`
		Failure struct {
			Name         string  `json:"name"`
			StatusCode   int     `json:"statusCode"`
			Code         *string `json:"code"`
			InvocationID *string `json:"invocationId"`
			Message      string  `json:"message"`
		} `json:"failure"`
	}
	require.NoError(t, json.Unmarshal(helperResultBytes, &helperResult))
	require.True(t, helperResult.Frozen)
	require.NotNil(t, helperResult.Tools)
	require.Equal(t, "WebMCPRequestError", helperResult.Failure.Name)
	require.Equal(t, http.StatusNotFound, helperResult.Failure.StatusCode)
	require.Nil(t, helperResult.Failure.Code)
	require.Nil(t, helperResult.Failure.InvocationID)
	require.NotEmpty(t, helperResult.Failure.Message)

	t.Log("verifying existing code may declare its own webmcp binding")
	shadowedWebMCPRsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, instanceoapi.ExecutePlaywrightCodeJSONRequestBody{
		Code: `
			const webmcp = 'user-defined';
			return webmcp;
		`,
	})
	require.NoError(t, err, "shadowed WebMCP request error: %v", err)
	require.Equal(t, http.StatusOK, shadowedWebMCPRsp.StatusCode(), "unexpected status: %s body=%s", shadowedWebMCPRsp.Status(), string(shadowedWebMCPRsp.Body))
	require.NotNil(t, shadowedWebMCPRsp.JSON200)
	require.True(t, shadowedWebMCPRsp.JSON200.Success, "existing webmcp binding should remain valid")
	require.Equal(t, "user-defined", shadowedWebMCPRsp.JSON200.Result)

	// Reuse the same container/warm daemon connection to verify tab-binding
	// behavior: `page` must bind to the browser's actual foreground tab, not
	// just the most recently opened one (resolveActivePage in
	// playwright-daemon.ts, backed by the image's Chrome 150+ CDP `tabActive`
	// signal). Uses a `data:` URL for the second tab so the assertion doesn't
	// depend on a second outbound network request.
	t.Log("verifying page binds to the foreground tab")
	openSecondTabRsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, instanceoapi.ExecutePlaywrightCodeJSONRequestBody{
		Code: `
			const second = await context.newPage();
			await second.goto('data:text/html,second-tab');
			return context.pages().length;
		`,
	})
	require.NoError(t, err, "open second tab request error: %v", err)
	require.Equal(t, http.StatusOK, openSecondTabRsp.StatusCode(), "unexpected status: %s body=%s", openSecondTabRsp.Status(), string(openSecondTabRsp.Body))
	require.NotNil(t, openSecondTabRsp.JSON200)
	require.True(t, openSecondTabRsp.JSON200.Success, "expected open-second-tab success=true")
	require.EqualValues(t, 2, openSecondTabRsp.JSON200.Result, "expected two open tabs")

	// A fresh execute call must bind `page` to the newest tab, which is also
	// the foreground one right after opening it.
	urlRsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, instanceoapi.ExecutePlaywrightCodeJSONRequestBody{
		Code: `return page.url();`,
	})
	require.NoError(t, err, "url request error: %v", err)
	require.Equal(t, http.StatusOK, urlRsp.StatusCode(), "unexpected status: %s body=%s", urlRsp.Status(), string(urlRsp.Body))
	require.NotNil(t, urlRsp.JSON200)
	require.True(t, urlRsp.JSON200.Success, "expected url request success=true")
	require.Equal(t, "data:text/html,second-tab", urlRsp.JSON200.Result, "expected injected page to be the foreground tab")

	// Bringing the original tab back to the foreground must flip which page
	// gets injected. Select it by URL rather than context.pages()[0] -- relying
	// on index/creation order would reintroduce the same undocumented ordering
	// assumption this change removes. Tab-creation order alone can't
	// distinguish this case from the one above -- only the CDP `tabActive`
	// signal can.
	bringToFrontRsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, instanceoapi.ExecutePlaywrightCodeJSONRequestBody{
		Code: `
			const first = context.pages().find(candidate =>
				candidate.url().includes('example.com')
			);
			if (!first) throw new Error('original page not found');
			await first.bringToFront();
			return first.url();
		`,
	})
	require.NoError(t, err, "bring-to-front request error: %v", err)
	require.Equal(t, http.StatusOK, bringToFrontRsp.StatusCode(), "unexpected status: %s body=%s", bringToFrontRsp.Status(), string(bringToFrontRsp.Body))
	require.NotNil(t, bringToFrontRsp.JSON200)
	require.True(t, bringToFrontRsp.JSON200.Success, "expected bring-to-front success=true")

	refocusedUrlRsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, instanceoapi.ExecutePlaywrightCodeJSONRequestBody{
		Code: `return page.url();`,
	})
	require.NoError(t, err, "refocused url request error: %v", err)
	require.Equal(t, http.StatusOK, refocusedUrlRsp.StatusCode(), "unexpected status: %s body=%s", refocusedUrlRsp.Status(), string(refocusedUrlRsp.Body))
	require.NotNil(t, refocusedUrlRsp.JSON200)
	require.True(t, refocusedUrlRsp.JSON200.Success, "expected refocused url request success=true")
	require.Contains(t, refocusedUrlRsp.JSON200.Result, "example.com", "expected injected page to follow foreground focus, not tab-creation order")

	t.Log("playwright foreground-tab binding test passed")

	t.Log("verifying page resolution across browser contexts")
	// Keep a newer blank page behind the foreground page so the newest-page
	// fallback cannot satisfy the active-page assertion.
	openSecondContextRsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, instanceoapi.ExecutePlaywrightCodeJSONRequestBody{
		Code: `
			const firstContext = browser.contexts()[0];
			const secondContext = await browser.newContext();
			const secondPage = await secondContext.newPage();
			await secondPage.goto('data:text/html,second-context');
			await secondContext.newPage();
			await Promise.all(firstContext.pages().map(page => page.close()));
			await secondPage.bringToFront();
			return {
				contextCount: browser.contexts().length,
				firstContextPageCount: firstContext.pages().length,
				secondContextPageCount: secondContext.pages().length,
			};
		`,
	})
	require.NoError(t, err, "open second context request error: %v", err)
	require.Equal(t, http.StatusOK, openSecondContextRsp.StatusCode(), "unexpected status: %s body=%s", openSecondContextRsp.Status(), string(openSecondContextRsp.Body))
	require.NotNil(t, openSecondContextRsp.JSON200)
	require.True(t, openSecondContextRsp.JSON200.Success, "expected open-second-context success=true")

	setupResultBytes, err := json.Marshal(openSecondContextRsp.JSON200.Result)
	require.NoError(t, err)
	var setupResult struct {
		ContextCount           int `json:"contextCount"`
		FirstContextPageCount  int `json:"firstContextPageCount"`
		SecondContextPageCount int `json:"secondContextPageCount"`
	}
	require.NoError(t, json.Unmarshal(setupResultBytes, &setupResult))
	require.Equal(t, 2, setupResult.ContextCount, "expected two browser contexts")
	require.Zero(t, setupResult.FirstContextPageCount, "expected the first context to remain open without pages")
	require.Equal(t, 2, setupResult.SecondContextPageCount, "expected a foreground page and a newer fallback page in the second context")

	crossContextRsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, instanceoapi.ExecutePlaywrightCodeJSONRequestBody{
		Code: `return { url: page.url(), contextPageUrls: page.context().pages().map(candidate => candidate.url()) };`,
	})
	require.NoError(t, err, "cross-context request error: %v", err)
	require.Equal(t, http.StatusOK, crossContextRsp.StatusCode(), "cross-context request returned %s body=%s", crossContextRsp.Status(), string(crossContextRsp.Body))
	require.NotNil(t, crossContextRsp.JSON200)
	require.True(t, crossContextRsp.JSON200.Success, "cross-context request failed")

	resultBytes, err = json.Marshal(crossContextRsp.JSON200.Result)
	require.NoError(t, err)
	var crossContextResult struct {
		URL             string   `json:"url"`
		ContextPageURLs []string `json:"contextPageUrls"`
	}
	require.NoError(t, json.Unmarshal(resultBytes, &crossContextResult))
	require.Equal(t, "data:text/html,second-context", crossContextResult.URL, "expected active-page resolution to select the foreground page, not the newer fallback page")
	require.ElementsMatch(t, []string{"data:text/html,second-context", "about:blank"}, crossContextResult.ContextPageURLs, "expected the selected page to belong to the second context")

	t.Run("WebMCPDeclarative", func(t *testing.T) {
		testWebMCPDeclarative(t, ctx, client)
	})
	t.Run("WebMCPCustomNavigation", func(t *testing.T) {
		testCustomWebMCPInvokesAcrossNavigation(t, ctx, client)
	})
	t.Run("WebMCPPolyfill", func(t *testing.T) {
		testWebMCPPolyfill(t, ctx, client)
	})
	t.Run("WebMCPTargetBinding", func(t *testing.T) {
		testCustomWebMCPTargetBinding(t, ctx, client)
	})
	t.Run("WebMCPSlowPage", func(t *testing.T) {
		testCustomWebMCPSlowPage(t, ctx, client)
	})
	t.Run("WebMCPScratchDocument", func(t *testing.T) {
		testWebMCPScratchDocument(t, ctx, c, client)
	})
	t.Run("Executors", func(t *testing.T) {
		testPlaywrightExecutors(t, ctx, client)
	})
	t.Run("Download", func(t *testing.T) {
		testPlaywrightDownload(t, ctx, client)
	})
}

func TestPlaywrightExecuteTimeoutReturnsPromptlyAndRecovers(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("docker not available: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	c := NewTestContainer(t, headlessImage)
	require.NoError(t, c.Start(ctx, ContainerConfig{}), "failed to start container")
	defer c.Stop(ctx)

	require.NoError(t, c.WaitReady(ctx), "api not ready")
	require.NoError(t, c.WaitBrowser(ctx), "browser not ready")

	client, err := c.APIClient()
	require.NoError(t, err)

	setupReq := instanceoapi.ExecutePlaywrightCodeJSONRequestBody{
		Code: `return await page.evaluate(() => document.body.dataset.timeoutMutation = "initial");`,
	}
	setupRsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, setupReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, setupRsp.StatusCode())
	require.NotNil(t, setupRsp.JSON200)
	require.True(t, setupRsp.JSON200.Success, "setup execution failed: %s", setupRsp.Body)

	timeoutSec := 1
	timeoutReq := instanceoapi.ExecutePlaywrightCodeJSONRequestBody{
		Code: `
await page.waitForTimeout(2500);
await page.evaluate(() => document.body.dataset.timeoutMutation = "late");
`,
		TimeoutSec: &timeoutSec,
	}

	t.Log("executing playwright code expected to exceed timeout")
	start := time.Now()
	timeoutRsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, timeoutReq)
	elapsed := time.Since(start)

	require.NoError(t, err, "playwright timeout request should return an API response")
	require.Less(t, elapsed, 4*time.Second, "timeout response should arrive before the API socket read deadline")
	require.Equal(t, http.StatusOK, timeoutRsp.StatusCode(), "unexpected status for timed-out playwright execute: %s body=%s", timeoutRsp.Status(), string(timeoutRsp.Body))
	require.NotNil(t, timeoutRsp.JSON200, "expected JSON200 timeout response, got nil")
	require.False(t, timeoutRsp.JSON200.Success, "expected success=false for timed-out playwright execution")
	require.NotNil(t, timeoutRsp.JSON200.Error, "expected timeout error message")

	errorMsg := strings.ToLower(*timeoutRsp.JSON200.Error)
	require.True(t, strings.Contains(errorMsg, "timeout") || strings.Contains(errorMsg, "timed out"), "expected timeout error, got %q", *timeoutRsp.JSON200.Error)
	require.NotContains(t, errorMsg, "i/o timeout", "daemon should return a timeout response before the API socket read deadline")

	recoveryReq := instanceoapi.ExecutePlaywrightCodeJSONRequestBody{
		Code: `return await page.evaluate(() => document.body.dataset.timeoutMutation);`,
	}

	t.Log("executing normal playwright code after timed-out request")
	recoveryRsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, recoveryReq)
	require.NoError(t, err, "playwright recovery request error: %v", err)
	require.Equal(t, http.StatusOK, recoveryRsp.StatusCode(), "unexpected status for playwright recovery execute: %s body=%s", recoveryRsp.Status(), string(recoveryRsp.Body))
	require.NotNil(t, recoveryRsp.JSON200, "expected JSON200 recovery response, got nil")
	require.True(t, recoveryRsp.JSON200.Success, "expected recovery request success=true, got error: %s", func() string {
		if recoveryRsp.JSON200.Error != nil {
			return *recoveryRsp.JSON200.Error
		}
		return "nil"
	}())
	require.NotNil(t, recoveryRsp.JSON200.Result, "expected recovery result to be non-nil")
	require.Equal(t, "initial", recoveryRsp.JSON200.Result)

	// Wait past the abandoned script's delay. A response-only timeout lets that
	// script wake up and mutate the page after the caller has moved on.
	time.Sleep(2 * time.Second)
	lateRsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, recoveryReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, lateRsp.StatusCode())
	require.NotNil(t, lateRsp.JSON200)
	require.True(t, lateRsp.JSON200.Success)
	require.NotNil(t, lateRsp.JSON200.Result)
	require.Equal(t, "initial", lateRsp.JSON200.Result, "timed-out execution mutated the page after returning")

	// A script that blocks the daemon's event loop cannot answer its own
	// timeout. Later calls must still work instead of waiting on the blocked
	// process until their socket deadlines.
	t.Log("executing playwright code that blocks the event loop")
	blockedReq := instanceoapi.ExecutePlaywrightCodeJSONRequestBody{
		Code:       `while (true) {}`,
		TimeoutSec: &timeoutSec,
	}
	blockedRsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, blockedReq)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, blockedRsp.StatusCode())
	require.NotNil(t, blockedRsp.JSON200)
	require.False(t, blockedRsp.JSON200.Success, "expected success=false for a blocked event loop")

	for i := range 3 {
		start := time.Now()
		rsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, recoveryReq)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rsp.StatusCode())
		require.NotNil(t, rsp.JSON200)
		require.True(t, rsp.JSON200.Success, "call %d after a blocked event loop failed: %s", i+1, rsp.Body)
		require.Equal(t, "initial", rsp.JSON200.Result)
		require.Less(t, time.Since(start), 10*time.Second, "call %d after a blocked event loop should not wait on the blocked process", i+1)
	}

	t.Log("playwright timeout regression test passed")
}

// TestPlaywrightDaemonRecovery tests that the playwright daemon recovers after chromium is restarted.
// The daemon maintains a warm CDP connection, but when chromium restarts, that connection breaks.
// The daemon should detect the disconnection and reconnect on the next request.
func TestPlaywrightDaemonRecovery(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("docker not available: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	c := NewTestContainer(t, headlessImage)
	require.NoError(t, c.Start(ctx, ContainerConfig{}), "failed to start container")
	defer c.Stop(ctx)

	require.NoError(t, c.WaitReady(ctx), "api not ready")
	require.NoError(t, c.WaitBrowser(ctx), "browser not ready")

	client, err := c.APIClient()
	require.NoError(t, err)

	executeUserAgent := func() error {
		code := `return await page.evaluate(() => navigator.userAgent);`
		req := instanceoapi.ExecutePlaywrightCodeJSONRequestBody{Code: code}

		rsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, req)
		if err != nil {
			return fmt.Errorf("request error: %w", err)
		}
		if rsp.StatusCode() != http.StatusOK {
			return fmt.Errorf("unexpected status: %s body=%s", rsp.Status(), string(rsp.Body))
		}
		if rsp.JSON200 == nil {
			return fmt.Errorf("expected JSON200 response")
		}

		if !rsp.JSON200.Success {
			var errorMsg, stderr string
			if rsp.JSON200.Error != nil {
				errorMsg = *rsp.JSON200.Error
			}
			if rsp.JSON200.Stderr != nil {
				stderr = *rsp.JSON200.Stderr
			}
			return fmt.Errorf("execution failed. Error: %s, Stderr: %s", errorMsg, stderr)
		}

		if rsp.JSON200.Result == nil {
			return fmt.Errorf("expected result to be non-nil")
		}
		return nil
	}

	executeAndVerify := func(description string) {
		t.Logf("action: %s", description)
		require.NoError(t, executeUserAgent(), "%s", description)
		t.Logf("%s: success", description)
	}

	waitForExecution := func(description string, timeout time.Duration) {
		t.Logf("action: %s", description)
		deadline := time.Now().Add(timeout)
		var lastErr error
		for attempt := 1; ; attempt++ {
			if err := executeUserAgent(); err != nil {
				lastErr = err
			} else {
				t.Logf("%s: success after %d attempt(s)", description, attempt)
				return
			}

			if time.Now().After(deadline) {
				require.NoError(t, lastErr, "%s did not recover within %s", description, timeout)
				return
			}

			select {
			case <-ctx.Done():
				require.NoError(t, ctx.Err(), "%s context cancelled while waiting for recovery", description)
				return
			case <-time.After(500 * time.Millisecond):
			}
		}
	}

	// Step 1: Execute playwright code to start the daemon and establish CDP connection
	executeAndVerify("initial execution (starts daemon)")

	// Step 2: Restart chromium via supervisorctl
	t.Log("restarting chromium via supervisorctl")
	{
		args := []string{"-c", "/etc/supervisor/supervisord.conf", "restart", "chromium"}
		req := instanceoapi.ProcessExecJSONRequestBody{
			Command: "supervisorctl",
			Args:    &args,
		}
		rsp, err := client.ProcessExecWithResponse(ctx, req)
		require.NoError(t, err, "supervisorctl restart request error: %v", err)
		require.Equal(t, http.StatusOK, rsp.StatusCode(), "supervisorctl restart unexpected status: %s body=%s", rsp.Status(), string(rsp.Body))

		if rsp.JSON200.StdoutB64 != nil {
			t.Logf("supervisorctl stdout_b64: %s", *rsp.JSON200.StdoutB64)
		}
		if rsp.JSON200.StderrB64 != nil {
			t.Logf("supervisorctl stderr_b64: %s", *rsp.JSON200.StderrB64)
		}
	}

	// Step 3: Wait for chromium and the playwright daemon to be ready again
	t.Log("waiting for chromium to be ready after restart")
	require.NoError(t, c.WaitDevTools(ctx), "DevTools not ready after chromium restart")

	// Step 4: Execute playwright code again - daemon should recover
	waitForExecution("execution after chromium restart (daemon should recover)", 30*time.Second)

	// Step 5: Restart the API. The daemon must exit with it rather than keep
	// serving the socket, so the first call to the new API succeeds.
	t.Log("restarting the API via supervisorctl")
	code, output, err := c.Exec(ctx, []string{"supervisorctl", "-c", "/etc/supervisor/supervisord.conf", "restart", "kernel-images-api"})
	require.NoError(t, err)
	require.Equal(t, 0, code, "supervisorctl restart kernel-images-api: %s", output)
	require.NoError(t, c.WaitReady(ctx), "api not ready after restart")
	executeAndVerify("first execution after API restart")

	code, output, err = c.Exec(ctx, []string{"pgrep", "-fc", "/usr/local/lib/playwright-daemon.js"})
	require.NoError(t, err)
	require.Equal(t, 0, code, "pgrep: %s", output)
	require.Equal(t, "1", strings.TrimSpace(output), "the previous API's daemon should have exited")

	t.Log("playwright daemon recovery test passed")
}

func testPlaywrightExecutors(t *testing.T, ctx context.Context, client *instanceoapi.ClientWithResponses) {
	execute := func(executor, code string) *instanceoapi.ExecutePlaywrightResult {
		t.Helper()
		body := instanceoapi.ExecutePlaywrightCodeJSONRequestBody{Code: code}
		if executor != "" {
			body.Executor = &executor
		}
		rsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, body)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rsp.StatusCode(), "body=%s", string(rsp.Body))
		require.NotNil(t, rsp.JSON200)
		return rsp.JSON200
	}

	// Executor tabs open in the default context. Start from a single window
	// whose active tab is in that context, since earlier subtests leave other
	// contexts and windows behind.
	activeBefore := execute("", `
		await Promise.all(browser.contexts().slice(1).map(context => context.close()));
		const active = await browser.contexts()[0].newPage();
		await active.goto('data:text/html,active-tab');
		await Promise.all(browser.contexts()[0].pages().filter(p => p !== active).map(p => p.close()));
		await active.bringToFront();
		return active.url();
	`)
	require.True(t, activeBefore.Success, "error=%v", activeBefore.Error)
	activeTab := execute("", `return page.url();`)
	require.Equal(t, "data:text/html,active-tab", activeTab.Result)
	require.NotNil(t, activeTab.Tab, "calls without an executor should report the tab they bound")
	require.False(t, activeTab.Tab.Created)

	t.Log("verifying the first call opens the executor's tab and later calls reuse it")
	first := execute("a", `await page.goto('data:text/html,executor-a'); return page.url();`)
	require.True(t, first.Success, "error=%v", first.Error)
	require.NotNil(t, first.Tab)
	require.True(t, first.Tab.Created)
	execute("b", `await page.goto('data:text/html,executor-b'); return page.url();`)

	again := execute("a", `return page.url();`)
	require.True(t, again.Success)
	require.Equal(t, "data:text/html,executor-a", again.Result)
	require.Equal(t, first.Tab.TargetId, again.Tab.TargetId)
	require.False(t, again.Tab.Created)

	t.Log("verifying different executors run concurrently")
	start := time.Now()
	var wg sync.WaitGroup
	for _, name := range []string{"a", "b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result := execute(name, `await page.waitForTimeout(3000); return page.url();`)
			assert.True(t, result.Success, "executor %s error=%v", name, result.Error)
			assert.Equal(t, "data:text/html,executor-"+name, result.Result)
		}()
	}
	wg.Wait()
	require.Less(t, time.Since(start), 5*time.Second, "two 3s calls on different executors should overlap")

	t.Log("verifying calls without an executor still bind the active tab")
	unnamed := execute("", `return page.url();`)
	require.True(t, unnamed.Success)
	require.Equal(t, "data:text/html,active-tab", unnamed.Result, "opening executor tabs should not change the active tab")
	require.NotNil(t, unnamed.Tab)
	require.Equal(t, activeTab.Tab.TargetId, unnamed.Tab.TargetId)

	t.Log("verifying an executor keeps its process and tab after a timeout")
	before := execute("a", `return process.pid;`)
	timeoutSec := 1
	timedOutRsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, instanceoapi.ExecutePlaywrightCodeJSONRequestBody{
		Code:       `await page.waitForTimeout(3000);`,
		Executor:   lo.ToPtr("a"),
		TimeoutSec: &timeoutSec,
	})
	require.NoError(t, err)
	require.NotNil(t, timedOutRsp.JSON200)
	require.False(t, timedOutRsp.JSON200.Success)
	after := execute("a", `return process.pid;`)
	require.Equal(t, before.Result, after.Result, "a timeout should not replace the executor's process")
	require.Equal(t, before.Tab.TargetId, after.Tab.TargetId)

	t.Log("verifying a closed executor tab is reopened and reported")
	execute("a", `await page.close();`)
	reopened := execute("a", `return page.url();`)
	require.True(t, reopened.Success)
	require.True(t, reopened.Tab.Created)
	require.NotEqual(t, first.Tab.TargetId, reopened.Tab.TargetId)

	t.Log("verifying list and delete")
	list, err := client.ListPlaywrightExecutorsWithResponse(ctx)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, list.StatusCode())
	require.Len(t, list.JSON200.Executors, 3)
	require.Equal(t, "default", list.JSON200.Executors[0].Name, "the default executor is listed first")
	require.Nil(t, list.JSON200.Executors[0].TargetId, "the default executor owns no tab")

	del, err := client.DeletePlaywrightExecutorWithResponse(ctx, "b", nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, del.StatusCode(), "body=%s", string(del.Body))
	urls := execute("", `return browser.contexts().flatMap(c => c.pages()).map(p => p.url());`)
	require.NotContains(t, urls.Result, "data:text/html,executor-b", "deleting an executor should close its tab")

	missing, err := client.DeletePlaywrightExecutorWithResponse(ctx, "b", nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, missing.StatusCode())

	del, err = client.DeletePlaywrightExecutorWithResponse(ctx, "a", nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, del.StatusCode(), "body=%s", string(del.Body))

	t.Log("verifying deleting the default executor restarts it and keeps the active tab")
	del, err = client.DeletePlaywrightExecutorWithResponse(ctx, "default", nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, del.StatusCode(), "body=%s", string(del.Body))
	restarted := execute("", `return page.url();`)
	require.True(t, restarted.Success, "error=%v", restarted.Error)
	require.Equal(t, "data:text/html,active-tab", restarted.Result)
	require.Equal(t, activeTab.Tab.TargetId, restarted.Tab.TargetId)
	explicitDefault := execute("default", `return page.url();`)
	require.Equal(t, "data:text/html,active-tab", explicitDefault.Result, `executor "default" should bind the active tab`)
}

func testPlaywrightDownload(t *testing.T, ctx context.Context, client *instanceoapi.ClientWithResponses) {
	rsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, instanceoapi.ExecutePlaywrightCodeJSONRequestBody{
		Code: `
			const fs = await import('node:fs');
			const os = await import('node:os');

			const payload = 'hello from playwright download\n';
			const encoded = Buffer.from(payload).toString('base64');
			const dlPage = await context.newPage();
			const savePath = '/tmp/playwright-download-regression.txt';
			try {
				await dlPage.setContent(
					'<a id="dl" href="data:application/octet-stream;base64,' + encoded + '" download="hello.txt">Download</a>'
				);
				const [download] = await Promise.all([
					dlPage.waitForEvent('download'),
					dlPage.click('#dl'),
				]);
				const failure = await download.failure();
				const username = os.userInfo().username;
				if (failure) {
					return { failure, username };
				}
				const downloadPath = await download.path();
				const pathContent = fs.readFileSync(downloadPath, 'utf8');
				await download.saveAs(savePath);
				const savedContent = fs.readFileSync(savePath, 'utf8');
				return {
					failure,
					username,
					suggestedFilename: download.suggestedFilename(),
					downloadPath,
					pathContent,
					savedContent,
				};
			} finally {
				fs.rmSync(savePath, { force: true });
				await dlPage.close();
			}
		`,
	})
	require.NoError(t, err, "playwright download request error: %v", err)
	require.Equal(t, http.StatusOK, rsp.StatusCode(), "unexpected status: %s body=%s", rsp.Status(), string(rsp.Body))
	require.NotNil(t, rsp.JSON200)
	require.True(t, rsp.JSON200.Success, "expected success=true, got error: %v", rsp.JSON200.Error)

	resultBytes, err := json.Marshal(rsp.JSON200.Result)
	require.NoError(t, err)
	var result struct {
		Failure           *string `json:"failure"`
		Username          string  `json:"username"`
		SuggestedFilename string  `json:"suggestedFilename"`
		DownloadPath      string  `json:"downloadPath"`
		PathContent       string  `json:"pathContent"`
		SavedContent      string  `json:"savedContent"`
	}
	require.NoError(t, json.Unmarshal(resultBytes, &result))

	require.Nil(t, result.Failure, "expected download to succeed, got failure=%v (daemon user=%s)", lo.FromPtr(result.Failure), result.Username)
	require.Equal(t, "kernel", result.Username, "expected playwright daemon to run as kernel user")
	require.Equal(t, "hello.txt", result.SuggestedFilename)
	require.NotEmpty(t, result.DownloadPath)
	require.Equal(t, "hello from playwright download\n", result.PathContent)
	require.Equal(t, "hello from playwright download\n", result.SavedContent)
}
