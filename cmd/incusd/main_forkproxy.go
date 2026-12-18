package main

/*
#include "config.h"

#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <sched.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/epoll.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <unistd.h>

#include "incus.h"
#include "macro.h"
#include "memory_utils.h"
#include "process_utils.h"

int whoami = -ESRCH;

#define FORKPROXY_CHILD 1
#define FORKPROXY_PARENT 0
#define FORKPROXY_UDS_SOCK_FD_NUM 200

static int switch_uid_gid(uint32_t uid, uint32_t gid)
{
	if (setgid((gid_t)gid) < 0)
		return -1;

	if (setuid((uid_t)uid) < 0)
		return -1;

	return 0;
}

static int lxc_epoll_wait_nointr(int epfd, struct epoll_event* events,
				 int maxevents, int timeout)
{
	int ret;
again:
	ret = epoll_wait(epfd, events, maxevents, timeout);
	if (ret < 0 && errno == EINTR)
		goto again;
	return ret;
}

static void *async_wait_kludge(void *args)
{
	pid_t pid = PTR_TO_INT(args);

	wait_for_pid(pid);
	return NULL;
}

#define LISTEN_NEEDS_MNTNS 1U
#define CONNECT_NEEDS_MNTNS 2U

void forkproxy(void)
{
	unsigned int needs_mntns = 0;
	int connect_pid, connect_pidfd, listen_pid, listen_pidfd;
	size_t unix_prefix_len = sizeof("unix:") - 1;
	ssize_t ret;
	pid_t pid;
	char *connect_addr, *cur, *listen_addr;
	int sk_fds[2] = {-EBADF, -EBADF};

	// Get the pid
	cur = advance_arg(false);
	if (cur == NULL ||
	    (strcmp(cur, "--help") == 0 || strcmp(cur, "--version") == 0 ||
	     strcmp(cur, "-h") == 0))
		_exit(EXIT_FAILURE);

	listen_pid = atoi(advance_arg(true));
	listen_pidfd = atoi(advance_arg(true));
	listen_addr = advance_arg(true);
	connect_pid = atoi(advance_arg(true));
	connect_pidfd = atoi(advance_arg(true));
	connect_addr = advance_arg(true);

	if (strncmp(listen_addr, "udp:", sizeof("udp:") - 1) == 0 &&
	    strncmp(connect_addr, "udp:", sizeof("udp:") - 1) != 0) {
		    fprintf(stderr, "Error: Proxying from udp to non-udp protocol is not supported\n");
		    _exit(EXIT_FAILURE);
	}

	// We only need to attach to the mount namespace for
	// non-abstract unix sockets.
	if ((strncmp(listen_addr, "unix:", unix_prefix_len) == 0) &&
	    (listen_addr[unix_prefix_len] != '@'))
		    needs_mntns |= LISTEN_NEEDS_MNTNS;

	if ((strncmp(connect_addr, "unix:", unix_prefix_len) == 0) &&
	    (connect_addr[unix_prefix_len] != '@'))
		    needs_mntns |= CONNECT_NEEDS_MNTNS;

	ret = socketpair(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0, sk_fds);
	if (ret < 0) {
		fprintf(stderr,
			"%s - Failed to create anonymous unix socket pair\n",
			strerror(errno));
		_exit(EXIT_FAILURE);
	}

	pid = fork();
	if (pid < 0) {
		fprintf(stderr, "%s - Failed to create new process\n",
			strerror(errno));
		_exit(EXIT_FAILURE);
	}

	if (pid == 0) {
		int listen_nsfd;
		int setns_flags;

		whoami = FORKPROXY_CHILD;

		ret = close(sk_fds[0]);
		if (ret < 0)
			fprintf(stderr, "%s - Failed to close fd %d\n",
				strerror(errno), sk_fds[0]);

		listen_nsfd = pidfd_nsfd(listen_pidfd, listen_pid);
		if (listen_nsfd < 0) {
			fprintf(stderr, "Error: %m - Failed to safely open namespace file descriptor based on pidfd %d\n", listen_pidfd);
			_exit(EXIT_FAILURE);
		}

		// Attach to the namespaces of the listener
		setns_flags = CLONE_NEWNET;

		if (in_same_namespace(getpid(), listen_nsfd, "user") > 0)
			setns_flags |= CLONE_NEWUSER;

		if (needs_mntns & LISTEN_NEEDS_MNTNS)
			setns_flags |= CLONE_NEWNS;

		if (!change_namespaces(listen_pidfd, listen_nsfd, setns_flags)) {
			fprintf(stderr, "Error: %m - Failed setns to listener namespaces\n");
			_exit(EXIT_FAILURE);
		}

		// Complete switch to the user namespace of the connector
		if (setns_flags & CLONE_NEWUSER)
			finalize_userns();

		close_prot_errno_disarm(listen_nsfd);
		close_prot_errno_disarm(listen_pidfd);

		ret = dup3(sk_fds[1], FORKPROXY_UDS_SOCK_FD_NUM, O_CLOEXEC);
		if (ret < 0) {
			fprintf(stderr,
				"%s - Failed to duplicate fd %d to fd 200\n",
				strerror(errno), sk_fds[1]);
			_exit(EXIT_FAILURE);
		}

		ret = close(sk_fds[1]);
		if (ret < 0)
			fprintf(stderr, "%s - Failed to close fd %d\n",
				strerror(errno), sk_fds[1]);
	} else {
		pthread_t thread;
		int connect_nsfd;
		int setns_flags;

		whoami = FORKPROXY_PARENT;

		ret = close(sk_fds[1]);
		if (ret < 0)
			fprintf(stderr, "%s - Failed to close fd %d\n",
				strerror(errno), sk_fds[1]);

		connect_nsfd = pidfd_nsfd(connect_pidfd, connect_pid);
		if (connect_nsfd < 0) {
			fprintf(stderr, "Error: %m - Failed to safely open namespace file descriptor based on pidfd %d\n", connect_pidfd);
			_exit(EXIT_FAILURE);
		}

		// Attach to the namespaces of the connector
		setns_flags = CLONE_NEWNET;

		if (in_same_namespace(getpid(), connect_nsfd, "user") > 0)
			setns_flags |= CLONE_NEWUSER;

		if (needs_mntns & CONNECT_NEEDS_MNTNS)
			setns_flags |= CLONE_NEWNS;

		if (!change_namespaces(connect_pidfd, connect_nsfd, setns_flags)) {
			fprintf(stderr, "Error: %m - Failed setns to connector namespaces\n");
			_exit(EXIT_FAILURE);
		}

		// Complete switch to the user namespace of the connector
		if (setns_flags & CLONE_NEWUSER)
			finalize_userns();

		close_prot_errno_disarm(connect_nsfd);
		close_prot_errno_disarm(connect_pidfd);

		ret = dup3(sk_fds[0], FORKPROXY_UDS_SOCK_FD_NUM, O_CLOEXEC);
		if (ret < 0) {
			fprintf(stderr,
				"%s - Failed to duplicate fd %d to fd 200\n",
				strerror(errno), sk_fds[1]);
			_exit(EXIT_FAILURE);
		}

		ret = close(sk_fds[0]);
		if (ret < 0)
			fprintf(stderr, "%s - Failed to close fd %d\n",
				strerror(errno), sk_fds[0]);

		// Usually we should wait for the child process somewhere here.
		// But we cannot really do this. The listener file descriptors
		// are retrieved in the go runtime but at that point we have
		// already double-fork()ed to daemonize ourselves and so we
		// can't wait on the child anymore after we received the
		// listener fds. On the other hand, if we wait on the child
		// here we wait on the child before the receive. However, if we
		// do this then we can end up in a situation where the socket
		// send buffer is full and we need to retrieve some file
		// descriptors first before we can go on sending more. But this
		// won't be possible because we're waiting before the call to
		// receive the file descriptor in the go runtime. Luckily, we
		// can just rely on init doing it's job and reaping the zombie
		// process. So, technically unsatisfying but pragmatically
		// correct.

		// Create detached waiting thread after all namespace
		// interactions have concluded since some of them require
		// single-threadedness.
		if (pthread_create(&thread, NULL, async_wait_kludge, INT_TO_PTR(pid)) ||
		    pthread_detach(thread)) {
			fprintf(stderr, "%m - Failed to create detached thread\n");
			_exit(EXIT_FAILURE);
		}
	}
}
*/
import "C"

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/lxc/incus/v7/internal/linux"
	"github.com/lxc/incus/v7/internal/netutils"
	"github.com/lxc/incus/v7/internal/server/daemon"
	deviceConfig "github.com/lxc/incus/v7/internal/server/device/config"
	"github.com/lxc/incus/v7/internal/server/network"
	_ "github.com/lxc/incus/v7/shared/cgo" // Used by cgo
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/util"
)

