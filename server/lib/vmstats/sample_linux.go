//go:build linux

package vmstats

import (
	"os"
	"path/filepath"

	"github.com/kernel/kernel-images/server/lib/procfs"
)

func sample() Snapshot { return sampleLinux("/proc") }

func sampleLinux(root string) Snapshot {
	var s Snapshot
	if b, err := os.ReadFile(filepath.Join(root, "meminfo")); err == nil {
		values := procfs.ParseMeminfo(string(b))
		s.MemoryTotalBytes = values["MemTotal"]
		if avail, ok := values["MemAvailable"]; ok {
			s.MemoryAvailableBytes = avail
			s.MemoryUsedBytes = max(s.MemoryTotalBytes-avail, 0)
		}
	}
	if b, err := os.ReadFile(filepath.Join(root, "stat")); err == nil {
		if cpu, ok := procfs.ParseStatCPU(string(b)); ok {
			s.CPUSeconds = &cpu.Busy
		}
	}
	if b, err := os.ReadFile(filepath.Join(root, "net", "dev")); err == nil {
		rx, tx := procfs.ParseNetDev(string(b))
		s.NetworkRxBytes = &rx
		s.NetworkTxBytes = &tx
	}
	if _, rss, err := procfs.ChromiumProcesses(root); err == nil {
		s.ChromiumMemoryRSSBytes = &rss
	}
	return s
}
