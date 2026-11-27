package drivers

import (
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// lxcCommandSocket returns the address of the command socket of a container's LXC monitor.
func lxcCommandSocket(lxcPath string, name string) string {
	path := lxcPath + "/" + name
	addr := "@" + path + "/command"

	// liblxc uses a hash of the path instead when the address would be longer than 106 bytes.
	if len(addr) < 107 {
		return addr
	}

	hash := fnv.New64a()
	_, _ = hash.Write([]byte(path))

	return fmt.Sprintf("@lxc/%016x/command", hash.Sum64())
}

// lxcMonitor returns the credentials of the LXC monitor, nil if there is none, or an error if another user listens.
func lxcMonitor(lxcPath string, name string) (*unix.Ucred, error) {
	addr := lxcCommandSocket(lxcPath, name)

	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}

	defer func() { _ = unix.Close(fd) }()

	// Give a busy monitor up to 5 seconds to make room in its backlog, but never block on the listener.
	for i := 0; ; i++ {
		err = unix.Connect(fd, &unix.SockaddrUnix{Name: addr})
		if !errors.Is(err, unix.EAGAIN) || i >= 500 {
			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	if err != nil {
		if errors.Is(err, unix.ECONNREFUSED) {
			return nil, nil
		}

		return nil, fmt.Errorf("Failed connecting to LXC command socket %q: %w", addr, err)
	}

	// An abstract socket can be bound by anyone, the peer credentials are those of whoever called listen().
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return nil, fmt.Errorf("Failed getting the owner of LXC command socket %q: %w", addr, err)
	}

	if int(cred.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("LXC command socket %q is held by PID %d of user %d rather than by the LXC monitor", addr, cred.Pid, cred.Uid)
	}

	return cred, nil
}

// lxcMonitorQuery runs a liblxc query, returns false unless the same monitor holds the socket before and after.
func lxcMonitorQuery(lxcPath string, name string, query func() error) (bool, error) {
	before, err := lxcMonitor(lxcPath, name)
	if err != nil || before == nil {
		return false, err
	}

	err = query()
	if err != nil {
		return false, err
	}

	// liblxc opens its own connection, so make sure that it reached the monitor we've checked.
	after, err := lxcMonitor(lxcPath, name)
	if err != nil {
		return false, err
	}

	// If the monitor went away, so did the container.
	return after != nil && *after == *before, nil
}
