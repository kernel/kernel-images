//go:build darwin

package vmstats

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const darwinCommandTimeout = 2 * time.Second

var (
	darwinTotalMemoryOnce sync.Once
	darwinTotalMemory     int64
)

func darwinMemsize() int64 {
	darwinTotalMemoryOnce.Do(func() {
		if v, err := unix.SysctlUint64("hw.memsize"); err == nil {
			darwinTotalMemory = int64(v)
		}
	})
	return darwinTotalMemory
}

func sampleMemory() Snapshot { return sampleDarwin() }
func sampleFull() Snapshot   { return sampleDarwin() }

func sampleDarwin() Snapshot {
	total := darwinMemsize()
	if total <= 0 {
		return Snapshot{}
	}

	ctx, cancel := context.WithTimeout(context.Background(), darwinCommandTimeout)
	defer cancel()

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

func parseVMStatAvailable(data string) (int64, bool) {
	header, rest, ok := strings.Cut(data, "\n")
	if !ok {
		return 0, false
	}
	_, after, ok := strings.Cut(header, "page size of ")
	if !ok {
		return 0, false
	}
	pageSizeText := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(after), ")"), " bytes")
	pageSize, err := strconv.ParseInt(pageSizeText, 10, 64)
	if err != nil || pageSize <= 0 {
		return 0, false
	}
	var pages int64
	var found bool
	for _, line := range strings.Split(rest, "\n") {
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(name) {
		case "Pages free", "Pages inactive":
			if n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(value), "."), 10, 64); err == nil {
				pages += n
				found = true
			}
		}
	}
	if !found {
		return 0, false
	}
	return pages * pageSize, true
}
