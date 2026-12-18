package e2e

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/glebarez/sqlite"
	"github.com/kernel/kernel-images/server/lib/cdpclient"
	instanceoapi "github.com/kernel/kernel-images/server/lib/oapi"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

const (
	defaultHeadfulImage  = "onkernel/chromium-headful-test:latest"
	defaultHeadlessImage = "onkernel/chromium-headless-test:latest"
)

var (
	headfulImage  = defaultHeadfulImage
	headlessImage = defaultHeadlessImage

	playwrightDepsOnce sync.Once
	playwrightDepsErr  error
)

func init() {
	// Prefer fully-specified images if provided
	if v := os.Getenv("E2E_CHROMIUM_HEADFUL_IMAGE"); v != "" {
		headfulImage = v
	}
	if v := os.Getenv("E2E_CHROMIUM_HEADLESS_IMAGE"); v != "" {
		headlessImage = v
	}
	// Otherwise, if a tag/sha is provided, use the CI-built images
	tag := os.Getenv("E2E_IMAGE_TAG")
	if tag == "" {
		tag = os.Getenv("E2E_IMAGE_SHA")
	}
	if tag != "" {
		if os.Getenv("E2E_CHROMIUM_HEADFUL_IMAGE") == "" {
			headfulImage = "onkernel/chromium-headful:" + tag
		}
		if os.Getenv("E2E_CHROMIUM_HEADLESS_IMAGE") == "" {
			headlessImage = "onkernel/chromium-headless:" + tag
		}
	}
}

// getPlaywrightPath returns the path to the playwright script
func getPlaywrightPath() string {
	return "./playwright"
}

// ensurePlaywrightDeps ensures playwright dependencies are installed
func ensurePlaywrightDeps(t *testing.T) {
	t.Helper()

	playwrightDepsOnce.Do(func() {
		nodeModulesPath := getPlaywrightPath() + "/node_modules"
		tsxPath := getPlaywrightPath() + "/node_modules/tsx/dist/cli.mjs"
		if _, err := os.Stat(nodeModulesPath); os.IsNotExist(err) {
			t.Log("Installing playwright dependencies...")
			cmd := exec.Command("pnpm", "install")
			cmd.Dir = getPlaywrightPath()
			output, err := cmd.CombinedOutput()
			if err != nil {
				playwrightDepsErr = fmt.Errorf("failed to install playwright dependencies: %w\noutput: %s", err, string(output))
				return
			}
			t.Log("Playwright dependencies installed successfully")
		} else if _, err := os.Stat(tsxPath); os.IsNotExist(err) {
			t.Log("Installing playwright dependencies...")
			cmd := exec.Command("pnpm", "install")
			cmd.Dir = getPlaywrightPath()
			output, err := cmd.CombinedOutput()
			if err != nil {
				playwrightDepsErr = fmt.Errorf("failed to install playwright dependencies: %w\noutput: %s", err, string(output))
				return
			}
			t.Log("Playwright dependencies installed successfully")
		}
	})

	require.NoError(t, playwrightDepsErr, "playwright dependency setup failed")
}

