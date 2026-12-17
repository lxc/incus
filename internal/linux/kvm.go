package linux

import (
	"os"

	"golang.org/x/sys/unix"
)

// KVMCheckExtension returns the value of a KVM capability.
func KVMCheckExtension(extension uint) (uint, error) {
	kvm, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return 0, err
	}

	defer func() { _ = kvm.Close() }()

	// KVM_CHECK_EXTENSION.
	ret, _, errno := unix.Syscall(unix.SYS_IOCTL, kvm.Fd(), 0xae03, uintptr(extension))
	if errno != 0 {
		return 0, errno
	}

	return uint(ret), nil
}