const forkproxyUDSSockFDNum int = C.FORKPROXY_UDS_SOCK_FD_NUM

type cmdForkproxy struct {
	global *cmdGlobal
}

// Limits on what a single proxy device may hold open on the host.
const (
	forkproxyMaxConns    = 4096
	forkproxyMaxSessions = 4096
)

// UDP session tracking (map "listener and client tuple" to udp session).
var (
	udpSessions     = map[string]*udpSession{}
	udpSessionsLock sync.Mutex
	activeConns     atomic.Int64
	warnLast        atomic.Int64
)

type udpSession struct {
	client    net.Addr
	target    net.Conn
	timer     *time.Timer
	timerLock sync.Mutex
}

func (c *cmdForkproxy) command() *cobra.Command {
	// Main subcommand
	cmd := &cobra.Command{}
	cmd.Use = "forkproxy <listen PID> <listen PidFd> <listen address> <connect PID> <connect PidFd> <connect address> <log path> <pid path> <listen gid> <listen uid> <listen mode> <security gid> <security uid>"
	cmd.Short = "Setup network connection proxying"
	cmd.Long = `Description:
  Setup network connection proxying

  This internal command will spawn a new proxy process for a particular
  container, connecting one side to the host and the other to the
  container.
`
	cmd.Args = cobra.ExactArgs(12)
	cmd.RunE = c.run
	cmd.Hidden = true

	return cmd
}

