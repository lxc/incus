package linux

import (
	"fmt"
	"io"
	"os"
)

// GetProcessCmdline returns the first 16KiB of a process command line (its length is up to the process).
func GetProcessCmdline(pid int) ([]byte, error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return nil, err
	}

	defer func() { _ = f.Close() }()

	return io.ReadAll(io.LimitReader(f, 16*1024))
}
