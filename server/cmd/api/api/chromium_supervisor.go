package api

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/kernel/kernel-images/server/lib/logger"
	"github.com/kernel/kernel-images/server/lib/supervisor"
)

// chromiumSupervisorSocket returns the Unix socket supervisorctl is configured
// to use. Tests replace it.
var chromiumSupervisorSocket = func() (string, bool) {
	return supervisor.SocketFromConfig(supervisorCtlConf)
}

// runChromiumSupervisor starts or stops Chromium through supervisord's XML-RPC
// socket and waits for supervisord to finish the transition. It runs
// supervisorctl only when the socket cannot be reached, so a request that may
// have reached supervisord is never sent twice.
func runChromiumSupervisor(ctx context.Context, verb string) error {
	log := logger.FromContext(ctx)
	if socket, ok := chromiumSupervisorSocket(); ok {
		client := &supervisor.Client{SocketPath: socket}
		var err error
		switch verb {
		case "start":
			err = client.StartProcess(ctx, "chromium")
		case "stop":
			err = client.StopProcess(ctx, "chromium")
		default:
			return fmt.Errorf("unsupported supervisor verb %q", verb)
		}
		if !errors.Is(err, supervisor.ErrUnavailable) {
			return err
		}
		log.Warn("supervisord socket unavailable, using supervisorctl", "verb", verb, "error", err)
	}
	out, err := exec.CommandContext(ctx, "supervisorctl", supervisorctlArgv(verb, "chromium")...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// chromiumSupervisorStatus returns Chromium's supervisord state name and a
// human-readable status line.
func chromiumSupervisorStatus(ctx context.Context) (string, string, error) {
	cmdCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if socket, ok := chromiumSupervisorSocket(); ok {
		state, err := (&supervisor.Client{SocketPath: socket}).ProcessState(cmdCtx, "chromium")
		if err == nil {
			return state, "chromium " + state, nil
		}
		if !errors.Is(err, supervisor.ErrUnavailable) {
			return "", "", err
		}
	}
	out, err := exec.CommandContext(cmdCtx, "supervisorctl", supervisorctlArgv("status", "chromium")...).CombinedOutput()
	text := strings.TrimSpace(string(out))
	fields := strings.Fields(text)
	if len(fields) >= 2 {
		return fields[1], text, nil
	}
	if err != nil {
		return "", text, err
	}
	return "", text, fmt.Errorf("unexpected supervisorctl status output: %q", text)
}
