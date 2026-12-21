//go:build !linux

package profilerecover

import "syscall"

func renameExchange(_, _ string) error {
	return syscall.ENOSYS
}