func TestDisplayResolutionChange(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("docker not available: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	c := NewTestContainer(t, headlessImage)
	require.NoError(t, c.Start(ctx, ContainerConfig{
		Env: map[string]string{
			"WIDTH":  "1024",
			"HEIGHT": "768",
		},
	}), "failed to start container")
	defer c.Stop(ctx)

	require.NoError(t, c.WaitReady(ctx), "api not ready")

	client, err := c.APIClient()
	require.NoError(t, err, "failed to create API client")

	code, out, err := c.Exec(ctx, []string{"test", "-S", "/tmp/.X11-unix/X1"})
	require.NoError(t, err)
	require.Zero(t, code, "Xvfb must expose a filesystem socket across network namespaces: %s", out)

	// Get initial Xvfb resolution
	t.Log("getting initial Xvfb resolution")
	initialWidth, initialHeight, err := getXvfbResolution(ctx, c)
	require.NoError(t, err, "failed to get initial Xvfb resolution")
	t.Logf("initial_resolution: %dx%d", initialWidth, initialHeight)
	require.Equal(t, 1024, initialWidth, "expected initial width 1024")
	require.Equal(t, 768, initialHeight, "expected initial height 768")

	// Test first resolution change: 1920x1080
	t.Log("changing resolution to 1920x1080")
	width1 := 1920
	height1 := 1080
	req1 := instanceoapi.PatchDisplayJSONRequestBody{
		Width:  &width1,
		Height: &height1,
	}
	rsp1, err := client.PatchDisplayWithResponse(ctx, req1)
	require.NoError(t, err, "PATCH /display request failed")
	require.Equal(t, http.StatusOK, rsp1.StatusCode(), "unexpected status: %s body=%s", rsp1.Status(), string(rsp1.Body))
	require.NotNil(t, rsp1.JSON200, "expected JSON200 response, got nil")
	require.NotNil(t, rsp1.JSON200.Width, "expected width in response")
	require.Equal(t, width1, *rsp1.JSON200.Width, "expected width %d in response", width1)
	require.NotNil(t, rsp1.JSON200.Height, "expected height in response")
	require.Equal(t, height1, *rsp1.JSON200.Height, "expected height %d in response", height1)

	// Wait for Xvfb to reach the new resolution (background restart)
	t.Log("waiting for Xvfb to reach 1920x1080")
	waitForXvfbResolution(t, ctx, c, width1, height1, 15*time.Second)

	// Test second resolution change: 1280x720
	t.Log("changing resolution to 1280x720")
	width2 := 1280
	height2 := 720
	req2 := instanceoapi.PatchDisplayJSONRequestBody{
		Width:  &width2,
		Height: &height2,
	}
	rsp2, err := client.PatchDisplayWithResponse(ctx, req2)
	require.NoError(t, err, "PATCH /display request failed")
	require.Equal(t, http.StatusOK, rsp2.StatusCode(), "unexpected status: %s body=%s", rsp2.Status(), string(rsp2.Body))
	require.NotNil(t, rsp2.JSON200, "expected JSON200 response, got nil")
	require.NotNil(t, rsp2.JSON200.Width, "expected width in response")
	require.Equal(t, width2, *rsp2.JSON200.Width, "expected width %d in response", width2)
	require.NotNil(t, rsp2.JSON200.Height, "expected height in response")
	require.Equal(t, height2, *rsp2.JSON200.Height, "expected height %d in response", height2)

	// Wait for Xvfb to reach the new resolution (serialized behind first resize)
	t.Log("waiting for Xvfb to reach 1280x720")
	waitForXvfbResolution(t, ctx, c, width2, height2, 15*time.Second)

	t.Log("all resolution changes verified successfully")
}

func TestClipboardHeadless(t *testing.T) {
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

	specResp, err := http.Get(c.APIBaseURL() + "/spec.yaml")
	require.NoError(t, err)
	specBody, _ := io.ReadAll(specResp.Body)
	specResp.Body.Close()
	require.True(t, strings.Contains(string(specBody), "/computer/clipboard/write"),
		"API spec does not include clipboard routes - rebuild the image with: cd kernel-images/images/chromium-headless && docker build --no-cache -f image/Dockerfile -t %s ../..", headlessImage)

	client, err := c.APIClient()
	require.NoError(t, err, "failed to create API client")

	writeResp, err := client.WriteClipboardWithResponse(ctx, instanceoapi.WriteClipboardRequest{Text: "e2e-clipboard-test"})
	require.NoError(t, err, "WriteClipboard request failed")
	require.Equal(t, http.StatusOK, writeResp.StatusCode(), "unexpected write status: %s body=%s", writeResp.Status(), string(writeResp.Body))

	readResp, err := client.ReadClipboardWithResponse(ctx)
	require.NoError(t, err, "ReadClipboard request failed")
	require.Equal(t, http.StatusOK, readResp.StatusCode(), "unexpected read status: %s body=%s", readResp.Status(), string(readResp.Body))
	require.NotNil(t, readResp.JSON200, "expected JSON200 response")
	require.Equal(t, "e2e-clipboard-test", readResp.JSON200.Text, "clipboard content mismatch")
}

func TestExtensionUploadAndActivation(t *testing.T) {
	t.Parallel()
	ensurePlaywrightDeps(t)

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("docker not available: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	c := NewTestContainer(t, headlessImage)
	require.NoError(t, c.Start(ctx, ContainerConfig{}), "failed to start container")
	defer c.Stop(ctx)

	require.NoError(t, c.WaitReady(ctx), "api not ready")
	require.NoError(t, c.WaitDevTools(ctx), "devtools not ready")

	// Build simple MV3 extension zip in-memory
	extDir := t.TempDir()
	manifest := `{
    "manifest_version": 3,
    "version": "1.0",
    "name": "My Test Extension",
    "description": "Test of a simple browser extension",
    "content_scripts": [
        {
            "matches": [
                "https://www.sfmoma.org/*"
            ],
            "js": [
                "content-script.js"
            ]
        }
    ]
}`
	contentScript := "document.title += \" -- Title updated by browser extension\";\n"
	err := os.WriteFile(filepath.Join(extDir, "manifest.json"), []byte(manifest), 0600)
	require.NoError(t, err, "write manifest")
	err = os.WriteFile(filepath.Join(extDir, "content-script.js"), []byte(contentScript), 0600)
	require.NoError(t, err, "write content-script")

	extZip, err := zipDirToBytes(extDir)
	require.NoError(t, err, "zip ext")

	versionURL := "http" + strings.TrimPrefix(c.CDPURL(), "ws") + "json/version"
	browserWebSocketBefore, err := cdpclient.BrowserWebSocketURL(ctx, versionURL)
	require.NoError(t, err, "get browser WebSocket URL before extension upload")

	// Upload and activate the unpacked extension without restarting Chromium.
	{
		client, err := c.APIClient()
		require.NoError(t, err)
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		fw, err := w.CreateFormFile("extensions.zip_file", "ext.zip")
		require.NoError(t, err)
		_, err = io.Copy(fw, bytes.NewReader(extZip))
		require.NoError(t, err)
		err = w.WriteField("extensions.name", "testext")
		require.NoError(t, err)
		err = w.Close()
		require.NoError(t, err)
		start := time.Now()
		rsp, err := client.UploadExtensionsWithBodyWithResponse(ctx, w.FormDataContentType(), &body)
		elapsed := time.Since(start)
		require.NoError(t, err, "uploadExtensions request error")
		require.Equal(t, http.StatusCreated, rsp.StatusCode(), "unexpected status: %s body=%s", rsp.Status(), string(rsp.Body))
		t.Logf("/chromium/upload-extensions completed in %s (%d ms)", elapsed.String(), elapsed.Milliseconds())
	}

	browserWebSocketAfter, err := cdpclient.BrowserWebSocketURL(ctx, versionURL)
	require.NoError(t, err, "get browser WebSocket URL after extension upload")
	require.Equal(t, browserWebSocketBefore, browserWebSocketAfter, "Chromium restarted during unpacked extension upload")

	// Verify the content script updated the title on an allowed URL
	{
		cmd := exec.CommandContext(ctx, "pnpm", "exec", "tsx", "index.ts",
			"verify-title-contains",
			"--url", "https://www.sfmoma.org/",
			"--substr", "Title updated by browser extension",
			"--ws-url", c.CDPURL(),
			"--timeout", "45000",
		)
		cmd.Dir = getPlaywrightPath()
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "title verify failed: %v output=%s", err, string(out))
	}

	// Stop Chromium to inject a transient CDP connection failure, then upload a valid
	// extension. The fallback restart must activate it before returning success.
	fallbackExtDir := t.TempDir()
	fallbackManifest := `{
    "manifest_version": 3,
    "version": "1.0",
    "name": "Fallback Test Extension",
    "content_scripts": [{
        "matches": ["https://www.sfmoma.org/*"],
        "js": ["content-script.js"]
    }]
}`
	require.NoError(t, os.WriteFile(filepath.Join(fallbackExtDir, "manifest.json"), []byte(fallbackManifest), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(fallbackExtDir, "content-script.js"), []byte(`document.title += " -- Fallback extension active";`), 0o600))
	fallbackExtZip, err := zipDirToBytes(fallbackExtDir)
	require.NoError(t, err, "zip fallback extension")
	_, err = execCombinedOutputWithClient(ctx, c, "supervisorctl", []string{"-c", "/etc/supervisor/supervisord.conf", "stop", "chromium"})
	require.NoError(t, err, "stop Chromium to inject transient CDP failure")
	{
		client, err := c.APIClient()
		require.NoError(t, err)
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		fw, err := w.CreateFormFile("extensions.zip_file", "fallback-ext.zip")
		require.NoError(t, err)
		_, err = io.Copy(fw, bytes.NewReader(fallbackExtZip))
		require.NoError(t, err)
		require.NoError(t, w.WriteField("extensions.name", "cdp-fallback-testext"))
		require.NoError(t, w.Close())

		rsp, err := client.UploadExtensionsWithBodyWithResponse(ctx, w.FormDataContentType(), &body)
		require.NoError(t, err, "uploadExtensions fallback request error")
		require.Equal(t, http.StatusCreated, rsp.StatusCode(), "unexpected status: %s body=%s", rsp.Status(), string(rsp.Body))
	}
	browserWebSocketAfterFallback, err := cdpclient.BrowserWebSocketURL(ctx, versionURL)
	require.NoError(t, err, "get browser WebSocket URL after CDP fallback")
	require.NotEqual(t, browserWebSocketAfter, browserWebSocketAfterFallback, "transient CDP failure did not fall back to restart")
	{
		cmd := exec.CommandContext(ctx, "pnpm", "exec", "tsx", "index.ts",
			"verify-title-contains",
			"--url", "https://www.sfmoma.org/",
			"--substr", "Fallback extension active",
			"--ws-url", c.CDPURL(),
			"--timeout", "45000",
		)
		cmd.Dir = getPlaywrightPath()
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "fallback extension was not active after restart: %v output=%s", err, string(out))
	}

	// A mixed batch with an enterprise extension and a permanently invalid unpacked extension
	// must verify the unpacked item after the policy-required restart, then roll back both items.
	enterpriseExtDir, err := filepath.Abs("test-extension-enterprise")
	require.NoError(t, err, "resolve enterprise extension fixture")
	enterpriseExtZip, err := zipDirToBytes(enterpriseExtDir)
	require.NoError(t, err, "zip enterprise extension")
	invalidExtDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(invalidExtDir, "manifest.json"), []byte(`{
    "manifest_version": 3,
    "name": "Missing Version Extension"
}`), 0o600))
	invalidExtZip, err := zipDirToBytes(invalidExtDir)
	require.NoError(t, err, "zip invalid extension")
	{
		client, err := c.APIClient()
		require.NoError(t, err)
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		fw, err := w.CreateFormFile("extensions.zip_file", "enterprise-ext.zip")
		require.NoError(t, err)
		_, err = io.Copy(fw, bytes.NewReader(enterpriseExtZip))
		require.NoError(t, err)
		require.NoError(t, w.WriteField("extensions.name", "mixed-enterprise-testext"))
		fw, err = w.CreateFormFile("extensions.zip_file", "invalid-ext.zip")
		require.NoError(t, err)
		_, err = io.Copy(fw, bytes.NewReader(invalidExtZip))
		require.NoError(t, err)
		require.NoError(t, w.WriteField("extensions.name", "mixed-invalid-testext"))
		require.NoError(t, w.Close())

		rsp, err := client.UploadExtensionsWithBodyWithResponse(ctx, w.FormDataContentType(), &body)
		require.NoError(t, err, "uploadExtensions mixed-batch request error")
		require.Equal(t, http.StatusInternalServerError, rsp.StatusCode(), "unexpected status: %s body=%s", rsp.Status(), string(rsp.Body))
	}
	rollbackCheck := `test ! -e /home/kernel/extensions/mixed-enterprise-testext && test ! -e /home/kernel/extensions/mixed-invalid-testext && ! grep -q mixed-invalid-testext /chromium/flags && ! grep -q mixed-enterprise-testext /etc/chromium/policies/managed/policy.json`
	_, err = execCombinedOutputWithClient(ctx, c, "sh", []string{"-c", rollbackCheck})
	require.NoError(t, err, "mixed extension state was not rolled back")
	browserWebSocketAfterRollback, err := cdpclient.BrowserWebSocketURL(ctx, versionURL)
	require.NoError(t, err, "get browser WebSocket URL after activation rollback")

	// The legacy endpoint retains its unconditional restart behavior.
	{
		client, err := c.APIClient()
		require.NoError(t, err)
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		fw, err := w.CreateFormFile("extensions.zip_file", "ext.zip")
		require.NoError(t, err)
		_, err = io.Copy(fw, bytes.NewReader(extZip))
		require.NoError(t, err)
		require.NoError(t, w.WriteField("extensions.name", "restart-testext"))
		require.NoError(t, w.Close())

		rsp, err := client.UploadExtensionsAndRestartWithBodyWithResponse(ctx, w.FormDataContentType(), &body)
		require.NoError(t, err, "uploadExtensionsAndRestart request error")
		require.Equal(t, http.StatusCreated, rsp.StatusCode(), "unexpected status: %s body=%s", rsp.Status(), string(rsp.Body))
	}

	browserWebSocketAfterRestart, err := cdpclient.BrowserWebSocketURL(ctx, versionURL)
	require.NoError(t, err, "get browser WebSocket URL after legacy extension upload")
	require.NotEqual(t, browserWebSocketAfterRollback, browserWebSocketAfterRestart, "legacy endpoint did not restart Chromium")
}

