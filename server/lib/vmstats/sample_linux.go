//go:build linux

package vmstats

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const userHZ = 100

var procDir = "/proc"

func sample() Snapshot { return sampleLinux(procDir) }

func sampleLinux(root string) Snapshot {
	var s Snapshot
	if b, err := os.ReadFile(filepath.Join(root, "meminfo")); err == nil {
		values := parseMeminfo(string(b))
		s.MemoryTotalBytes = values["MemTotal"]
		s.MemoryAvailableBytes = values["MemAvailable"]
		s.MemoryUsedBytes = max(s.MemoryTotalBytes-s.MemoryAvailableBytes, 0)
	}
	if b, err := os.ReadFile(filepath.Join(root, "stat")); err == nil {
		s.CPUSeconds = parseCPUSeconds(string(b))
	}
	if b, err := os.ReadFile(filepath.Join(root, "net", "dev")); err == nil {
		rx, tx := parseNetworkBytes(string(b))
		s.NetworkRxBytes, s.NetworkTxBytes = rx, tx
	}
	s.ChromiumMemoryRSSBytes = chromiumRSS(root)
	return s
}

func parseMeminfo(data string) map[string]int64 {
	values := make(map[string]int64)
	for _, line := range strings.Split(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		values[strings.TrimSuffix(fields[0], ":")] = value * 1024
	}
	return values
}

func parseCPUSeconds(data string) float64 {
	for _, line := range strings.Split(data, "\n") {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)[1:]
		if len(fields) < 8 {
			return 0
		}
		var ticks int64
		// user, nice, system, idle, iowait, irq, softirq, steal
		for _, i := range []int{0, 1, 2, 5, 6, 7} {
			value, err := strconv.ParseInt(fields[i], 10, 64)
			if err != nil {
				return 0
			}
			ticks += value
		}
		return float64(ticks) / userHZ
	}
	return 0
}

func parseNetworkBytes(data string) (rx, tx int64) {
	for _, line := range strings.Split(data, "\n") {
		name, stats, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) == "lo" {
			continue
		}
		fields := strings.Fields(stats)
		if len(fields) < 9 {
			continue
		}
		if v, err := strconv.ParseInt(fields[0], 10, 64); err == nil {
			rx += v
		}
		if v, err := strconv.ParseInt(fields[8], 10, 64); err == nil {
			tx += v
		}
	}
	return rx, tx
}

func chromiumRSS(root string) int64 {
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	var total int64
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		comm, err := os.ReadFile(filepath.Join(dir, "comm"))
		if err != nil || strings.TrimSpace(string(comm)) != "chromium" {
			continue
		}
		statm, err := os.ReadFile(filepath.Join(dir, "statm"))
		if err != nil {
			continue
		}
		fields := strings.Fields(string(statm))
		if len(fields) < 2 {
			continue
		}
		pages, err := strconv.ParseInt(fields[1], 10, 64)
		if err == nil {
			total += pages * int64(os.Getpagesize())
		}
	}
	return total
}
