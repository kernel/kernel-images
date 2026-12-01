//go:build linux

package api

import (
	"errors"
	"os/exec"
	"os/user"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// effectiveEnv collapses an env slice with os/exec's last-value-wins semantics.
func effectiveEnv(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	return out
}

func TestApplyChildProcessUserDropsPrivileges(t *testing.T) {
	cmd := exec.Command("node", "daemon.js")
	cmd.Env = []string{
		"PATH=/usr/bin",
		"HOME=/root",
		"USER=root",
		"LOGNAME=root",
		"PLAYWRIGHT_DAEMON_SOCKET=/tmp/pw.sock",
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}

	err := applyChildProcessUser(cmd, "kernel", 0, false, func(name string) (*user.User, error) {
		require.Equal(t, "kernel", name)
		return &user.User{
			Uid:      "1000",
			Gid:      "1000",
			Username: "kernel",
			HomeDir:  "/home/kernel",
		}, nil
	})
	require.NoError(t, err)

	require.NotNil(t, cmd.SysProcAttr)
	assert.True(t, cmd.SysProcAttr.Setpgid)
	assert.Equal(t, syscall.SIGKILL, cmd.SysProcAttr.Pdeathsig)
	require.NotNil(t, cmd.SysProcAttr.Credential)
	assert.Equal(t, uint32(1000), cmd.SysProcAttr.Credential.Uid)
	assert.Equal(t, uint32(1000), cmd.SysProcAttr.Credential.Gid)
	assert.Contains(t, cmd.SysProcAttr.Credential.Groups, uint32(1000))

	env := effectiveEnv(cmd.Env)
	assert.Equal(t, "/usr/bin", env["PATH"])
	assert.Equal(t, "/tmp/pw.sock", env["PLAYWRIGHT_DAEMON_SOCKET"])
	assert.Equal(t, "/home/kernel", env["HOME"])
	assert.Equal(t, "kernel", env["USER"])
	assert.Equal(t, "kernel", env["LOGNAME"])
}

func TestApplyChildProcessUserSkipsWhenRunAsRootOrNonRoot(t *testing.T) {
	failLookup := func(string) (*user.User, error) {
		t.Fatal("lookup should not be called")
		return nil, nil
	}

	t.Run("runAsRoot", func(t *testing.T) {
		cmd := exec.Command("node", "daemon.js")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
		require.NoError(t, applyChildProcessUser(cmd, "kernel", 0, true, failLookup))
		assert.Nil(t, cmd.SysProcAttr.Credential)
	})

	t.Run("nonRootEUID", func(t *testing.T) {
		cmd := exec.Command("node", "daemon.js")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
		require.NoError(t, applyChildProcessUser(cmd, "kernel", 1000, false, failLookup))
		assert.Nil(t, cmd.SysProcAttr.Credential)
	})

	t.Run("emptyUsername", func(t *testing.T) {
		cmd := exec.Command("node", "daemon.js")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
		require.NoError(t, applyChildProcessUser(cmd, "", 0, false, failLookup))
		assert.Nil(t, cmd.SysProcAttr.Credential)
	})
}

func TestApplyChildProcessUserReturnsLookupError(t *testing.T) {
	cmd := exec.Command("node", "daemon.js")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	err := applyChildProcessUser(cmd, "kernel", 0, false, func(string) (*user.User, error) {
		return nil, errors.New("no such user")
	})
	require.Error(t, err)
	assert.Nil(t, cmd.SysProcAttr.Credential)
}