func TestScreenshotHeadless(t *testing.T) {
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

	client, err := c.APIClient()
	require.NoError(t, err)

	// Whole-screen screenshot
	{
		rsp, err := client.TakeScreenshotWithResponse(ctx, instanceoapi.TakeScreenshotJSONRequestBody{})
		require.NoError(t, err, "screenshot request error")
		require.Equal(t, http.StatusOK, rsp.StatusCode(), "unexpected status for full screenshot: %s body=%s", rsp.Status(), string(rsp.Body))
		require.True(t, isPNG(rsp.Body), "response is not PNG (len=%d)", len(rsp.Body))
	}

	// Region screenshot (safe small region)
	{
		region := instanceoapi.ScreenshotRegion{X: 0, Y: 0, Width: 50, Height: 50}
		req := instanceoapi.TakeScreenshotJSONRequestBody{Region: &region}
		rsp, err := client.TakeScreenshotWithResponse(ctx, req)
		require.NoError(t, err, "region screenshot request error")
		require.Equal(t, http.StatusOK, rsp.StatusCode(), "unexpected status for region screenshot: %s body=%s", rsp.Status(), string(rsp.Body))
		require.True(t, isPNG(rsp.Body), "region response is not PNG (len=%d)", len(rsp.Body))
	}
}

