//go:build !linux && !darwin

package vmstats

func sampleMemory() Snapshot { return Snapshot{} }
func sampleFull() Snapshot   { return Snapshot{} }
