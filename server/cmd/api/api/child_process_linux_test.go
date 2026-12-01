//go:build linux

package api

import (
	"errors"
	"os/exec"
	"os/user"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestApplyChildProcessUserDropsPrivileges(t *testing.T) {
	cmd := exec.Command("node", "daemon.js")
	cmd.Env = []string{
		"PATH=/usr/bin",
		"HOME=/root",
		"USER=root",
		"USERNAME=root",
		"LOGNAME=root",
		"PLAYWRIGHT_DAEMON_SOCKET=/tmp/pw.sock",
	}
	configureChildProcessCmd(cmd)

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

	assert.Contains(t, cmd.Env, "PATH=/usr/bin")
	assert.Contains(t, cmd.Env, "PLAYWRIGHT_DAEMON_SOCKET=/tmp/pw.sock")
	assert.Contains(t, cmd.Env, "HOME=/home/kernel")
	assert.Contains(t, cmd.Env, "USER=kernel")
	assert.Contains(t, cmd.Env, "USERNAME=kernel")
	assert.Contains(t, cmd.Env, "LOGNAME=kernel")
	assert.Contains(t, cmd.Env, "XDG_CONFIG_HOME=/home/kernel/.config")
	assert.Contains(t, cmd.Env, "XDG_CACHE_HOME=/home/kernel/.cache")
	assert.NotContains(t, cmd.Env, "HOME=/root")
	assert.NotContains(t, cmd.Env, "USER=root")
	assert.NotContains(t, cmd.Env, "USERNAME=root")
	assert.NotContains(t, cmd.Env, "LOGNAME=root")
}

func TestApplyChildProcessUserSkipsWhenRunAsRootOrNonRoot(t *testing.T) {
	failLookup := func(string) (*user.User, error) {
		t.Fatal("lookup should not be called")
		return nil, nil
	}

	t.Run("runAsRoot", func(t *testing.T) {
		cmd := exec.Command("node", "daemon.js")
		configureChildProcessCmd(cmd)
		require.NoError(t, applyChildProcessUser(cmd, "kernel", 0, true, failLookup))
		assert.Nil(t, cmd.SysProcAttr.Credential)
	})

	t.Run("nonRootEUID", func(t *testing.T) {
		cmd := exec.Command("node", "daemon.js")
		configureChildProcessCmd(cmd)
		require.NoError(t, applyChildProcessUser(cmd, "kernel", 1000, false, failLookup))
		assert.Nil(t, cmd.SysProcAttr.Credential)
	})

	t.Run("emptyUsername", func(t *testing.T) {
		cmd := exec.Command("node", "daemon.js")
		configureChildProcessCmd(cmd)
		require.NoError(t, applyChildProcessUser(cmd, "", 0, false, failLookup))
		assert.Nil(t, cmd.SysProcAttr.Credential)
	})
}

func TestApplyChildProcessUserReturnsLookupError(t *testing.T) {
	cmd := exec.Command("node", "daemon.js")
	configureChildProcessCmd(cmd)
	err := applyChildProcessUser(cmd, "kernel", 0, false, func(string) (*user.User, error) {
		return nil, errors.New("no such user")
	})
	require.Error(t, err)
	assert.Nil(t, cmd.SysProcAttr.Credential)
}