func TestScreenshotHeadful(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("docker not available: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	c := NewTestContainer(t, headfulImage)
	require.NoError(t, c.Start(ctx, ContainerConfig{
		Env: map[string]string{
			"WIDTH":  "1024",
			"HEIGHT": "768",
		},
	}), "failed to start container")
	defer c.Stop(ctx)

	require.NoError(t, c.WaitReady(ctx), "api not ready")

	client, err := c.APIClient()
	require.NoError(t, err)

	// Whole-screen screenshot
	{
		rsp, err := client.TakeScreenshotWithResponse(ctx, instanceoapi.TakeScreenshotJSONRequestBody{})
		require.NoError(t, err, "screenshot request error")
		require.Equal(t, http.StatusOK, rsp.StatusCode(), "unexpected status for full screenshot: %s body=%s", rsp.Status(), string(rsp.Body))
		require.True(t, isPNG(rsp.Body), "response is not PNG (len=%d)", len(rsp.Body))
	}

	// Region screenshot
	{
		region := instanceoapi.ScreenshotRegion{X: 0, Y: 0, Width: 80, Height: 60}
		req := instanceoapi.TakeScreenshotJSONRequestBody{Region: &region}
		rsp, err := client.TakeScreenshotWithResponse(ctx, req)
		require.NoError(t, err, "region screenshot request error")
		require.Equal(t, http.StatusOK, rsp.StatusCode(), "unexpected status for region screenshot: %s body=%s", rsp.Status(), string(rsp.Body))
		require.True(t, isPNG(rsp.Body), "region response is not PNG (len=%d)", len(rsp.Body))
	}
}

func TestInputEndpointsSmoke(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("docker not available: %v", err)
	}

	width, height := 1024, 768

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	c := NewTestContainer(t, headlessImage)
	require.NoError(t, c.Start(ctx, ContainerConfig{
		Env: map[string]string{
			"WIDTH":  strconv.Itoa(width),
			"HEIGHT": strconv.Itoa(height),
		},
	}), "failed to start container")
	defer c.Stop(ctx)

	require.NoError(t, c.WaitReady(ctx), "api not ready")

	client, err := c.APIClient()
	require.NoError(t, err)

	// press_key: tap Return
	{
		rsp, err := client.PressKeyWithResponse(ctx, instanceoapi.PressKeyJSONRequestBody{Keys: []string{"Return"}})
		require.NoError(t, err, "press_key request error")
		require.Equal(t, http.StatusOK, rsp.StatusCode(), "unexpected status for press_key: %s body=%s", rsp.Status(), string(rsp.Body))
	}

	// scroll: small vertical and horizontal ticks at center
	cx, cy := width/2, height/2
	{
		rsp, err := client.ScrollWithResponse(ctx, instanceoapi.ScrollJSONRequestBody{X: cx, Y: cy, DeltaX: lo.ToPtr(2), DeltaY: lo.ToPtr(-3)})
		require.NoError(t, err, "scroll request error")
		require.Equal(t, http.StatusOK, rsp.StatusCode(), "unexpected status for scroll: %s body=%s", rsp.Status(), string(rsp.Body))
	}
	// drag_mouse: simple short drag path
	{
		rsp, err := client.DragMouseWithResponse(ctx, instanceoapi.DragMouseJSONRequestBody{
			Path: [][]int{{cx - 10, cy - 10}, {cx + 10, cy + 10}},
		})
		require.NoError(t, err, "drag_mouse request error")
		require.Equal(t, http.StatusOK, rsp.StatusCode(), "unexpected status for drag_mouse: %s body=%s", rsp.Status(), string(rsp.Body))
	}
}

