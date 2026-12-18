package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeFakeProcStat(t *testing.T, procRoot, pid, stat string) {
	t.Helper()
	dir := filepath.Join(procRoot, pid)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644))
}

func TestParseProcStat(t *testing.T) {
	comm, state, ok := parseProcStat("123 (chromium) S 1 123 123 0 -1 0\n")
	require.True(t, ok)
	assert.Equal(t, "chromium", comm)
	assert.Equal(t, byte('S'), state)

	// comm with spaces and parentheses must use first '(' and last ')'.
	comm, state, ok = parseProcStat("456 (my (proc) name) Z 1 456\n")
	require.True(t, ok)
	assert.Equal(t, "my (proc) name", comm)
	assert.Equal(t, byte('Z'), state)

	_, _, ok = parseProcStat("malformed")
	assert.False(t, ok)
}

func TestFindLiveProcessesByComm_SkipsZombiesAndNonMatches(t *testing.T) {
	procRoot := t.TempDir()
	writeFakeProcStat(t, procRoot, "10", "10 (chromium) S 1 10 10\n")
	writeFakeProcStat(t, procRoot, "11", "11 (chromium) R 1 11 11\n")
	writeFakeProcStat(t, procRoot, "12", "12 (chromium) Z 1 12 12\n")
	writeFakeProcStat(t, procRoot, "13", "13 (chromium) X 1 13 13\n")
	writeFakeProcStat(t, procRoot, "14", "14 (chromium-launcher) S 1 14 14\n")
	writeFakeProcStat(t, procRoot, "15", "15 (chromium) S 1 15 15\n") // selfPID
	require.NoError(t, os.MkdirAll(filepath.Join(procRoot, "self"), 0o755))

	pids, err := findLiveProcessesByComm(procRoot, "chromium", 15)
	require.NoError(t, err)
	assert.ElementsMatch(t, []int{10, 11}, pids)
}

func TestKillExistingProcesses_SkipsZombiesWithoutTimeout(t *testing.T) {
	procRoot := t.TempDir()
	writeFakeProcStat(t, procRoot, "42", "42 (chromium) Z 1 42 42\n")

	var killed []int
	start := time.Now()
	killExistingProcesses(procRoot, "chromium", 1, func(pid int) {
		killed = append(killed, pid)
	}, nil, 2*time.Second, 5*time.Millisecond)

	assert.Empty(t, killed)
	assert.Less(t, time.Since(start), 100*time.Millisecond, "zombies must not cause a timeout stall")
}

func TestKillExistingProcesses_KillsLiveAndReturnsQuickly(t *testing.T) {
	procRoot := t.TempDir()
	writeFakeProcStat(t, procRoot, "100", "100 (chromium) S 1 100 100\n")

	var killed []int
	start := time.Now()
	killExistingProcesses(procRoot, "chromium", 1, func(pid int) {
		killed = append(killed, pid)
		// Simulate process turning into a zombie right after SIGKILL.
		writeFakeProcStat(t, procRoot, "100", "100 (chromium) Z 1 100 100\n")
	}, nil, 2*time.Second, 5*time.Millisecond)

	assert.Equal(t, []int{100}, killed)
	assert.Less(t, time.Since(start), 100*time.Millisecond)
}

func TestKillExistingProcesses_FallsBackWhenProcUnavailable(t *testing.T) {
	missingProc := filepath.Join(t.TempDir(), "no-proc")
	fallbackCalled := false
	killExistingProcesses(missingProc, "chromium", 1, nil, func(target string, timeout time.Duration) {
		fallbackCalled = true
		assert.Equal(t, "chromium", target)
		assert.Equal(t, 2*time.Second, timeout)
	}, 2*time.Second, 5*time.Millisecond)

	assert.True(t, fallbackCalled)
}
