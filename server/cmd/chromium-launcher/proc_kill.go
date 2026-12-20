package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	chromiumKillTimeout      = 2 * time.Second
	chromiumKillPollInterval = 5 * time.Millisecond
)

// parseProcStat extracts the process comm name and single-character state from
// a Linux /proc/<pid>/stat line: "<pid> (<comm>) <state> ...".
func parseProcStat(raw string) (comm string, state byte, ok bool) {
	openIdx := strings.IndexByte(raw, '(')
	closeIdx := strings.LastIndexByte(raw, ')')
	if openIdx < 0 || closeIdx <= openIdx+1 {
		return "", 0, false
	}
	comm = raw[openIdx+1 : closeIdx]
	rest := strings.TrimLeft(raw[closeIdx+1:], " \t")
	if len(rest) == 0 {
		return "", 0, false
	}
	return comm, rest[0], true
}

// findLiveProcessesByComm scans procRoot (typically "/proc") and returns PIDs
// of live processes whose exact comm equals targetName, excluding selfPID and
// skipping zombie ('Z') or dead ('X'/'x') processes.
func findLiveProcessesByComm(procRoot, targetName string, selfPID int) ([]int, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == selfPID {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(procRoot, entry.Name(), "stat"))
		if err != nil {
			continue
		}
		comm, state, ok := parseProcStat(string(raw))
		if !ok || comm != targetName {
			continue
		}
		// Skip unreaped zombies (Z) and dead tasks (X/x): SIGKILL cannot
		// remove a zombie whose parent hasn't reaped it, so waiting on them
		// would burn the entire timeout.
		if state == 'Z' || state == 'X' || state == 'x' {
			continue
		}
		pids = append(pids, pid)
	}
	return pids, nil
}

// killExistingChromium kills any live chromium browser processes and waits for
// them to exit (ignoring unreaped zombies). Uses /proc directly on Linux to
// avoid spawning pkill/pgrep subprocesses, and falls back to pkill/pgrep on
// platforms without /proc (such as macOS).
func killExistingChromium() {
	killExistingProcesses("/proc", "chromium", os.Getpid(), func(pid int) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}, killExistingProcessesCLI, chromiumKillTimeout, chromiumKillPollInterval)
}

func killExistingProcessesCLI(targetName string, timeout time.Duration) {
	_ = exec.Command("pkill", "-9", "-x", targetName).Run()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := exec.Command("pgrep", "-x", targetName).Run(); err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	fmt.Fprintf(os.Stderr, "warning: chromium processes may still be running after kill attempt\n")
}

func killExistingProcesses(procRoot, targetName string, selfPID int, killFn func(int), fallbackFn func(string, time.Duration), timeout, pollInterval time.Duration) {
	pids, err := findLiveProcessesByComm(procRoot, targetName, selfPID)
	if err != nil {
		if fallbackFn != nil {
			fallbackFn(targetName, timeout)
		}
		return
	}
	if len(pids) == 0 {
		return
	}
	for _, pid := range pids {
		killFn(pid)
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		remaining, err := findLiveProcessesByComm(procRoot, targetName, selfPID)
		if err != nil || len(remaining) == 0 {
			return
		}
		time.Sleep(pollInterval)
	}
	fmt.Fprintf(os.Stderr, "warning: chromium processes may still be running after kill attempt\n")
}