// isPNG returns true if data starts with the PNG magic header
func isPNG(data []byte) bool {
	if len(data) < 8 {
		return false
	}
	sig := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}
	for i := 0; i < 8; i++ {
		if data[i] != sig[i] {
			return false
		}
	}
	return true
}

// RemoteExecError represents a non-zero exit from a remote exec, exposing exit code and combined output
type RemoteExecError struct {
	Command  string
	Args     []string
	ExitCode int
	Output   string
}

func (e *RemoteExecError) Error() string {
	return fmt.Sprintf("remote exec %s exited with code %d", e.Command, e.ExitCode)
}

// execCombinedOutput runs a command via the remote API and returns combined stdout+stderr and an error if exit code != 0
func execCombinedOutput(ctx context.Context, c *TestContainer, command string, args []string) (string, error) {
	client, err := c.APIClient()
	if err != nil {
		return "", err
	}

	req := instanceoapi.ProcessExecJSONRequestBody{
		Command: command,
		Args:    &args,
	}

	rsp, err := client.ProcessExecWithResponse(ctx, req)
	if err != nil {
		return "", err
	}
	if rsp.JSON200 == nil {
		return "", fmt.Errorf("remote exec failed: %s body=%s", rsp.Status(), string(rsp.Body))
	}

	var stdout, stderr string
	if rsp.JSON200.StdoutB64 != nil && *rsp.JSON200.StdoutB64 != "" {
		if b, decErr := base64.StdEncoding.DecodeString(*rsp.JSON200.StdoutB64); decErr == nil {
			stdout = string(b)
		}
	}
	if rsp.JSON200.StderrB64 != nil && *rsp.JSON200.StderrB64 != "" {
		if b, decErr := base64.StdEncoding.DecodeString(*rsp.JSON200.StderrB64); decErr == nil {
			stderr = string(b)
		}
	}
	combined := stdout + stderr

	exitCode := 0
	if rsp.JSON200.ExitCode != nil {
		exitCode = *rsp.JSON200.ExitCode
	}
	if exitCode != 0 {
		return combined, &RemoteExecError{Command: command, Args: args, ExitCode: exitCode, Output: combined}
	}
	return combined, nil
}

