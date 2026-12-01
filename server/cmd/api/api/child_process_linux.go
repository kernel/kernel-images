//go:build linux

package api

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

var (
	termSignal = syscall.SIGTERM
	killSignal = syscall.SIGKILL
)

// configureChildProcessCmd puts an API-owned child (Browser REPL or Playwright
// daemon) in its own process group so a reset or timeout also terminates its
// subprocesses. Parent-death signaling stops the child if the API process
// exits unexpectedly.
func configureChildProcessCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
}

// configureChildProcessUser drops privileges to username when the API runs as
// root and RUN_AS_ROOT is not enabled, matching how chromium-launcher runs
// Chromium. When already non-root (e.g., local unit tests) or when
// RUN_AS_ROOT=true, the child inherits the API's current credentials.
func configureChildProcessUser(cmd *exec.Cmd, username string) error {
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

	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	cmd.Env = withUserEnv(env, u.Username, u.HomeDir)
	return nil
}

func withUserEnv(env []string, username, homeDir string) []string {
	overrides := map[string]string{
		"USER":     username,
		"LOGNAME":  username,
		"USERNAME": username,
	}
	if homeDir != "" {
		overrides["HOME"] = homeDir
		overrides["XDG_CONFIG_HOME"] = filepath.Join(homeDir, ".config")
		overrides["XDG_CACHE_HOME"] = filepath.Join(homeDir, ".cache")
	}

	out := make([]string, 0, len(env)+len(overrides))
	for _, kv := range env {
		key, _, ok := strings.Cut(kv, "=")
		if ok {
			if _, replace := overrides[key]; replace {
				continue
			}
		}
		out = append(out, kv)
	}
	for _, key := range []string{"USER", "LOGNAME", "USERNAME", "HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		if val, ok := overrides[key]; ok {
			out = append(out, key+"="+val)
		}
	}
	return out
}

func signalChildProcessGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return syscall.Kill(-cmd.Process.Pid, sig)
}