func rearmUDPFd(epFd C.int, connFd C.int) {
	var ev C.struct_epoll_event
	ev.events = C.EPOLLIN | C.EPOLLONESHOT
	*(*C.int)(unsafe.Add(unsafe.Pointer(&ev), unsafe.Sizeof(ev.events))) = connFd
	ret := C.epoll_ctl(epFd, C.EPOLL_CTL_MOD, connFd, &ev)
	if ret < 0 {
		fmt.Println("Error: Failed to add listener fd to epoll instance")
	}
}

// proxyWarn prints a warning, at most one per second as the peer controls how often they occur.
func proxyWarn(format string, args ...any) {
	now := time.Now().UnixNano()
	last := warnLast.Load()
	if now-last < int64(time.Second) || !warnLast.CompareAndSwap(last, now) {
		return
	}

	fmt.Printf("Warning: "+format+"\n", args...)
}

// drainUDPFd discards whatever datagram woke the listener so it doesn't wake it again.
func drainUDPFd(connFd C.int) {
	buf := make([]byte, 1)
	_, _, _ = unix.Recvfrom(int(connFd), buf, unix.MSG_DONTWAIT|unix.MSG_TRUNC)
}

// relayConn runs a relay for one accepted connection, refusing it when too many are open.
func relayConn(srcConn net.Conn, dstConn net.Conn, relay func(net.Conn, net.Conn)) {
	if activeConns.Add(1) > forkproxyMaxConns {
		activeConns.Add(-1)
		_ = srcConn.Close()
		_ = dstConn.Close()
		proxyWarn("Too many open connections, refusing new ones")
		return
	}

	go func() {
		defer activeConns.Add(-1)
		relay(srcConn, dstConn)
	}()
}

func listenerInstance(epFd C.int, lAddr *deviceConfig.ProxyAddress, cAddr *deviceConfig.ProxyAddress, connFd C.int, lStruct *lStruct, proxy bool) error {
	// Single or multiple port -> single port
	connectAddr := cAddr.Address
	if cAddr.ConnType != "unix" {
		connectPort := cAddr.Ports[0]
		if lAddr.ConnType != "unix" && cAddr.ConnType != "unix" && len(cAddr.Ports) > 1 {
			// multiple port -> multiple port
			connectPort = cAddr.Ports[(*lStruct).lAddrIndex]
		}

		connectAddr = net.JoinHostPort(cAddr.Address, fmt.Sprintf("%d", connectPort))
	}

	if lAddr.ConnType == "udp" {
		// This only handles udp <-> udp. The C constructor will have verified this before
		go func() {
			srcConn, err := net.FileConn((*lStruct).f)
			if err != nil {
				proxyWarn("Failed to re-assemble listener: %v", err)
				drainUDPFd(connFd)
				time.Sleep(100 * time.Millisecond)
				rearmUDPFd(epFd, connFd)
				return
			}

			dstConn, err := net.Dial(cAddr.ConnType, connectAddr)
			if err != nil {
				proxyWarn("Failed to connect to target: %v", err)
				_ = srcConn.Close()
				drainUDPFd(connFd)
				time.Sleep(100 * time.Millisecond)
				rearmUDPFd(epFd, connFd)
				return
			}

			genericRelay(srcConn, dstConn)
			rearmUDPFd(epFd, connFd)
		}()

		return nil
	}

	// Accept a new client
	listener := (*lStruct).lConn
	srcConn, err := (*listener).Accept()
	if err != nil {
		// The listener stays readable, don't spin on it.
		time.Sleep(100 * time.Millisecond)
		return fmt.Errorf("Failed to accept new connection: %w", err)
	}

	dstConn, err := net.Dial(cAddr.ConnType, connectAddr)
	if err != nil {
		_ = srcConn.Close()
		return fmt.Errorf("Failed to connect to target: %w", err)
	}

	if proxy && cAddr.ConnType == "tcp" {
		if lAddr.ConnType == "unix" {
			_, _ = dstConn.Write([]byte("PROXY UNKNOWN\r\n"))
		} else {
			cHost, cPort, err := net.SplitHostPort(srcConn.RemoteAddr().String())
			if err != nil {
				return err
			}

			dHost, dPort, err := net.SplitHostPort(srcConn.LocalAddr().String())
			if err != nil {
				return err
			}

			proto := srcConn.LocalAddr().Network()
			proto = strings.ToUpper(proto)
			if strings.Contains(cHost, ":") {
				proto = fmt.Sprintf("%s6", proto)
			} else {
				proto = fmt.Sprintf("%s4", proto)
			}

			_, _ = fmt.Fprintf(dstConn, "PROXY %s %s %s %s %s\r\n", proto, cHost, dHost, cPort, dPort)
		}
	}

	if cAddr.ConnType == "unix" && lAddr.ConnType == "unix" {
		// Handle OOB if both src and dst are using unix sockets
		relayConn(srcConn, dstConn, unixRelay)
	} else {
		relayConn(srcConn, dstConn, genericRelay)
	}

	return nil
}