// zipDirToBytes zips the contents of dir (no extra top-level folder) to bytes
func zipDirToBytes(dir string) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	defer zw.Close()

	// Walk dir
	root := filepath.Clean(dir)
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if info.IsDir() {
			_, err := zw.Create(rel + "/")
			return err
		}
		fh, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		fh.Name = rel
		fh.Method = zip.Deflate
		w, err := zw.CreateHeader(fh)
		if err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(w, f)
		f.Close()
		return copyErr
	})
	if err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// getXvfbResolution extracts the Xvfb resolution from the ps aux output
// It looks for the Xvfb command line which contains "-screen 0 WIDTHxHEIGHTx24"
func getXvfbResolution(ctx context.Context, c *TestContainer) (width, height int, err error) {
	// Get ps aux output
	stdout, err := execCombinedOutput(ctx, c, "ps", []string{"aux"})
	if err != nil {
		return 0, 0, fmt.Errorf("failed to execute ps aux: %w, output: %s", err, stdout)
	}

	// Look for Xvfb line
	// Expected format: "root ... Xvfb :1 -screen 0 1920x1080x24 ..."
	lines := strings.Split(stdout, "\n")
	for _, line := range lines {
		if !strings.Contains(line, "Xvfb") {
			continue
		}

		// Parse the screen parameter
		// Look for pattern: "-screen 0 WIDTHxHEIGHTx24"
		fields := strings.Fields(line)
		for i, field := range fields {
			if field == "-screen" && i+2 < len(fields) {
				// Next field should be "0", and the one after should be the resolution
				screenSpec := fields[i+2]

				// Parse WIDTHxHEIGHTx24
				parts := strings.Split(screenSpec, "x")
				if len(parts) >= 2 {
					w, err := strconv.Atoi(parts[0])
					if err != nil {
						return 0, 0, fmt.Errorf("failed to parse width from %q: %w", screenSpec, err)
					}
					h, err := strconv.Atoi(parts[1])
					if err != nil {
						return 0, 0, fmt.Errorf("failed to parse height from %q: %w", screenSpec, err)
					}
					return w, h, nil
				}
			}
		}
	}

	return 0, 0, fmt.Errorf("Xvfb process not found in ps aux output")
}

