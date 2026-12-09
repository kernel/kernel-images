//go:build darwin

package vmstats

import "testing"

func TestParseVMStatAvailable(t *testing.T) {
	data := "Mach Virtual Memory Statistics: (page size of 16384 bytes)\nPages free: 2.\nPages inactive: 3.\nPages speculative: 4.\nPages purgeable: 5.\nPages wired down: 100.\n"
	if got, ok := parseVMStatAvailable(data); !ok || got != int64(5*16384) {
		t.Fatalf("parseVMStatAvailable() = (%d, %v), want (%d, true)", got, ok, 5*16384)
	}

	zeroData := "Mach Virtual Memory Statistics: (page size of 16384 bytes)\nPages free: 0.\nPages inactive: 0.\n"
	if got, ok := parseVMStatAvailable(zeroData); !ok || got != 0 {
		t.Fatalf("zero pages = (%d, %v), want (0, true)", got, ok)
	}

	if _, ok := parseVMStatAvailable("garbage"); ok {
		t.Fatalf("expected parse failure for malformed output")
	}
}
