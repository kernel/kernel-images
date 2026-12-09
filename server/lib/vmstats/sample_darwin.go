//go:build darwin

package vmstats

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const darwinCommandTimeout = 2 * time.Second

func sample() Snapshot {
	ctx, cancel := context.WithTimeout(context.Background(), darwinCommandTimeout)
	defer cancel()

	totalOutput, err := exec.CommandContext(ctx, "sysctl", "-n", "hw.memsize").Output()
	if err != nil {
		return Snapshot{}
	}
	total, err := strconv.ParseInt(strings.TrimSpace(string(totalOutput)), 10, 64)
	if err != nil {
		return Snapshot{}
	}
	statOutput, err := exec.CommandContext(ctx, "vm_stat").Output()
	if err != nil {
		return Snapshot{}
	}
	available, ok := parseVMStatAvailable(string(statOutput))
	if !ok {
		return Snapshot{}
	}
	return Snapshot{
		MemoryTotalBytes:     total,
		MemoryAvailableBytes: available,
		MemoryUsedBytes:      max(total-available, 0),
	}
}