// waitForXvfbResolution polls getXvfbResolution until it reports the expected
// dimensions or the timeout expires. This accounts for background Xvfb
// restarts that happen asynchronously after a CDP fast-path viewport resize.
func waitForXvfbResolution(t *testing.T, ctx context.Context, c *TestContainer, wantW, wantH int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		w, h, err := getXvfbResolution(ctx, c)
		if err == nil && w == wantW && h == wantH {
			t.Logf("xvfb_resolution: %dx%d (matches)", w, h)
			return
		}
		if time.Now().After(deadline) {
			if err != nil {
				require.NoError(t, err, "timed out waiting for Xvfb resolution %dx%d", wantW, wantH)
			}
			require.Equal(t, wantW, w, "timed out: expected Xvfb width %d, got %d", wantW, w)
			require.Equal(t, wantH, h, "timed out: expected Xvfb height %d, got %d", wantH, h)
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// TestCDPTargetCreation tests that headless browsers can create new targets via CDP.
func TestCDPTargetCreation(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("docker not available: %v", err)
	}

	width, height := 1024, 768

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	c := NewTestContainer(t, headlessImage)
	require.NoError(t, c.Start(ctx, ContainerConfig{
		Env: map[string]string{
			"WIDTH":  strconv.Itoa(width),
			"HEIGHT": strconv.Itoa(height),
		},
	}), "failed to start container")
	defer c.Stop(ctx)

	require.NoError(t, c.WaitReady(ctx), "api not ready")
	require.NoError(t, c.WaitDevTools(ctx), "CDP endpoint not ready")

	// Wait for Chromium to be fully initialized by checking if CDP responds
	t.Log("waiting for Chromium to be fully ready")
	targets, err := listCDPTargets(ctx, c)
	require.NoError(t, err, "failed to list CDP targets")

	// Use CDP HTTP API to list targets (avoids Playwright's implicit page creation)
	t.Log("listing initial targets via CDP HTTP API")
	initialPageCount := 0
	for _, target := range targets {
		if targetType, ok := target["type"].(string); ok && targetType == "page" {
			initialPageCount++
		}
	}
	t.Logf("initial_page_count=%d, total_targets=%d", initialPageCount, len(targets))

	// Headless browser should start with at least 1 page target.
	// If --no-startup-window is enabled, the browser will start with 0 pages,
	// which will cause Target.createTarget to fail with "no browser is open (-32000)".
	require.GreaterOrEqual(t, initialPageCount, 1,
		"headless browser should start with at least 1 page target (got %d). "+
			"This usually means --no-startup-window flag is enabled in wrapper.sh, "+
			"which causes browsers to start without any pages.", initialPageCount)
}

// listCDPTargets lists all CDP targets via the HTTP API (inside the container)
func listCDPTargets(ctx context.Context, c *TestContainer) ([]map[string]interface{}, error) {
	// Use the internal CDP HTTP endpoint (port 9223) inside the container
	stdout, err := execCombinedOutput(ctx, c, "curl", []string{"-s", "http://localhost:9223/json/list"})
	if err != nil {
		return nil, fmt.Errorf("curl failed: %w, output: %s", err, stdout)
	}

	var targets []map[string]interface{}
	if err := json.Unmarshal([]byte(stdout), &targets); err != nil {
		return nil, fmt.Errorf("failed to parse targets JSON: %w, output: %s", err, stdout)
	}

	return targets, nil
}

func TestWebBotAuthInstallation(t *testing.T) {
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

	// Build mock web-bot-auth extension zip in-memory
	extDir := t.TempDir()

	// Create manifest with webRequest permissions to trigger enterprise policy requirement
	manifest := map[string]interface{}{
		"manifest_version": 3,
		"version":          "1.0.0",
		"name":             "Web Bot Auth Mock",
		"description":      "Mock web-bot-auth extension for testing",
		"permissions":      []string{"webRequest", "webRequestBlocking"},
		"host_permissions": []string{"<all_urls>"},
	}
	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	require.NoError(t, err, "marshal manifest")

	err = os.WriteFile(filepath.Join(extDir, "manifest.json"), manifestJSON, 0600)
	require.NoError(t, err, "write manifest")

	// Create update.xml required for enterprise policy
	updateXMLContent := `<?xml version="1.0" encoding="UTF-8"?>
<gupdate xmlns="http://www.google.com/update2/response" protocol="2.0">
  <app appid="aaaabbbbccccddddeeeeffffgggghhhh">
    <updatecheck codebase="http://localhost:10001/extensions/web-bot-auth/web-bot-auth.crx" version="1.0.0"/>
  </app>
</gupdate>`

	err = os.WriteFile(filepath.Join(extDir, "update.xml"), []byte(updateXMLContent), 0600)
	require.NoError(t, err, "write update.xml")

	// Create a minimal .crx file (just needs to exist for the test)
	err = os.WriteFile(filepath.Join(extDir, "web-bot-auth.crx"), []byte("mock crx content"), 0600)
	require.NoError(t, err, "write .crx")

	extZip, err := zipDirToBytes(extDir)
	require.NoError(t, err, "zip ext")

	// Upload extension using the API
	{
		client, err := c.APIClient()
		require.NoError(t, err)
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		fw, err := w.CreateFormFile("extensions.zip_file", "web-bot-auth.zip")
		require.NoError(t, err)
		_, err = io.Copy(fw, bytes.NewReader(extZip))
		require.NoError(t, err)
		err = w.WriteField("extensions.name", "web-bot-auth")
		require.NoError(t, err)
		err = w.Close()
		require.NoError(t, err)

		t.Log("uploading web-bot-auth extension")
		start := time.Now()
		rsp, err := client.UploadExtensionsAndRestartWithBodyWithResponse(ctx, w.FormDataContentType(), &body)
		elapsed := time.Since(start)
		require.NoError(t, err, "uploadExtensionsAndRestart request error")
		require.Equal(t, http.StatusCreated, rsp.StatusCode(), "unexpected status: %s body=%s", rsp.Status(), string(rsp.Body))
		t.Logf("extension uploaded in %s", elapsed.String())
	}

	// Verify the policy.json file contains the correct web-bot-auth configuration
	{
		t.Log("reading policy.json")
		policyContent, err := execCombinedOutput(ctx, c, "cat", []string{"/etc/chromium/policies/managed/policy.json"})
		require.NoError(t, err, "failed to read policy.json")

		t.Logf("policy_content: %s", policyContent)

		var policy map[string]interface{}
		err = json.Unmarshal([]byte(policyContent), &policy)
		require.NoError(t, err, "failed to parse policy.json")

		maxConnectionsPerProxy, ok := policy["MaxConnectionsPerProxy"].(float64)
		require.True(t, ok, "MaxConnectionsPerProxy not found in policy.json")
		require.Equal(t, float64(16), maxConnectionsPerProxy, "unexpected MaxConnectionsPerProxy value")

		// Check ExtensionInstallForcelist exists
		extensionInstallForcelist, ok := policy["ExtensionInstallForcelist"].([]interface{})
		require.True(t, ok, "ExtensionInstallForcelist not found in policy.json")
		require.GreaterOrEqual(t, len(extensionInstallForcelist), 1, "ExtensionInstallForcelist should have at least 1 entry")

		// Find the web-bot-auth entry in the forcelist
		var webBotAuthEntry string
		for _, entry := range extensionInstallForcelist {
			if entryStr, ok := entry.(string); ok && strings.Contains(entryStr, "web-bot-auth") {
				webBotAuthEntry = entryStr
				break
			}
		}
		require.NotEmpty(t, webBotAuthEntry, "web-bot-auth entry not found in ExtensionInstallForcelist")

		// Verify the entry format: "extension-id;update_url"
		parts := strings.Split(webBotAuthEntry, ";")
		require.Len(t, parts, 2, "expected web-bot-auth entry to have format 'extension-id;update_url'")

		extensionID := parts[0]
		updateURL := parts[1]

		t.Logf("extension_id=%s, update_url=%s", extensionID, updateURL)
		t.Log("web-bot-auth policy verified successfully")
	}

	// Verify the extension directory exists
	{
		t.Log("checking extension directory")
		dirList, err := execCombinedOutput(ctx, c, "ls", []string{"-la", "/home/kernel/extensions/web-bot-auth/"})
		require.NoError(t, err, "failed to list extension directory")
		t.Logf("extension_directory_contents: %s", dirList)

		// Verify manifest.json exists (uploaded as part of the extension)
		manifestContent, err := execCombinedOutput(ctx, c, "cat", []string{"/home/kernel/extensions/web-bot-auth/manifest.json"})
		require.NoError(t, err, "failed to read manifest.json")
		require.Contains(t, manifestContent, "Web Bot Auth Mock", "manifest.json should contain extension name")

		t.Log("extension directory verified successfully")
	}
}
