package linux

import (
	"os"

	"golang.org/x/sys/unix"
)

// GetPIDNamespaceInit returns the PID, as seen from our own PID namespace, of the init process of the
// PID namespace behind the provided namespace file. This needs Linux 6.11 or later.
func GetPIDNamespaceInit(nsFile *os.File) (int, error) {
	pid, _, errno := unix.Syscall(unix.SYS_IOCTL, nsFile.Fd(), unix.NS_GET_PID_FROM_PIDNS, 1)
	if errno != 0 {
		return -1, errno
	}

	return int(pid), nil
}