type lStruct struct {
	f          *os.File
	lConn      *net.Listener
	lAddrIndex int
}

func (c *cmdForkproxy) run(cmd *cobra.Command, args []string) error {
	// Only root should run this
	if os.Geteuid() != 0 {
		return errors.New("This must be run as root")
	}

	// Quick checks.
	if len(args) != 12 {
		_ = cmd.Help()

		if len(args) == 0 {
			return nil
		}

		return errors.New("Missing required arguments")
	}

	// Check where we are in initialization
	if C.whoami != C.FORKPROXY_PARENT && C.whoami != C.FORKPROXY_CHILD {
		return errors.New("Failed to call forkproxy constructor")
	}

	listenAddr := args[2]
	lAddr, err := network.ProxyParseAddr(listenAddr)
	if err != nil {
		return err
	}

	connectAddr := args[5]
	cAddr, err := network.ProxyParseAddr(connectAddr)
	if err != nil {
		return err
	}

	if (lAddr.ConnType == "udp" || lAddr.ConnType == "tcp") && cAddr.ConnType == "udp" || cAddr.ConnType == "tcp" {
		err := errors.New("Invalid port range")
		if len(lAddr.Ports) > 1 && len(cAddr.Ports) > 1 && (len(cAddr.Ports) != len(lAddr.Ports)) {
			fmt.Println(err)
			return err
		} else if len(lAddr.Ports) == 1 && len(cAddr.Ports) > 1 {
			fmt.Println(err)
			return err
		}
	}

	if C.whoami == C.FORKPROXY_CHILD {
		defer logger.WarnOnError(func() error { return unix.Close(forkproxyUDSSockFDNum) }, "Failed to close socket")

		if lAddr.ConnType == "unix" && !lAddr.Abstract {
			var listenDir *os.File
			var listenName string
			var err error

			// Resolve the directory only once, local users may control part of the path.
			for range 10 {
				listenDir, listenName, err = openListenDir(lAddr.Address)
				if !errors.Is(err, fs.ErrNotExist) {
					break
				}

				time.Sleep(500 * time.Millisecond)
			}

			if err != nil {
				fmt.Printf("Error: Failed to open listen socket directory: %v\n", err)
				return err
			}

			err = listenDir.Chdir()
			_ = listenDir.Close()
			if err != nil {
				return err
			}

			// The prefix keeps a name starting with "@" from becoming an abstract socket.
			lAddr.Address = "./" + listenName

			err = os.Remove(lAddr.Address)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}

			// Bind the socket with its final mode, so it's never briefly world-accessible and needs no chmod by path.
			if args[8] != "" {
				mode, err := strconv.ParseUint(args[8], 8, 0)
				if err != nil {
					return err
				}

				unix.Umask(int(^mode & 0o777))
			}
		}

		var listenAddresses []string
		if lAddr.ConnType == "unix" {
			listenAddresses = []string{lAddr.Address}
		} else {
			listenPortCount := len(lAddr.Ports)
			listenAddresses = make([]string, 0, listenPortCount)

			for i := range listenPortCount {
				listenAddresses = append(listenAddresses, net.JoinHostPort(lAddr.Address, fmt.Sprintf("%d", lAddr.Ports[i])))
			}
		}

		for _, listenAddress := range listenAddresses {
			file, err := getListenerFile(lAddr.ConnType, listenAddress)
			if err != nil {
				return err
			}

		sAgain:
			err = netutils.AbstractUnixSendFd(forkproxyUDSSockFDNum, int(file.Fd()))
			if err != nil {
				ok, errno := linux.GetErrno(err)
				if ok && errors.Is(errno, unix.EAGAIN) {
					goto sAgain
				}

				break
			}

			_ = file.Close()
		}

		if lAddr.ConnType == "unix" && !lAddr.Abstract {
			var err error

			listenAddrGID := -1
			if args[6] != "" {
				listenAddrGID, err = strconv.Atoi(args[6])
				if err != nil {
					return err
				}
			}

			listenAddrUID := -1
			if args[7] != "" {
				listenAddrUID, err = strconv.Atoi(args[7])
				if err != nil {
					return err
				}
			}

			if listenAddrGID != -1 || listenAddrUID != -1 {
				// Chown the socket itself, never a path a local user may have swapped for a symlink.
				fd, err := unix.Open(lAddr.Address, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
				if err != nil {
					return err
				}

				var st unix.Stat_t
				err = unix.Fstat(fd, &st)
				if err != nil {
					_ = unix.Close(fd)
					return err
				}

				if st.Mode&unix.S_IFMT == unix.S_IFSOCK {
					err = unix.Fchownat(fd, "", listenAddrUID, listenAddrGID, unix.AT_EMPTY_PATH)
					if err != nil {
						_ = unix.Close(fd)
						return err
					}
				}

				_ = unix.Close(fd)
			}
		}

		return err
	}

	addrRecvCount := 1
	if lAddr.ConnType != "unix" {
		addrRecvCount = len(lAddr.Ports)
	}

	files := []*os.File{}
	for i := 0; i < addrRecvCount; i++ {
	rAgain:
		f, err := netutils.AbstractUnixReceiveFd(forkproxyUDSSockFDNum, netutils.UnixFdsAcceptExact)
		if err != nil {
			ok, errno := linux.GetErrno(err)
			if ok && errors.Is(errno, unix.EAGAIN) {
				goto rAgain
			}

			fmt.Printf("Error: Failed to receive fd from listener process: %v\n", err)
			_ = unix.Close(forkproxyUDSSockFDNum)
			return err
		}

		if f == nil {
			fmt.Println("Error: Failed to receive fd from listener process")
			_ = unix.Close(forkproxyUDSSockFDNum)
			return err
		}

		files = append(files, f)
	}

	_ = unix.Close(forkproxyUDSSockFDNum)

	var listenerMap map[int]*lStruct

	isUDPListener := lAddr.ConnType == "udp"
	listenerMap = make(map[int]*lStruct, addrRecvCount)
	if isUDPListener {
		for i, f := range files {
			listenerMap[int(f.Fd())] = &lStruct{
				f:          f,
				lAddrIndex: i,
			}
		}
	} else {
		for i, f := range files {
			listener, err := net.FileListener(f)
			if err != nil {
				fmt.Printf("Error: Failed to re-assemble listener: %v\n", err)
				return err
			}

			listenerMap[int(f.Fd())] = &lStruct{
				lConn:      &listener,
				lAddrIndex: i,
			}
		}
	}

	// Drop privilege if requested
	gid := uint64(0)
	if args[9] != "" {
		gid, err = strconv.ParseUint(args[9], 10, 32)
		if err != nil {
			return err
		}
	}

	uid := uint64(0)
	if args[10] != "" {
		uid, err = strconv.ParseUint(args[10], 10, 32)
		if err != nil {
			return err
		}
	}

	if uid != 0 || gid != 0 {
		ret := C.switch_uid_gid(C.uint32_t(uid), C.uint32_t(gid))
		if ret < 0 {
			return fmt.Errorf("Failed to switch to uid %d and gid %d", uid, gid)
		}
	}

	// Handle SIGTERM which is sent when the proxy is to be removed
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, unix.SIGTERM)

	if lAddr.ConnType == "unix" && !lAddr.Abstract {
		defer logger.WarnOnError(func() error {
			listenDir, listenName, err := openListenDir(lAddr.Address)
			if err != nil {
				return err
			}

			defer func() { _ = listenDir.Close() }()

			return unix.Unlinkat(int(listenDir.Fd()), listenName, 0)
		}, "Failed to remove socket")
	}

	epFd := C.epoll_create1(C.EPOLL_CLOEXEC)
	if epFd < 0 {
		return errors.New("Failed to create new epoll instance")
	}

	// Wait for SIGTERM and close the listener in order to exit the loop below
	self := unix.Getpid()
	go func() {
		<-sigs
		for _, f := range files {
			C.epoll_ctl(epFd, C.EPOLL_CTL_DEL, C.int(f.Fd()), nil)
			_ = f.Close()
		}

		_ = unix.Close(int(epFd))

		if !isUDPListener {
			for _, l := range listenerMap {
				conn := (*l).lConn
				_ = (*conn).Close()
			}
		}

		_ = unix.Kill(self, unix.SIGKILL)
	}()
	defer logger.WarnOnError(func() error { return unix.Kill(self, unix.SIGTERM) }, "Failed to send SIGTERM")

	for _, f := range files {
		var ev C.struct_epoll_event
		ev.events = C.EPOLLIN
		if isUDPListener {
			ev.events |= C.EPOLLONESHOT
		}

		*(*C.int)(unsafe.Pointer(&ev.data)) = C.int(f.Fd())
		ret := C.epoll_ctl(epFd, C.EPOLL_CTL_ADD, C.int(f.Fd()), &ev)
		if ret < 0 {
			return errors.New("Error: Failed to add listener fd to epoll instance")
		}
	}

	// This line is used by the daemon to check forkproxy has started OK.
	fmt.Println("Status: Started")

	for {
		var events [10]C.struct_epoll_event

		nfds := C.lxc_epoll_wait_nointr(epFd, &events[0], 10, -1)
		if nfds < 0 {
			fmt.Println("Error: Failed to wait on epoll instance")
			break
		}

		for i := range nfds {
			curFd := *(*C.int)(unsafe.Pointer(&events[i].data))
			srcConn, ok := listenerMap[int(curFd)]
			if !ok {
				continue
			}

			err := listenerInstance(epFd, lAddr, cAddr, curFd, srcConn, util.IsTrue(args[11]))
			if err != nil {
				proxyWarn("Failed to prepare new listener instance: %v", err)
			}
		}
	}

	fmt.Println("Status: Stopping proxy")
	return nil
}

