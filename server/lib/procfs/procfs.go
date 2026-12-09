package procfs

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// userHZ is the kernel USER_HZ /proc/stat tick rate (100 on all target Linux architectures).
const userHZ = 100

// CPU holds cumulative CPU time in seconds parsed from /proc/stat.
type CPU struct {
	User   float64
	System float64
	Idle   float64
	IOWait float64
	Steal  float64
	Busy   float64
}

// ParseStatCPU reads the aggregate "cpu" line of /proc/stat.
// Fields: user nice system idle iowait irq softirq steal.
func ParseStatCPU(data string) (CPU, bool) {
	for _, line := range strings.Split(data, "\n") {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)[1:]
		if len(fields) < 8 {
			return CPU{}, false
		}
		var ticks [8]int64
		for i := range ticks {
			v, err := strconv.ParseInt(fields[i], 10, 64)
			if err != nil {
				return CPU{}, false
			}
			ticks[i] = v
		}
		user := ticks[0] + ticks[1]
		sys := ticks[2] + ticks[5] + ticks[6]
		return CPU{
			User:   float64(user) / userHZ,
			System: float64(sys) / userHZ,
			Idle:   float64(ticks[3]) / userHZ,
			IOWait: float64(ticks[4]) / userHZ,
			Steal:  float64(ticks[7]) / userHZ,
			Busy:   float64(user+sys+ticks[7]) / userHZ,
		}, true
	}
	return CPU{}, false
}

// ParseMeminfo returns /proc/meminfo kB entries converted to bytes.
func ParseMeminfo(data string) map[string]int64 {
	out := make(map[string]int64)
	for _, line := range strings.Split(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if v, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
			out[strings.TrimSuffix(fields[0], ":")] = v * 1024
		}
	}
	return out
}

// ParseNetDev sums non-loopback rx and tx bytes from /proc/net/dev.
func ParseNetDev(data string) (rx, tx int64) {
	for _, line := range strings.Split(data, "\n") {
		name, stats, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) == "lo" {
			continue
		}
		fields := strings.Fields(stats)
		if len(fields) < 9 {
			continue
		}
		if v, err := strconv.ParseUint(fields[0], 10, 64); err == nil {
			rx += int64(min(v, math.MaxInt64))
		}
		if v, err := strconv.ParseUint(fields[8], 10, 64); err == nil {
			tx += int64(min(v, math.MaxInt64))
		}
	}
	return rx, tx
}

// ChromiumProcesses counts processes whose comm is "chromium" and sums their
// resident memory. Summing per-process RSS double-counts shared pages, so
// treat the total as an upper bound useful for trends rather than exact usage.
func ChromiumProcesses(procDir string) (count int, rssBytes int64, err error) {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return 0, 0, err
	}
	pageSize := int64(os.Getpagesize())
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		dir := filepath.Join(procDir, e.Name())
		if comm, err := os.ReadFile(filepath.Join(dir, "comm")); err != nil || strings.TrimSpace(string(comm)) != "chromium" {
			continue
		}
		count++
		if statm, err := os.ReadFile(filepath.Join(dir, "statm")); err == nil {
			if fields := strings.Fields(string(statm)); len(fields) >= 2 {
				if pages, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
					rssBytes += pages * pageSize
				}
			}
		}
	}
	return count, rssBytes, nil
}
