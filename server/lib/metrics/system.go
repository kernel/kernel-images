package metrics

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/kernel/kernel-images/server/lib/procfs"
)

// SystemCollector reports VM-level resource metrics from /proc plus
// aggregate stats for the Chromium process tree.
type SystemCollector struct {
	procDir  string
	rootPath string
}

func NewSystemCollector() *SystemCollector {
	return &SystemCollector{procDir: "/proc", rootPath: "/"}
}

func (c *SystemCollector) Name() string { return "system" }

func (c *SystemCollector) Collect(ctx context.Context, w *Writer) error {
	if data, err := os.ReadFile(filepath.Join(c.procDir, "stat")); err == nil {
		if cpu, ok := procfs.ParseStatCPU(string(data)); ok {
			w.Metric("kernel_vm_cpu_seconds_total", "Cumulative CPU time by mode across all cores.", "counter")
			w.Sample("kernel_vm_cpu_seconds_total", []Label{{"mode", "user"}}, cpu.User)
			w.Sample("kernel_vm_cpu_seconds_total", []Label{{"mode", "system"}}, cpu.System)
			w.Sample("kernel_vm_cpu_seconds_total", []Label{{"mode", "idle"}}, cpu.Idle)
			w.Sample("kernel_vm_cpu_seconds_total", []Label{{"mode", "iowait"}}, cpu.IOWait)
			w.Sample("kernel_vm_cpu_seconds_total", []Label{{"mode", "steal"}}, cpu.Steal)
		}
	}

	if data, err := os.ReadFile(filepath.Join(c.procDir, "meminfo")); err == nil {
		mem := procfs.ParseMeminfo(string(data))
		if v, ok := mem["MemTotal"]; ok {
			w.Metric("kernel_vm_memory_total_bytes", "Total VM memory.", "gauge")
			w.Sample("kernel_vm_memory_total_bytes", nil, float64(v))
		}
		if v, ok := mem["MemAvailable"]; ok {
			w.Metric("kernel_vm_memory_available_bytes", "Estimated memory available for new workloads.", "gauge")
			w.Sample("kernel_vm_memory_available_bytes", nil, float64(v))
		}
	}

	if data, err := os.ReadFile(filepath.Join(c.procDir, "loadavg")); err == nil {
		if fields := strings.Fields(string(data)); len(fields) > 0 {
			if v, err := strconv.ParseFloat(fields[0], 64); err == nil {
				w.Metric("kernel_vm_load1", "1-minute load average.", "gauge")
				w.Sample("kernel_vm_load1", nil, v)
			}
		}
	}

	if data, err := os.ReadFile(filepath.Join(c.procDir, "uptime")); err == nil {
		if fields := strings.Fields(string(data)); len(fields) > 0 {
			if v, err := strconv.ParseFloat(fields[0], 64); err == nil {
				// /proc/uptime is CLOCK_BOOTTIME-based, but an externally
				// paused VM's clocks stop entirely, so this still measures
				// active runtime rather than wall age.
				w.Metric("kernel_vm_uptime_seconds", "VM active runtime; excludes time spent suspended.", "gauge")
				w.Sample("kernel_vm_uptime_seconds", nil, v)
			}
		}
	}

	psi := false
	for _, resource := range []string{"cpu", "memory", "io"} {
		data, err := os.ReadFile(filepath.Join(c.procDir, "pressure", resource))
		if err != nil {
			continue
		}
		v, ok := parsePressureSomeAvg10(string(data))
		if !ok {
			continue
		}
		if !psi {
			w.Metric("kernel_vm_pressure_some_avg10_percent",
				"PSI: percentage of the last 10s in which at least one task stalled on the resource.", "gauge")
			psi = true
		}
		w.Sample("kernel_vm_pressure_some_avg10_percent", []Label{{"resource", resource}}, v)
	}

	if data, err := os.ReadFile(filepath.Join(c.procDir, "net", "dev")); err == nil {
		rx, tx := procfs.ParseNetDev(string(data))
		w.Metric("kernel_vm_network_receive_bytes_total", "Bytes received on non-loopback interfaces.", "counter")
		w.Sample("kernel_vm_network_receive_bytes_total", nil, float64(rx))
		w.Metric("kernel_vm_network_transmit_bytes_total", "Bytes transmitted on non-loopback interfaces.", "counter")
		w.Sample("kernel_vm_network_transmit_bytes_total", nil, float64(tx))
	}

	var fs syscall.Statfs_t
	if err := syscall.Statfs(c.rootPath, &fs); err == nil {
		bsize := float64(fs.Bsize)
		w.Metric("kernel_vm_disk_total_bytes", "Filesystem size of the root mount.", "gauge")
		w.Sample("kernel_vm_disk_total_bytes", []Label{{"mount", c.rootPath}}, float64(fs.Blocks)*bsize)
		w.Metric("kernel_vm_disk_free_bytes", "Filesystem space available to unprivileged users on the root mount.", "gauge")
		w.Sample("kernel_vm_disk_free_bytes", []Label{{"mount", c.rootPath}}, float64(fs.Bavail)*bsize)
	}

	procs, rssBytes, _ := procfs.ChromiumProcesses(c.procDir)
	w.Metric("kernel_chromium_processes", "Number of running Chromium processes (browser, renderers, utilities).", "gauge")
	w.Sample("kernel_chromium_processes", nil, float64(procs))
	w.Metric("kernel_chromium_memory_rss_bytes", "Total resident memory of all Chromium processes.", "gauge")
	w.Sample("kernel_chromium_memory_rss_bytes", nil, float64(rssBytes))

	return nil
}

// parsePressureSomeAvg10 extracts the avg10 value from the "some" line of
// a /proc/pressure file, e.g. "some avg10=1.23 avg60=... total=...".
func parsePressureSomeAvg10(data string) (float64, bool) {
	for _, line := range strings.Split(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "some" {
			continue
		}
		for _, f := range fields[1:] {
			if val, ok := strings.CutPrefix(f, "avg10="); ok {
				v, err := strconv.ParseFloat(val, 64)
				return v, err == nil
			}
		}
	}
	return 0, false
}