func proxyCopy(dst net.Conn, src net.Conn) error {
	var err error

	// Attempt casting to UDP connections
	srcUDP, srcIsUDP := src.(*net.UDPConn)
	dstUDP, dstIsUDP := dst.(*net.UDPConn)

	// The listener relay dials a target per session, keep the original for that.
	target := dst
	var curSession *udpSession
	var curKey string

	buf := make([]byte, 32*1024)
	for {
	rAgain:
		var nr int
		var er error

		if srcIsUDP && srcUDP.RemoteAddr() == nil {
			var addr net.Addr
			nr, addr, er = srcUDP.ReadFrom(buf)
			if er == nil {
				// Sessions are per listener, the same client may use several.
				key := src.LocalAddr().String() + "|" + addr.String()

				udpSessionsLock.Lock()
				us, ok := udpSessions[key]
				if !ok && len(udpSessions) >= forkproxyMaxSessions {
					udpSessionsLock.Unlock()
					proxyWarn("Too many UDP sessions, dropping datagram")
					continue
				}

				udpSessionsLock.Unlock()

				if !ok {
					dc, err := net.Dial(target.RemoteAddr().Network(), target.RemoteAddr().String())
					if err != nil {
						proxyWarn("Failed to connect to target: %v", err)
						continue
					}

					us = &udpSession{
						client: addr,
						target: dc,
					}

					us.timer = time.AfterFunc(30*time.Minute, func() {
						_ = us.target.Close()

						udpSessionsLock.Lock()
						if udpSessions[key] == us {
							delete(udpSessions, key)
						}

						udpSessionsLock.Unlock()
					})

					// Another datagram may have created the session meanwhile.
					udpSessionsLock.Lock()
					existing, exists := udpSessions[key]
					if exists {
						us.timer.Stop()
						_ = dc.Close()
						us = existing
					} else {
						udpSessions[key] = us
					}

					udpSessionsLock.Unlock()

					if !exists {
						go func() { _ = proxyCopy(src, dc) }()
					}
				}

				us.timerLock.Lock()
				us.timer.Reset(30 * time.Minute)
				us.timerLock.Unlock()

				curSession = us
				curKey = key
				dst = us.target
				dstUDP, dstIsUDP = dst.(*net.UDPConn)
			}
		} else {
			nr, er = src.Read(buf)
		}

		// keep retrying on EAGAIN
		ok, errno := linux.GetErrno(er)
		if ok && errors.Is(errno, unix.EAGAIN) {
			goto rAgain
		}

		if nr > 0 {
		wAgain:
			var nw int
			var ew error

			if dstIsUDP && dstUDP.RemoteAddr() == nil {
				var us *udpSession

				udpSessionsLock.Lock()
				for _, v := range udpSessions {
					if v.target.LocalAddr().String() == src.LocalAddr().String() {
						us = v
						break
					}
				}
				udpSessionsLock.Unlock()

				if us == nil {
					return errors.New("Connection expired")
				}

				us.timerLock.Lock()
				us.timer.Reset(30 * time.Minute)
				us.timerLock.Unlock()

				nw, ew = dstUDP.WriteTo(buf[0:nr], us.client)
			} else {
				nw, ew = dst.Write(buf[0:nr])
			}

			// keep retrying on EAGAIN
			ok, errno := linux.GetErrno(ew)
			if ok && errors.Is(errno, unix.EAGAIN) {
				goto wAgain
			}

			if ew != nil || nr != nw {
				if ew == nil {
					ew = io.ErrShortWrite
				}

				// One session failing mustn't take the listener down with it.
				if srcIsUDP && srcUDP.RemoteAddr() == nil {
					proxyWarn("Failed to relay to target: %v", ew)
					curSession.timer.Stop()
					_ = curSession.target.Close()

					udpSessionsLock.Lock()
					if udpSessions[curKey] == curSession {
						delete(udpSessions, curKey)
					}

					udpSessionsLock.Unlock()
					continue
				}

				err = ew
				break
			}
		}
		if er != nil {
			if er != io.EOF {
				err = er
			}

			break
		}
	}

	return err
}

