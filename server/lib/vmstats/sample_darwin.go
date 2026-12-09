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

var (
	darwinMemsizeOnce sync.Once
	darwinTotalMemory int64
)

func sampleMemory() Snapshot { return sampleDarwin() }
func sampleFull() Snapshot   { return sampleDarwin() }

func sampleDarwin() Snapshot {
	darwinMemsizeOnce.Do(func() {
		if v, err := unix.SysctlUint64("hw.memsize"); err == nil {
			darwinTotalMemory = int64(v)
		}
	})
	if darwinTotalMemory <= 0 {
		return Snapshot{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "vm_stat").Output()
	if err != nil {
		return Snapshot{}
	}
	available, ok := parseVMStatAvailable(string(out))
	if !ok {
		return Snapshot{}
	}
	return Snapshot{
		MemoryTotalBytes:     darwinTotalMemory,
		MemoryAvailableBytes: available,
		MemoryUsedBytes:      max(darwinTotalMemory-available, 0),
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
	pageSize, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(after), ")"), " bytes"), 10, 64)
	if err != nil || pageSize <= 0 {
		return 0, false
	}
	var pages int64
	var found bool
	for line := range strings.SplitSeq(rest, "\n") {
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if k := strings.TrimSpace(name); k == "Pages free" || k == "Pages inactive" {
			if n, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(value), "."), 10, 64); err == nil {
				pages += n
				found = true
			}
		}
	}
	return pages * pageSize, found
}
