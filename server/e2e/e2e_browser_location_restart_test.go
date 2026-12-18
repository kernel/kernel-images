package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/kernel/kernel-images/server/lib/browserlocation"
	"github.com/kernel/kernel-images/server/lib/oapi"
	"github.com/stretchr/testify/require"
)

func TestLocationPUTWhileChromiumStopped(t *testing.T) {
	requireKernelBrowser(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := NewTestContainer(t, headlessImage)
	require.NoError(t, c.Start(ctx, ContainerConfig{}))
	defer c.Stop(ctx)
	require.NoError(t, c.WaitReady(ctx))
	require.NoError(t, c.WaitDevTools(ctx))
	client, err := c.APIClient()
	require.NoError(t, err)
	saved := oapi.BrowserLocationBundle{Generation: 1, Timezone: "Europe/London", Locale: "en-GB", Languages: []string{"en-GB", "en"}}
	next := oapi.BrowserLocationBundle{Generation: 2, Timezone: "Europe/Berlin", Locale: "de-DE", Languages: []string{"de-DE", "de"}}
	put, err := client.SetBrowserLocationWithResponse(ctx, saved)
	require.NoError(t, err)
	require.NotNil(t, put.JSON200, string(put.Body))

	// Hold the managed restart between supervisor stop and start, without pausing the API.
	code, out, err := c.Exec(ctx, []string{"sh", "-ec", `ctl=$(command -v supervisorctl)
 mv "$ctl" "$ctl.real"
 cat >"$ctl" <<'SH'
#!/bin/sh
if [ "$3 $4" = 'start chromium' ]; then
  touch /tmp/starting-chromium
  while [ ! -e /tmp/resume-chromium ]; do sleep 0.05; done
fi
exec "$0.real" "$@"
SH
 chmod +x "$ctl"`})
	require.NoError(t, err)
	require.Zero(t, code, out)
	restart := make(chan error, 1)
	go func() {
		resp, err := client.PatchChromiumFlagsWithResponse(ctx, oapi.PatchChromiumFlagsJSONRequestBody{Flags: []string{"--hide-crash-restore-bubble"}})
		if err == nil && resp.StatusCode() != http.StatusOK {
			err = fmt.Errorf("restart: %s: %s", resp.Status(), resp.Body)
		}
		restart <- err
	}()
	require.Eventually(t, func() bool {
		code, _, err := c.Exec(ctx, []string{"test", "-e", "/tmp/starting-chromium"})
		return err == nil && code == 0
	}, 30*time.Second, 100*time.Millisecond)
	code, out, err = c.Exec(ctx, []string{"supervisorctl", "-c", "/etc/supervisor/supervisord.conf", "status", "chromium"})
	require.NoError(t, err)
	require.Contains(t, out, "STOPPED")
	done := make(chan error, 1)
	go func() {
		resp, err := client.SetBrowserLocationWithResponse(ctx, next)
		if err == nil && (resp.JSON200 == nil || resp.JSON200.Applied == nil || resp.JSON200.Applied.Generation != next.Generation) {
			err = fmt.Errorf("PUT: %s: %s", resp.Status(), resp.Body)
		}
		done <- err
	}()
	require.Eventually(t, func() bool {
		resp, err := client.GetBrowserLocationWithResponse(ctx)
		return err == nil && resp.JSON200 != nil && resp.JSON200.Accepted != nil && resp.JSON200.Accepted.Generation == next.Generation && resp.JSON200.Applied == nil
	}, 3*time.Second, 50*time.Millisecond, "the stopped browser must not prevent acceptance")
	readSaved := func() *browserlocation.AcceptedLocation {
		data, err := execCombinedOutput(ctx, c, "cat", []string{"/run/kernel/browser-location.json"})
		require.NoError(t, err)
		var state browserlocation.State
		require.NoError(t, json.Unmarshal([]byte(data), &state))
		require.NotNil(t, state.StartupLocation())
		return state.StartupLocation()
	}
	require.Equal(t, saved.Generation, readSaved().Generation)
	select {
	case err := <-done:
		t.Fatalf("PUT returned before Chromium restarted: %v", err)
	case <-time.After(6500 * time.Millisecond): // longer than the old shared six-second budget
	}
	code, out, err = c.Exec(ctx, []string{"touch", "/tmp/resume-chromium"})
	require.NoError(t, err)
	require.Zero(t, code, out)
	require.NoError(t, <-restart)
	require.NoError(t, <-done)
	require.Equal(t, next.Generation, readSaved().Generation)
}
