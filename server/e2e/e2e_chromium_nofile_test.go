package e2e

import (
	"context"
	"net/http"
	"testing"
	"time"

	instanceoapi "github.com/kernel/kernel-images/server/lib/oapi"
	"github.com/stretchr/testify/require"
)

func TestChromiumRendererOpenFiles(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	c := NewTestContainer(t, headlessImage)
	require.NoError(t, c.Start(ctx, ContainerConfig{}))
	defer c.Stop(ctx)
	require.NoError(t, c.WaitReady(ctx))

	// Docker often starts with a much higher limit than the browser guest.
	execTrimmed(t, ctx, c, "sh", "-ec", `
		prlimit --pid "$(supervisorctl pid)" --nofile=1024:4096
		supervisorctl restart chromium
	`)
	require.NoError(t, c.WaitBrowser(ctx))
	client, err := c.APIClient()
	require.NoError(t, err)

	// OPFS sync access handles keep real file descriptors open in the renderer.
	rsp, err := client.ExecutePlaywrightCodeWithResponse(ctx, nil, instanceoapi.ExecutePlaywrightCodeJSONRequestBody{Code: `
		await page.route('http://localhost/', route => route.fulfill({contentType: 'text/html', body: '<title>ready</title>'}));
		await page.goto('http://localhost/');
		return await page.evaluate(() => new Promise((resolve, reject) => {
			async function openFiles() {
				const root = await navigator.storage.getDirectory();
				const handles = [];
				for (let i = 0; i < 1100; i++) {
					const file = await root.getFileHandle(String(i), {create: true});
					handles.push(await file.createSyncAccessHandle());
				}
				postMessage(handles.length);
			}
			const script = '(' + openFiles.toString() + ')().catch(e => postMessage(e.message))';
			const worker = new Worker(URL.createObjectURL(new Blob([script], {type: 'text/javascript'})));
			worker.onerror = e => reject(new Error(e.message));
			worker.onmessage = e => resolve(e.data);
		}));
	`})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rsp.StatusCode(), "%s", rsp.Body)
	require.NotNil(t, rsp.JSON200)
	require.True(t, rsp.JSON200.Success, "%s", rsp.Body)
	require.EqualValues(t, 1100, rsp.JSON200.Result)
}
