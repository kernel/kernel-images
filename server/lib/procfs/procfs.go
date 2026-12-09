package procfs

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const userHZ = 100

// CPU holds cumulative CPU time in seconds parsed from /proc/stat.
type CPU struct {
	User, System, Idle, IOWait, Steal, Busy float64
}

// ParseStatCPU reads the aggregate "cpu" line of /proc/stat.
func ParseStatCPU(data string) (CPU, bool) {
	for line := range strings.SplitSeq(data, "\n") {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)[1:]
		if len(fields) < 8 {
			return CPU{}, false
		}
		var t [8]int64
		for i := range t {
			v, err := strconv.ParseInt(fields[i], 10, 64)
			if err != nil {
				return CPU{}, false
			}
			t[i] = v
		}
		user, sys := t[0]+t[1], t[2]+t[5]+t[6]
		return CPU{
			User:   float64(user) / userHZ,
			System: float64(sys) / userHZ,
			Idle:   float64(t[3]) / userHZ,
			IOWait: float64(t[4]) / userHZ,
			Steal:  float64(t[7]) / userHZ,
			Busy:   float64(user+sys+t[7]) / userHZ,
		}, true
	}
	return CPU{}, false
}

// ParseMeminfo extracts MemTotal and MemAvailable in bytes from /proc/meminfo
// without allocating a map, stopping once both lines are seen.
func ParseMeminfo(data []byte) (total, available int64, hasTotal, hasAvailable bool) {
	for len(data) > 0 {
		line, rest, _ := bytes.Cut(data, []byte{'\n'})
		data = rest
		if !hasTotal && bytes.HasPrefix(line, []byte("MemTotal:")) {
			if v, ok := parseKB(line[len("MemTotal:"):]); ok {
				total, hasTotal = v*1024, true
			}
		} else if !hasAvailable && bytes.HasPrefix(line, []byte("MemAvailable:")) {
			if v, ok := parseKB(line[len("MemAvailable:"):]); ok {
				available, hasAvailable = v*1024, true
			}
		}
		if hasTotal && hasAvailable {
			break
		}
	}
	return total, available, hasTotal, hasAvailable
}

func parseKB(raw []byte) (int64, bool) {
	raw = bytes.TrimLeft(raw, " \t")
	end := 0
	for end < len(raw) && raw[end] >= '0' && raw[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	v, err := strconv.ParseInt(string(raw[:end]), 10, 64)
	return v, err == nil
}

// ParseNetDev sums non-loopback rx and tx bytes from /proc/net/dev.
func ParseNetDev(data string) (rx, tx int64) {
	for line := range strings.SplitSeq(data, "\n") {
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

// ChromiumProcesses counts processes whose comm is "chromium" and sums their RSS.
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
