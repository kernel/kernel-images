//go:build linux

package api

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strconv"
	"strings"
	"syscall"
)

var (
	termSignal = syscall.SIGTERM
	killSignal = syscall.SIGKILL
)

// configureChildProcessCmd puts an API-owned child (Browser REPL or Playwright
// daemon) in its own process group with parent-death signaling, and drops
// privileges to username when the API runs as root and RUN_AS_ROOT is not
// enabled (matching chromium-launcher).
func configureChildProcessCmd(cmd *exec.Cmd, username string) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
	runAsRoot := strings.EqualFold(strings.TrimSpace(os.Getenv("RUN_AS_ROOT")), "true")
	return applyChildProcessUser(cmd, username, os.Geteuid(), runAsRoot, user.Lookup)
}

func applyChildProcessUser(
	cmd *exec.Cmd,
	username string,
	euid int,
	runAsRoot bool,
	lookup func(string) (*user.User, error),
) error {
	if username == "" || runAsRoot || euid != 0 {
		return nil
	}

	u, err := lookup(username)
	if err != nil {
		return fmt.Errorf("lookup user %q: %w", username, err)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return fmt.Errorf("invalid uid %q for user %q: %w", u.Uid, username, err)
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return fmt.Errorf("invalid gid %q for user %q: %w", u.Gid, username, err)
	}

	groupIDs, err := u.GroupIds()
	if err != nil {
		return fmt.Errorf("lookup groups for user %q: %w", username, err)
	}
	groups := make([]uint32, 0, len(groupIDs))
	for _, idStr := range groupIDs {
		g, err := strconv.ParseUint(idStr, 10, 32)
		if err != nil {
			return fmt.Errorf("invalid group id %q for user %q: %w", idStr, username, err)
		}
		groups = append(groups, uint32(g))
	}

	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Credential = &syscall.Credential{
		Uid:    uint32(uid),
		Gid:    uint32(gid),
		Groups: groups,
	}

	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env,
		"USER="+u.Username,
		"LOGNAME="+u.Username,
	)
	if u.HomeDir != "" {
		cmd.Env = append(cmd.Env, "HOME="+u.HomeDir)
	}
	return nil
}

func signalChildProcessGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return syscall.Kill(-cmd.Process.Pid, sig)
}
