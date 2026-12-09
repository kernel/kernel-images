package metrics

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseProcStatCPU(t *testing.T) {
	data := `cpu  1000 200 300 40000 500 60 70 80 0 0
cpu0 500 100 150 20000 250 30 35 40 0 0
`
	cpu, ok := ParseProcStatCPU(data)
	require.True(t, ok)
	assert.Equal(t, 12.0, cpu.User)   // (1000+200)/100
	assert.Equal(t, 4.3, cpu.System)  // (300+60+70)/100
	assert.Equal(t, 400.0, cpu.Idle)  // 40000/100
	assert.Equal(t, 5.0, cpu.IOWait)  // 500/100
	assert.Equal(t, 0.8, cpu.Steal)   // 80/100
	assert.Equal(t, 17.1, cpu.Busy)   // (1000+200+300+60+70+80)/100
}

func TestParseMeminfo(t *testing.T) {
	mem := ParseMeminfo("MemTotal:        4014828 kB\nMemAvailable:    2534512 kB\nHugePages_Total:       0\n")
	assert.Equal(t, int64(4014828)*1024, mem["MemTotal"])
	assert.Equal(t, int64(2534512)*1024, mem["MemAvailable"])
}

func TestParseNetDev(t *testing.T) {
	data := `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo:  999999    1000    0    0    0     0          0         0   999999    1000    0    0    0     0       0          0
  eth0: 1500000   12000    0    0    0     0          0         0   300000    8000    0    0    0     0       0          0
  eth1:  500000    2000    0    0    0     0          0         0   200000    1000    0    0    0     0       0          0
`
	rx, tx := ParseNetDev(data)
	assert.Equal(t, int64(2000000), rx)
	assert.Equal(t, int64(500000), tx)
}

func TestParsePressureSomeAvg10(t *testing.T) {
	v, ok := parsePressureSomeAvg10("some avg10=1.53 avg60=0.42 avg300=0.11 total=123456\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n")
	require.True(t, ok)
	assert.Equal(t, 1.53, v)

	_, ok = parsePressureSomeAvg10("garbage\n")
	assert.False(t, ok)
}

func TestPSIEmission(t *testing.T) {
	proc := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(proc, "pressure"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(proc, "pressure", "cpu"),
		[]byte("some avg10=1.53 avg60=0.42 avg300=0.11 total=123\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(proc, "pressure", "io"),
		[]byte("some avg10=0.07 avg60=0.01 avg300=0.00 total=9\n"), 0o644))
	// memory intentionally absent: emission must skip it without failing.

	c := &SystemCollector{procDir: proc, rootPath: "/"}
	w := &Writer{}
	require.NoError(t, c.Collect(context.Background(), w))
	out := string(w.Bytes())
	assert.Contains(t, out, `kernel_vm_pressure_some_avg10_percent{resource="cpu"} 1.53`)
	assert.Contains(t, out, `kernel_vm_pressure_some_avg10_percent{resource="io"} 0.07`)
	assert.NotContains(t, out, `resource="memory"`)
}

func TestChromiumProcesses(t *testing.T) {
	proc := t.TempDir()
	mkProc := func(pid, comm, statm string) {
		dir := filepath.Join(proc, pid)
		require.NoError(t, os.Mkdir(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o644))
		if statm != "" {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "statm"), []byte(statm), 0o644))
		}
	}
	mkProc("100", "chromium", "5000 1000 300 10 0 500 0")
	mkProc("101", "chromium", "6000 2000 300 10 0 500 0")
	mkProc("102", "chrome_crashpad", "100 50 30 1 0 5 0")
	mkProc("103", "bash", "100 50 30 1 0 5 0")

	count, rss := ChromiumProcesses(proc)
	assert.Equal(t, 2, count)
	assert.Equal(t, int64(3000)*int64(os.Getpagesize()), rss)
}