func genericRelay(dst net.Conn, src net.Conn) {
	relayer := func(src net.Conn, dst net.Conn, ch chan error) {
		ch <- proxyCopy(src, dst)
		close(ch)
	}

	chSend := make(chan error)
	chRecv := make(chan error)

	go relayer(src, dst, chRecv)

	_, isUDP := dst.(*net.UDPConn)
	if !isUDP {
		go relayer(dst, src, chSend)
	}

	select {
	case errSnd := <-chSend:
		relayWarn("sending", errSnd)
	case errRcv := <-chRecv:
		relayWarn("reading", errRcv)
	}

	_ = src.Close()
	_ = dst.Close()

	// Empty the channels
	if !isUDP {
		relayWarn("sending", <-chSend)
	}

	relayWarn("reading", <-chRecv)
}

// relayWarn reports a relay error when running in debug mode.
func relayWarn(action string, err error) {
	if daemon.Debug && err != nil {
		fmt.Printf("Warning: Error while %s data: %v\n", action, err)
	}
}

func unixRelayer(src *net.UnixConn, dst *net.UnixConn, ch chan error) {
	defer close(ch)

	dataBuf := make([]byte, 4096)
	oobBuf := make([]byte, 4096)

	for {
		// Read from the source
	readAgain:
		sData, sOob, _, _, err := src.ReadMsgUnix(dataBuf, oobBuf)
		if err != nil {
			ok, errno := linux.GetErrno(err)
			if ok && errors.Is(errno, unix.EAGAIN) {
				goto readAgain
			}

			ch <- err
			return
		}

		// The received descriptors are ours to close whatever happens next.
		var fds []int
		closeFds := func() {
			for _, fd := range fds {
				_ = unix.Close(fd)
			}
		}

		if sOob > 0 {
			entries, err := unix.ParseSocketControlMessage(oobBuf[:sOob])
			if err != nil {
				ch <- err
				return
			}

			for _, msg := range entries {
				msgFds, err := unix.ParseUnixRights(&msg)
				if err != nil {
					closeFds()
					ch <- err
					return
				}

				fds = append(fds, msgFds...)
			}
		}

		// Send to the destination
	writeAgain:
		tData, tOob, err := dst.WriteMsgUnix(dataBuf[:sData], oobBuf[:sOob], nil)
		if err != nil {
			ok, errno := linux.GetErrno(err)
			if ok && errors.Is(errno, unix.EAGAIN) {
				goto writeAgain
			}

			closeFds()
			ch <- err
			return
		}

		closeFds()

		if sData != tData || sOob != tOob {
			ch <- errors.New("Lost oob data during transfer")
			return
		}
	}
}

