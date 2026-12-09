package procfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseStatCPU(t *testing.T) {
	data := "cpu  1000 200 300 40000 500 60 70 80 0 0\ncpu0 500 100 150 20000 250 30 35 40 0 0\n"
	cpu, ok := ParseStatCPU(data)
	require.True(t, ok)
	assert.Equal(t, 12.0, cpu.User)
	assert.Equal(t, 4.3, cpu.System)
	assert.Equal(t, 400.0, cpu.Idle)
	assert.Equal(t, 5.0, cpu.IOWait)
	assert.Equal(t, 0.8, cpu.Steal)
	assert.Equal(t, 17.1, cpu.Busy)
}

func TestParseMeminfo(t *testing.T) {
	total, avail, hasTotal, hasAvail := ParseMeminfo([]byte("MemTotal:        4014828 kB\nMemAvailable:    2534512 kB\nHugePages_Total:       0\n"))
	assert.True(t, hasTotal)
	assert.True(t, hasAvail)
	assert.Equal(t, int64(4014828)*1024, total)
	assert.Equal(t, int64(2534512)*1024, avail)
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

func TestChromiumProcesses(t *testing.T) {
	proc := t.TempDir()
	mkProc := func(pid, comm, statm string) {
		dir := filepath.Join(proc, pid)
		require.NoError(t, os.Mkdir(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "statm"), []byte(statm), 0o644))
	}
	mkProc("100", "chromium", "5000 1000 300 10 0 500 0")
	mkProc("101", "chromium", "6000 2000 300 10 0 500 0")
	mkProc("102", "chrome_crashpad", "100 50 30 1 0 5 0")
	mkProc("103", "bash", "100 50 30 1 0 5 0")

	count, rss, err := ChromiumProcesses(proc)
	require.NoError(t, err)
	assert.Equal(t, 2, count)
	assert.Equal(t, int64(3000)*int64(os.Getpagesize()), rss)

	_, _, err = ChromiumProcesses(filepath.Join(proc, "missing"))
	assert.Error(t, err)
}
