//go:build darwin

package vmstats

import (
	"os/exec"
	"strconv"
	"strings"
)

func sample() Snapshot {
	totalOutput, err := exec.Command("sysctl", "-n", "hw.memsize").Output()
	if err != nil {
		return Snapshot{}
	}
	total, err := strconv.ParseInt(strings.TrimSpace(string(totalOutput)), 10, 64)
	if err != nil {
		return Snapshot{}
	}
	statOutput, err := exec.Command("vm_stat").Output()
	if err != nil {
		return Snapshot{}
	}
	available := parseVMStatAvailable(string(statOutput))
	if available == 0 {
		return Snapshot{}
	}
	return Snapshot{
		MemoryTotalBytes:     total,
		MemoryAvailableBytes: available,
		MemoryUsedBytes:      max(total-available, 0),
	}
}