func unixRelay(dst net.Conn, src net.Conn) {
	chSend := make(chan error)
	go unixRelayer(dst.(*net.UnixConn), src.(*net.UnixConn), chSend)

	chRecv := make(chan error)
	go unixRelayer(src.(*net.UnixConn), dst.(*net.UnixConn), chRecv)

	select {
	case errSnd := <-chSend:
		relayWarn("sending", errSnd)
	case errRcv := <-chRecv:
		relayWarn("reading", errRcv)
	}

	_ = src.Close()
	_ = dst.Close()

	// Empty the channels
	relayWarn("sending", <-chSend)
	relayWarn("reading", <-chRecv)
}

// openListenDir opens the directory of a unix socket path, only following symlinks owned by root.
func openListenDir(path string) (*os.File, string, error) {
	openFlags := unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC

	dirPath, name := filepath.Split(path)
	if name == "" {
		return nil, "", fmt.Errorf("Invalid socket path %q", path)
	}

	root := "/"
	if !strings.HasPrefix(dirPath, "/") {
		root = "."
	}

	dirFd, err := unix.Open(root, openFlags|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, "", err
	}

	defer func() { _ = unix.Close(dirFd) }()

	components := strings.Split(dirPath, "/")
	links := 0

	for len(components) > 0 {
		component := components[0]
		components = components[1:]

		if component == "" || component == "." {
			continue
		}

		// Directories are opened as such so that automounts get triggered.
		fd, err := unix.Openat(dirFd, component, openFlags|unix.O_DIRECTORY, 0)
		if err == nil {
			_ = unix.Close(dirFd)
			dirFd = fd

			continue
		}

		if !errors.Is(err, unix.ENOTDIR) {
			return nil, "", &os.PathError{Op: "open", Path: component, Err: err}
		}

		// Open without O_DIRECTORY so that symlinks can be told apart.
		fd, err = unix.Openat(dirFd, component, openFlags, 0)
		if err != nil {
			return nil, "", &os.PathError{Op: "open", Path: component, Err: err}
		}

		var stat unix.Stat_t
		err = unix.Fstat(fd, &stat)
		if err != nil {
			_ = unix.Close(fd)
			return nil, "", err
		}

		if stat.Mode&unix.S_IFMT != unix.S_IFLNK {
			_ = unix.Close(fd)
			return nil, "", &os.PathError{Op: "open", Path: component, Err: unix.ENOTDIR}
		}

		if stat.Uid != 0 {
			_ = unix.Close(fd)
			return nil, "", fmt.Errorf("Refusing to follow symlink %q as it isn't owned by root", component)
		}

		buf := make([]byte, unix.PathMax)
		n, err := unix.Readlinkat(fd, "", buf)
		_ = unix.Close(fd)
		if err != nil {
			return nil, "", err
		}

		links++
		if links > 40 {
			return nil, "", unix.ELOOP
		}

		target := string(buf[:n])
		if strings.HasPrefix(target, "/") {
			fd, err = unix.Open("/", openFlags|unix.O_DIRECTORY, 0)
			if err != nil {
				return nil, "", err
			}

			_ = unix.Close(dirFd)
			dirFd = fd
		}

		components = append(strings.Split(target, "/"), components...)
	}

	// Hand over a duplicate as the descriptor used for the walk gets closed on return.
	fd, err := unix.FcntlInt(uintptr(dirFd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, "", err
	}

	return os.NewFile(uintptr(fd), dirPath), name, nil
}

func tryListen(protocol string, addr string) (net.Listener, error) {
	var listener net.Listener
	var err error

	for range 10 {
		listener, err = net.Listen(protocol, addr)
		if err == nil {
			break
		}

		time.Sleep(500 * time.Millisecond)
	}

	if err != nil {
		return nil, err
	}

	return listener, nil
}

func tryListenUDP(protocol string, addr string) (*os.File, error) {
	var UDPConn *net.UDPConn
	var err error

	udpAddr, err := net.ResolveUDPAddr(protocol, addr)
	if err != nil {
		return nil, err
	}

	for range 10 {
		UDPConn, err = net.ListenUDP(protocol, udpAddr)
		if err == nil {
			file, err := UDPConn.File()
			_ = UDPConn.Close()
			return file, err
		}

		time.Sleep(500 * time.Millisecond)
	}

	if err != nil {
		return nil, err
	}

	if UDPConn == nil {
		return nil, errors.New("Failed to setup UDP listener")
	}

	file, err := UDPConn.File()
	_ = UDPConn.Close()
	return file, err
}

// listenNetwork returns the IPv4-only network for the IPv4 wildcard address, as Go listens on IPv6 too otherwise.
func listenNetwork(protocol string, addr string) string {
	if protocol != "tcp" && protocol != "udp" {
		return protocol
	}

	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return protocol
	}

	ip := net.ParseIP(host)
	if ip == nil || ip.To4() == nil || !ip.IsUnspecified() {
		return protocol
	}

	return protocol + "4"
}

func getListenerFile(protocol string, addr string) (*os.File, error) {
	if protocol == "udp" {
		return tryListenUDP(listenNetwork(protocol, addr), addr)
	}

	listener, err := tryListen(listenNetwork(protocol, addr), addr)
	if err != nil {
		return nil, fmt.Errorf("Failed to listen on %s: %w", addr, err)
	}

	var file *os.File
	switch l := listener.(type) {
	case *net.TCPListener:
		file, err = l.File()
	case *net.UnixListener:
		file, err = l.File()
	default:
		return nil, errors.New("Could not get listener file: invalid listener type")
	}

	if err != nil {
		return nil, fmt.Errorf("Failed to get file from listener: %w", err)
	}

	return file, nil
}
