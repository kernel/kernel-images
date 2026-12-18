package api

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/kernel/kernel-images/server/lib/cdpclient"
	"github.com/kernel/kernel-images/server/lib/logger"
	"github.com/kernel/kernel-images/server/lib/x11"
)

const (
	desktopBackgroundScript = "/usr/local/bin/set-desktop-background.sh"
	openboxSupervisorConf   = "/etc/supervisor/conf.d/services/openbox.conf"
)

func (s *ApiService) openboxConfigFile() string {
	if s.openboxConfigPath != "" {
		return s.openboxConfigPath
	}
	if _, err := os.Stat(openboxSupervisorConf); err != nil {
		return ""
	}
	return x11.DefaultOpenboxConfigPath
}

func (s *ApiService) seedConvergedWorkAreaBaseline(ctx context.Context, width, height int) {
	if s.convergedWorkArea != ([4]int{}) || width <= 0 || height <= 0 {
		return
	}
	if s.applyOpenboxMarginsFn == nil {
		display := s.resolveDisplayFromEnv()
		if gotX, gotY, gotW, gotH, ok := x11.WorkAreaContext(ctx, display, 250*time.Millisecond); ok {
			s.convergedWorkArea = [4]int{gotX, gotY, gotW, gotH}
			return
		}
	}
	m := x11.DesktopMargins(width, height)
	x, y, w, h := m.WorkArea(width, height)
	s.convergedWorkArea = [4]int{x, y, w, h}
}

func (s *ApiService) desktopNeedsRepair(ctx context.Context, width, height int) bool {
	if s.pendingRefreshRestart || s.pendingForceMaximize {
		return true
	}
	if width <= 0 || height <= 0 || s.detectDisplayMode(ctx) != "xorg" || s.openboxConfigFile() == "" {
		return false
	}
	if s.pendingWorkAreaSeed {
		return true
	}
	margins := x11.DesktopMargins(width, height)
	wantX, wantY, wantW, wantH := margins.WorkArea(width, height)
	target := [4]int{wantX, wantY, wantW, wantH}
	if s.convergedWorkArea != [4]int{} && s.convergedWorkArea != target {
		return true
	}
	if s.applyOpenboxMarginsFn == nil {
		display := s.resolveDisplayFromEnv()
		if gotX, gotY, gotW, gotH, ok := x11.WorkAreaContext(ctx, display, 250*time.Millisecond); ok {
			if [4]int{gotX, gotY, gotW, gotH} != target {
				return true
			}
		}
	}
	return false
}

func (s *ApiService) retryDesktopBackgroundRepaintIfNeeded() {
	if !s.bgRepaintFailed.Load() {
		return
	}
	cfgPath := s.openboxConfigFile()
	if cfgPath == "" {
		return
	}
	s.scheduleDesktopBackgroundRepaint(s.resolveDisplayFromEnv(), cfgPath)
}

// syncDesktopMargins updates Openbox's <margins> for the given display
// dimensions, reconfigures Openbox so _NET_WORKAREA converges, and schedules a
// serialized background repaint when margins or resolution change. No-op when
// Openbox is not configured.
func (s *ApiService) syncDesktopMargins(ctx context.Context, width, height int, repaintBackground bool) (bool, int, int, int, int, error) {
	margins := x11.DesktopMargins(width, height)
	wantX, wantY, wantW, wantH := margins.WorkArea(width, height)
	if width <= 0 || height <= 0 {
		return false, wantX, wantY, wantW, wantH, nil
	}
	if s.detectDisplayMode(ctx) != "xorg" {
		return false, wantX, wantY, wantW, wantH, nil
	}
	cfgPath := s.openboxConfigFile()
	if cfgPath == "" {
		return false, wantX, wantY, wantW, wantH, nil
	}

	s.seedConvergedWorkAreaBaseline(ctx, width, height)
	target := [4]int{wantX, wantY, wantW, wantH}
	if s.convergedWorkArea != target {
		s.pendingWorkAreaSeed = true
	}

	log := logger.FromContext(ctx)
	display := s.resolveDisplayFromEnv()
	applyFn := s.applyOpenboxMarginsFn
	if applyFn == nil {
		applyFn = x11.ApplyOpenboxMargins
	}
	changed, err := applyFn(ctx, display, cfgPath, margins, width, height)
	if err != nil {
		s.pendingWorkAreaSeed = true
		log.Error("failed to apply openbox margins", "error", err, "width", width, "height", height)
		return false, wantX, wantY, wantW, wantH, err
	}
	if changed {
		s.pendingWorkAreaSeed = true
	}
	if changed || repaintBackground || s.bgRepaintFailed.Load() {
		s.scheduleDesktopBackgroundRepaint(display, cfgPath)
	}
	return changed, wantX, wantY, wantW, wantH, nil
}

func (s *ApiService) scheduleDesktopBackgroundRepaint(display, cfgPath string) {
	gen := s.bgRepaintGen.Add(1)
	go func() {
		s.bgRepaintMu.Lock()
		defer s.bgRepaintMu.Unlock()
		if s.bgRepaintGen.Load() != gen {
			return
		}
		var err error
		if s.repaintBackgroundFn != nil {
			err = s.repaintBackgroundFn(display)
		} else {
			err = repaintDesktopBackground(display, cfgPath)
		}
		s.bgRepaintFailed.Store(err != nil)
	}()
}

func (s *ApiService) convergeWindowToWorkArea(ctx context.Context, wantX, wantY, wantW, wantH int, marginsChanged, forceMaximize bool) error {
	target := [4]int{wantX, wantY, wantW, wantH}
	workAreaChanged := marginsChanged || s.pendingWorkAreaSeed || (s.convergedWorkArea != [4]int{} && s.convergedWorkArea != target)
	prev := s.convergedWorkArea

	var err error
	if s.convergeWindowWorkAreaFn != nil {
		err = s.convergeWindowWorkAreaFn(ctx, prev, wantX, wantY, wantW, wantH, workAreaChanged, forceMaximize)
	} else {
		err = s.withCDPClient(ctx, func(cdpCtx context.Context, client *cdpclient.Client) error {
			return client.ConvergeWindowWorkArea(cdpCtx, prev, wantX, wantY, wantW, wantH, workAreaChanged, forceMaximize)
		})
	}
	if err != nil {
		if workAreaChanged {
			s.pendingWorkAreaSeed = true
		}
		return err
	}
	s.convergedWorkArea = target
	s.pendingWorkAreaSeed = false
	if forceMaximize {
		s.pendingForceMaximize = false
	}
	return nil
}

func repaintDesktopBackground(display, cfgPath string) error {
	info, err := os.Stat(desktopBackgroundScript)
	if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, desktopBackgroundScript)
	cmd.Env = append(os.Environ(), "DISPLAY="+display, "OPENBOX_RC_XML="+cfgPath, "SKIP_SOLID_BASE=1", "BG_TIMEOUT=3")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return cmd.Run()
}
