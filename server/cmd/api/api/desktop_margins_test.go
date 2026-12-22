package api

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kernel/kernel-images/server/lib/x11"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncDesktopMarginsAndCoalesceRepaint(t *testing.T) {
	t.Setenv("KERNEL_DESKTOP_LAYOUT", "")

	origXvfb := xvfbSupervisorConf
	xvfbSupervisorConf = filepath.Join(t.TempDir(), "absent-xvfb.conf")
	t.Cleanup(func() { xvfbSupervisorConf = origXvfb })

	svc := &ApiService{}
	rcPath := filepath.Join(t.TempDir(), "rc.xml")
	require.NoError(t, os.WriteFile(rcPath, []byte("<openbox_config>\n</openbox_config>\n"), 0o644))
	svc.openboxConfigPath = rcPath

	var applied x11.Margins
	repaintDone := make(chan string, 1)
	svc.applyOpenboxMarginsFn = func(ctx context.Context, display, configPath string, m x11.Margins, rootW, rootH int) (bool, error) {
		applied = m
		return x11.WriteOpenboxMargins(configPath, m)
	}
	svc.repaintBackgroundFn = func(display string) error {
		select {
		case repaintDone <- display:
		default:
		}
		return nil
	}

	changed, wantX, wantY, wantW, wantH, err := svc.syncDesktopMargins(context.Background(), 1920, 1080, false)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, x11.Margins{Top: 32, Bottom: 0, Left: 66, Right: 0}, applied)
	assert.Equal(t, [4]int{66, 32, 1854, 1048}, [4]int{wantX, wantY, wantW, wantH})

	select {
	case <-repaintDone:
	case <-time.After(time.Second):
		t.Fatal("expected background repaint after margin change")
	}

	var calls atomic.Int32
	svc.repaintBackgroundFn = func(display string) error {
		calls.Add(1)
		return nil
	}
	svc.bgRepaintMu.Lock()
	svc.scheduleDesktopBackgroundRepaint(":1", rcPath)
	svc.scheduleDesktopBackgroundRepaint(":1", rcPath)
	svc.scheduleDesktopBackgroundRepaint(":1", rcPath)
	svc.bgRepaintMu.Unlock()

	require.Eventually(t, func() bool {
		return calls.Load() == 1
	}, time.Second, 10*time.Millisecond)
}
