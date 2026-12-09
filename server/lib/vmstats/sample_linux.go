//go:build linux

package vmstats

import (
	"io"
	"os"
	"path/filepath"

	"github.com/kernel/kernel-images/server/lib/procfs"
)

// meminfoReadLimit covers /proc/meminfo in a single stack-buffered read without
// heap allocation.
const meminfoReadLimit = 2048

func sampleMemory() Snapshot { return sampleLinuxMemory("/proc") }
func sampleFull() Snapshot   { return sampleLinux("/proc") }

func sampleLinuxMemory(root string) Snapshot {
	f, err := os.Open(filepath.Join(root, "meminfo"))
	if err != nil {
		return Snapshot{}
	}
	defer f.Close()

	var buf [meminfoReadLimit]byte
	n, err := io.ReadFull(f, buf[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return Snapshot{}
	}
	total, avail, hasAvail := procfs.ParseMeminfoTotalAndAvailable(buf[:n])
	s := Snapshot{MemoryTotalBytes: total}
	if hasAvail {
		s.MemoryAvailableBytes = avail
		s.MemoryUsedBytes = max(total-avail, 0)
	}
	return s
}

func sampleLinux(root string) Snapshot {
	s := sampleLinuxMemory(root)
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
