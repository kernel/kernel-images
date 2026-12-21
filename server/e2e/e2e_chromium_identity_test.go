package e2e

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestChromiumIdentityNonRoot verifies that chromium-launcher drops privileges
// to the kernel user (real/effective/saved/fs uid and gid plus supplementary
// groups) when RUN_AS_ROOT=false.
func TestChromiumIdentityNonRoot(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("docker"); err != nil {
		t.Skipf("docker not available: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	c := NewTestContainer(t, headlessImage)
	require.NoError(t, c.Start(ctx, ContainerConfig{
		Env: map[string]string{
			"RUN_AS_ROOT": "false",
		},
	}), "failed to start container")
	defer c.Stop(ctx)

	require.NoError(t, c.WaitReady(ctx), "api not ready")
	require.NoError(t, c.WaitDevTools(ctx), "devtools not ready")

	initialPID, _ := assertChromiumRunsAsKernel(t, ctx, c)

	// Add a supplementary group to kernel, restart chromium, and verify the new
	// supplementary group is applied across syscall.Setgroups + syscall.Exec.
	code, out, err := c.Exec(ctx, []string{"sh", "-ec", "groupadd -f kernel-sup-test && usermod -aG kernel-sup-test kernel"})
	require.NoError(t, err)
	require.Zero(t, code, "failed adding supplementary group to kernel: %s", out)

	code, out, err = c.Exec(ctx, []string{"supervisorctl", "-c", "/etc/supervisor/supervisord.conf", "restart", "chromium"})
	require.NoError(t, err)
	require.Zero(t, code, "supervisorctl restart chromium failed: %s", out)
	require.NoError(t, c.WaitDevTools(ctx), "devtools not ready after restart")

	restartedPID, groups := assertChromiumRunsAsKernel(t, ctx, c)
	require.NotEqual(t, initialPID, restartedPID, "expected chromium PID to change after restart")
	require.GreaterOrEqual(t, len(groups), 2, "expected chromium to carry added supplementary group, got %v", groups)
}

func assertChromiumRunsAsKernel(t *testing.T, ctx context.Context, c *TestContainer) (int, []string) {
	t.Helper()

	wantUID := execTrimmed(t, ctx, c, "id", "-u", "kernel")
	wantGID := execTrimmed(t, ctx, c, "id", "-g", "kernel")
	wantGroups := sortedFields(execTrimmed(t, ctx, c, "id", "-G", "kernel"))
	require.NotEqual(t, "0", wantUID, "kernel uid must be non-root")
	require.NotEqual(t, "0", wantGID, "kernel gid must be non-root")
	require.NotEmpty(t, wantGroups, "expected at least one group for kernel user")

	pidStr := execTrimmed(t, ctx, c, "supervisorctl", "-c", "/etc/supervisor/supervisord.conf", "pid", "chromium")
	pid, err := strconv.Atoi(pidStr)
	require.NoError(t, err, "unexpected chromium pid %q", pidStr)
	require.Greater(t, pid, 0, "chromium must be running")

	status := execTrimmed(t, ctx, c, "cat", fmt.Sprintf("/proc/%d/status", pid))
	var gotUIDs, gotGIDs, gotGroups []string
	for _, line := range strings.Split(status, "\n") {
		switch {
		case strings.HasPrefix(line, "Uid:"):
			gotUIDs = strings.Fields(strings.TrimPrefix(line, "Uid:"))
		case strings.HasPrefix(line, "Gid:"):
			gotGIDs = strings.Fields(strings.TrimPrefix(line, "Gid:"))
		case strings.HasPrefix(line, "Groups:"):
			gotGroups = sortedFields(strings.TrimPrefix(line, "Groups:"))
		}
	}

	require.Equal(t, []string{wantUID, wantUID, wantUID, wantUID}, gotUIDs, "chromium real/effective/saved/fs uid mismatch")
	require.Equal(t, []string{wantGID, wantGID, wantGID, wantGID}, gotGIDs, "chromium real/effective/saved/fs gid mismatch")
	require.Equal(t, wantGroups, gotGroups, "chromium supplementary groups mismatch")
	return pid, gotGroups
}

func execTrimmed(t *testing.T, ctx context.Context, c *TestContainer, cmd ...string) string {
	t.Helper()
	code, out, err := c.Exec(ctx, cmd)
	require.NoError(t, err, "exec %v failed", cmd)
	require.Zero(t, code, "exec %v exited %d: %s", cmd, code, out)
	return strings.TrimSpace(out)
}

func sortedFields(s string) []string {
	fields := strings.Fields(s)
	slices.Sort(fields)
	return fields
}
