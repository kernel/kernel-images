//go:build !linux && !darwin

package vmstats

func sample() Snapshot { return Snapshot{} }
