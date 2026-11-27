package main

/*
#include "config.h"

#include <ctype.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <sched.h>
#include <signal.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mount.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <unistd.h>

#include "incus.h"
#include "memory_utils.h"
#include "mount_utils.h"
#include "syscall_numbers.h"
#include "syscall_wrappers.h"

// Open the parent of path without following symlinks and set name to the last component (modifies path).
static int open_parent_nofollow(char *path, bool create, char **name)
{
	__do_close int dir_fd = -EBADF;
	char *component, *next, *saveptr = NULL;

	dir_fd = open("/", O_PATH | O_DIRECTORY | O_CLOEXEC);
	if (dir_fd < 0)
		return -1;

	component = strtok_r(path, "/", &saveptr);
	if (!component) {
		errno = EINVAL;
		return -1;
	}

	for (;; component = next) {
		int fd;

		if (strcmp(component, "..") == 0) {
			errno = EINVAL;
			return -1;
		}

		next = strtok_r(NULL, "/", &saveptr);
		if (!next)
			break;

		if (create && mkdirat(dir_fd, component, 0755) && errno != EEXIST)
			return -1;

		fd = openat(dir_fd, component, O_PATH | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
		if (fd < 0)
			return -1;

		close(dir_fd);
		dir_fd = fd;
	}

	*name = component;
	return move_fd(dir_fd);
}

// Create the mount point if needed and open it without following symlinks.
static int open_mount_target(const char *dest, bool is_dir)
{
	__do_free char *path = NULL;
	__do_close int parent_fd = -EBADF, dest_fd = -EBADF;
	char *name;
	struct stat st;
	int ret;

	path = strdup(dest);
	if (!path)
		return -1;

	parent_fd = open_parent_nofollow(path, true, &name);
	if (parent_fd < 0)
		return -1;

	// Replace whatever can't be used as the mount point.
	ret = fstatat(parent_fd, name, &st, AT_SYMLINK_NOFOLLOW);
	if (ret == 0 && (S_ISLNK(st.st_mode) || S_ISDIR(st.st_mode) != is_dir)) {
		ret = unlinkat(parent_fd, name, S_ISDIR(st.st_mode) ? AT_REMOVEDIR : 0);
		if (ret)
			return -1;
	}

	if (is_dir)
		ret = mkdirat(parent_fd, name, 0000);
	else
		ret = mknodat(parent_fd, name, S_IFREG | 0000, 0);
	if (ret && errno != EEXIST)
		return -1;

	dest_fd = openat(parent_fd, name, O_PATH | O_NOFOLLOW | O_CLOEXEC);
	if (dest_fd < 0)
		return -1;

	// The instance may have replaced it in the meantime.
	ret = fstat(dest_fd, &st);
	if (ret)
		return -1;

	if (S_ISLNK(st.st_mode) || S_ISDIR(st.st_mode) != is_dir) {
		errno = ELOOP;
		return -1;
	}

	return move_fd(dest_fd);
}

// Create the mount point, failing with EEXIST if anything (even a dangling symlink) is at that path.
static int create_mount_target(const char *dest)
{
	__do_free char *path = NULL;
	__do_close int parent_fd = -EBADF;
	char *name;

	path = strdup(dest);
	if (!path)
		return -1;

	parent_fd = open_parent_nofollow(path, false, &name);
	if (parent_fd < 0)
		return -1;

	// The descriptor refers to the file created here, whatever happens to its name afterwards.
	return openat(parent_fd, name, O_RDONLY | O_CREAT | O_EXCL | O_NOFOLLOW | O_CLOEXEC, 0000);
}

static int lxc_safe_ulong(const char *numstr, unsigned long *converted)
{
	char *err = NULL;
	unsigned long int uli;

	while (isspace(*numstr))
		numstr++;

	if (*numstr == '-')
		return -EINVAL;

	errno = 0;
	uli = strtoul(numstr, &err, 0);
	if (errno == ERANGE && uli == ULONG_MAX)
		return -ERANGE;

	if (err == numstr || *err != '\0')
		return -EINVAL;

	*converted = uli;
	return 0;
}

static void do_incus_forkmount(int pidfd, int ns_fd)
{
	__do_close int src_fd = -EBADF, dest_fd = -EBADF;
	unsigned long mntflags = 0;
	int fd_tree = -EBADF;
	int ret;
	char *src, *dest, *idmapType, *flags, *exclusive;
	struct stat sb;

	src = advance_arg(true);
	dest = advance_arg(true);
	idmapType = advance_arg(true);
	flags = advance_arg(true);
	exclusive = advance_arg(true);

	if (strcmp(idmapType, "idmapped") == 0) {
		int fd_mntns, fd_userns;

		fd_userns = preserve_ns(-ESRCH, ns_fd, "user");
		if (fd_userns < 0) {
			fprintf(stderr, "Failed to open user namespace of container: %s\n", strerror(errno));
			_exit(1);
		}

		fd_mntns = preserve_ns(getpid(), -EBADF, "mnt");
		if (fd_mntns < 0) {
			fprintf(stderr, "Failed to open mount namespace of container: %s\n", strerror(errno));
			_exit(1);
		}

		if (!change_namespaces(pidfd, ns_fd, CLONE_NEWNS)) {
			fprintf(stderr, "Failed setns to container mount namespace: %s\n", strerror(errno));
			_exit(1);
		}

		fd_tree = mount_detach_idmap(src, fd_userns);
		if (fd_tree < 0) {
			fprintf(stderr, "Failed to create detached idmapped mount \"%s\": %s\n", src, strerror(errno));
			_exit(1);
		}

		ret = setns(fd_mntns, CLONE_NEWNS);
		if (ret) {
			fprintf(stderr, "Failed to switch to original mount namespace: %s\n", strerror(errno));
			_exit(1);
		}

		close_prot_errno_disarm(fd_userns);
		close_prot_errno_disarm(fd_mntns);
	}

	attach_userns_fd(ns_fd);

	if (!change_namespaces(pidfd, ns_fd, CLONE_NEWNS)) {
		fprintf(stderr, "Failed setns to container mount namespace: %s\n", strerror(errno));
		_exit(1);
	}

	if (stat(src, &sb) < 0) {
		fprintf(stderr, "Mount source doesn't exist: %s\n", strerror(errno));
		_exit(1);
	}

	if (strcmp(exclusive, "1") == 0) {
		if (S_ISDIR(sb.st_mode)) {
			fprintf(stderr, "Exclusive mounts are only supported for files\n");
			_exit(1);
		}

		dest_fd = create_mount_target(dest);
		if (dest_fd < 0 && errno == EEXIST) {
			fprintf(stderr, "Mount destination %s already exists\n", dest);
			_exit(EEXIST);
		}
	} else {
		dest_fd = open_mount_target(dest, S_ISDIR(sb.st_mode));
	}

	if (dest_fd < 0) {
		fprintf(stderr, "Failed to create mount destination %s: %s\n", dest, strerror(errno));
		_exit(1);
	}

	if (fd_tree >= 0) {
		ret = incus_move_mount(fd_tree, "", dest_fd, "", MOVE_MOUNT_F_EMPTY_PATH | MOVE_MOUNT_T_EMPTY_PATH);
		if (ret) {
			fprintf(stderr, "Failed to move detached mount to target from %d to %s: %s\n", fd_tree, dest, strerror(errno));
			_exit(1);
		}

		close_prot_errno_disarm(fd_tree);
		_exit(0);
	}

	ret = lxc_safe_ulong(flags, &mntflags);
	if (ret < 0)
		_exit(1);

	src_fd = open(src, O_PATH | O_CLOEXEC);
	if (src_fd < 0) {
		fprintf(stderr, "Failed to open mount source %s: %s\n", src, strerror(errno));
		_exit(1);
	}

	// This moves the mount along with any submounts (recursive mounts).
	ret = incus_move_mount(src_fd, "", dest_fd, "", MOVE_MOUNT_F_EMPTY_PATH | MOVE_MOUNT_T_EMPTY_PATH);
	if (ret) {
		fprintf(stderr, "Failed mounting %s onto %s: %s\n", src, dest, strerror(errno));
		_exit(1);
	}

	_exit(0);
}

static int lxc_safe_uint(const char *numstr, unsigned int *converted)
{
	char *err = NULL;
	unsigned long int uli;

	while (isspace(*numstr))
		numstr++;

	if (*numstr == '-')
		return -EINVAL;

	errno = 0;
	uli = strtoul(numstr, &err, 0);
	if (errno == ERANGE && uli == ULONG_MAX)
		return -ERANGE;

	if (err == numstr || *err != '\0')
		return -EINVAL;

	if (uli > UINT_MAX)
		return -ERANGE;

	*converted = (unsigned int)uli;
	return 0;
}

static int mnt_attributes_new(unsigned int old_flags, unsigned int *new_flags)
{
	unsigned int flags = 0;

	if (old_flags & MS_RDONLY) {
		flags |= MOUNT_ATTR_RDONLY;
		old_flags &= ~MS_RDONLY;
	}

	if (old_flags & MS_NOSUID) {
		flags |= MOUNT_ATTR_NOSUID;
		old_flags &= ~MS_NOSUID;
	}

	if (old_flags & MS_NODEV) {
		flags |= MOUNT_ATTR_NODEV;
		old_flags &= ~MS_NODEV;
	}

	if (old_flags & MS_NOEXEC) {
		flags |= MOUNT_ATTR_NOEXEC;
		old_flags &= ~MS_NOEXEC;
	}

	if (old_flags & MS_RELATIME) {
		flags |= MOUNT_ATTR_RELATIME;
		old_flags &= ~MS_RELATIME;
	}

	if (old_flags & MS_NOATIME) {
		flags |= MOUNT_ATTR_NOATIME;
		old_flags &= ~MS_NOATIME;
	}

	if (old_flags & MS_STRICTATIME) {
		flags |= MOUNT_ATTR_STRICTATIME;
		old_flags &= ~MS_STRICTATIME;
	}

	if (old_flags & MS_NODIRATIME) {
		flags |= MOUNT_ATTR_NODIRATIME;
		old_flags &= ~MS_NODIRATIME;
	}

	*new_flags |= flags;
	return old_flags;
}

// enter_locked_mntns joins a copy of the host mount table made under the container's user namespace,
// where every mount's read-only flag is locked, so a clone taken here stays locked in the container.
static int enter_locked_mntns(int ns_fd)
{
	__do_close int mnt_fd = -EBADF;
	pid_t pid;
	int status;

	pid = fork();
	if (pid < 0)
		return -1;

	if (pid == 0) {
		attach_userns_fd(ns_fd);

		if (unshare(CLONE_NEWNS) < 0)
			_exit(EXIT_FAILURE);

		raise(SIGSTOP);
		_exit(EXIT_SUCCESS);
	}

	if (waitpid(pid, &status, WUNTRACED) != pid || !WIFSTOPPED(status)) {
		kill(pid, SIGKILL);
		waitpid(pid, NULL, 0);
		return -1;
	}

	mnt_fd = preserve_ns(pid, -EBADF, "mnt");
	kill(pid, SIGKILL);
	waitpid(pid, NULL, 0);
	if (mnt_fd < 0)
		return -1;

	return setns(mnt_fd, CLONE_NEWNS);
}

static void do_move_forkmount(int pidfd, int ns_fd)
{
	__do_close int fs_fd = -EBADF, mnt_fd = -EBADF, fd_userns = -EBADF,
		       dest_fd = -EBADF;
	int ret;
	char *fstype, *src, *dest, *idmapType, *flags;
	unsigned int old_mntflags = 0, new_mntflags = 0;
	unsigned int open_tree_flags = OPEN_TREE_CLOEXEC | OPEN_TREE_CLONE;
	unsigned int setattr_flags = AT_EMPTY_PATH;
	struct stat st_src;

	fstype = advance_arg(true);
	src = advance_arg(true);
	dest = advance_arg(true);
	idmapType = advance_arg(true);
	flags = advance_arg(true);

	ret = lxc_safe_uint(flags, &old_mntflags);
	if (ret < 0)
		die("parse mount flags");

	mnt_attributes_new(old_mntflags, &new_mntflags);

	// A recursive mount needs its submounts cloned and idmapped too, as liblxc does at start.
	if (old_mntflags & MS_REC) {
		open_tree_flags |= AT_RECURSIVE;
		setattr_flags |= AT_RECURSIVE;
	}

	if (strcmp(fstype, "") && strcmp(fstype, "none")) {
		fs_fd = incus_fsopen(fstype, FSOPEN_CLOEXEC);
		if (fs_fd < 0)
			die("fsopen: %s", fstype);

		ret = incus_fsconfig(fs_fd, FSCONFIG_SET_STRING, "source", src, 0);
		if (ret < 0)
			die("fsconfig: source");

		ret = incus_fsconfig(fs_fd, FSCONFIG_CMD_CREATE, NULL, NULL, 0);
		if (ret < 0)
			die("fsconfig: create");

		mnt_fd = incus_fsmount(fs_fd, FSMOUNT_CLOEXEC, new_mntflags);
		if (mnt_fd < 0)
			die("fsmount");
	} else {
		// Clone from a namespace where the source is locked, so the container can't remount it rw.
		if (enter_locked_mntns(ns_fd) < 0)
			die("enter locked mount namespace");

		mnt_fd = incus_open_tree(-EBADF, src, open_tree_flags);
		if (mnt_fd < 0)
			die("open_tree");
	}

	fd_userns = preserve_ns(-ESRCH, ns_fd, "user");
	if (fd_userns < 0)
		die("preserve userns");

	if (strcmp(idmapType, "idmapped") == 0) {
		struct lxc_mount_attr attr = {
			.attr_set	= MOUNT_ATTR_IDMAP,
			.userns_fd	= fd_userns,

		};

		ret = incus_mount_setattr(mnt_fd, "", setattr_flags, &attr, sizeof(attr));
		if (ret)
			die("idmap mount");
	}

	attach_userns_fd(ns_fd);

	if (!change_namespaces(pidfd, ns_fd, CLONE_NEWNS))
		die("Failed setns to container mount namespace");

	ret = fstat(mnt_fd, &st_src);
	if (ret)
		die("Failed to stat mount source");

	dest_fd = open_mount_target(dest, S_ISDIR(st_src.st_mode));
	if (dest_fd < 0)
		die("Failed to create destination mount point");

	ret = incus_move_mount(mnt_fd, "", dest_fd, "",
			     MOVE_MOUNT_F_EMPTY_PATH | MOVE_MOUNT_T_EMPTY_PATH);
	if (ret)
		die("Failed to move detached mount to target from %d to %s", mnt_fd, dest);

	_exit(EXIT_SUCCESS);
}

static void do_incus_forkumount(int pidfd, int ns_fd)
{
	__do_close int parent_fd = -EBADF;
	int ret;
	char *name = NULL, *path = NULL;

	attach_userns_fd(ns_fd);

	if (!change_namespaces(pidfd, ns_fd, CLONE_NEWNS)) {
		fprintf(stderr, "Failed to setns to container mount namespace: %s\n", strerror(errno));
		_exit(1);
	}

	path = advance_arg(true);

	parent_fd = open_parent_nofollow(path, false, &name);
	if (parent_fd < 0) {
		// - ENOENT: The user must have unmounted and removed the path.
		// - ENOTDIR: The user must have replaced part of the path.
		if (errno == ENOENT || errno == ENOTDIR)
			_exit(0);

		fprintf(stderr, "Error opening the parent directory of the mount: %s\n", strerror(errno));
		_exit(1);
	}

	ret = fchdir(parent_fd);
	if (ret < 0) {
		fprintf(stderr, "Error entering the parent directory of the mount: %s\n", strerror(errno));
		_exit(1);
	}

	ret = umount2(name, MNT_DETACH | UMOUNT_NOFOLLOW);
	if (ret < 0) {
		// - ENOENT: The user must have unmounted and removed the path.
		// - EINVAL: The user must have unmounted. Other explanations
		//           for EINVAL do not apply.
		if (errno == ENOENT || errno == EINVAL)
			_exit(0);

		fprintf(stderr, "Error unmounting %s: %s\n", name, strerror(errno));
		_exit(1);
	}

	_exit(0);
}

void forkmount(void)
{
	char *command = NULL, *cur = NULL;
	int ns_fd = -EBADF, pidfd = -EBADF;
	pid_t pid = 0;

	// Get the subcommand
	command = advance_arg(false);
	if (command == NULL || (strcmp(command, "--help") == 0 || strcmp(command, "--version") == 0 || strcmp(command, "-h") == 0))
		return;

	// Check that we're root
	if (geteuid() != 0) {
		fprintf(stderr, "Error: forkmount requires root privileges\n");
		_exit(1);
	}

	// skip "--"
	advance_arg(true);

	// Call the subcommands
	if (strcmp(command, "go-mount") == 0) {
		// Get the pid
		cur = advance_arg(false);
		if (cur == NULL || (strcmp(cur, "--help") == 0 || strcmp(cur, "--version") == 0 || strcmp(cur, "-h") == 0))
			return;

		pid = atoi(cur);
		if (pid <= 0)
			_exit(EXIT_FAILURE);

		pidfd = atoi(advance_arg(true));
		ns_fd = pidfd_nsfd(pidfd, pid);
		if (ns_fd < 0)
			_exit(EXIT_FAILURE);

		do_incus_forkmount(pidfd, ns_fd);
	} else if (strcmp(command, "move-mount") == 0) {
		// Get the pid
		cur = advance_arg(false);
		if (cur == NULL || (strcmp(cur, "--help") == 0 || strcmp(cur, "--version") == 0 || strcmp(cur, "-h") == 0))
			return;

		pid = atoi(cur);
		if (pid <= 0)
			_exit(EXIT_FAILURE);

		pidfd = atoi(advance_arg(true));
		ns_fd = pidfd_nsfd(pidfd, pid);
		if (ns_fd < 0)
			_exit(EXIT_FAILURE);

		do_move_forkmount(pidfd, ns_fd);
	} else if (strcmp(command, "go-umount") == 0) {
		// Get the pid
		cur = advance_arg(false);
		if (cur == NULL || (strcmp(cur, "--help") == 0 || strcmp(cur, "--version") == 0 || strcmp(cur, "-h") == 0))
			return;

		pid = atoi(cur);
		if (pid <= 0)
			_exit(EXIT_FAILURE);

		pidfd = atoi(advance_arg(true));
		ns_fd = pidfd_nsfd(pidfd, pid);
		if (ns_fd < 0)
			_exit(EXIT_FAILURE);

		do_incus_forkumount(pidfd, ns_fd);
	}
}
*/
import "C"

import (
	"errors"

	"github.com/spf13/cobra"

	// Used by cgo.
	_ "github.com/lxc/incus/v7/shared/cgo"
)

type cmdForkmount struct {
	global *cmdGlobal
}

func (c *cmdForkmount) command() *cobra.Command {
	// Main subcommand
	cmd := &cobra.Command{}
	cmd.Use = "forkmount"
	cmd.Short = "Perform mount operations"
	cmd.Long = `Description:
  Perform mount operations

  This set of internal commands are used for all container mount
  operations.
`
	cmd.Hidden = true

	// mount
	cmdGoMount := &cobra.Command{}
	cmdGoMount.Use = "go-mount <PID> <PidFd> <source> <destination> <idmapType> <flags> <exclusive>"
	cmdGoMount.Args = cobra.ExactArgs(7)
	cmdGoMount.RunE = c.run
	cmd.AddCommand(cmdGoMount)

	// umount
	cmdGoUmount := &cobra.Command{}
	cmdGoUmount.Use = "go-umount <PID> <PidFd> <path>"
	cmdGoUmount.Args = cobra.ExactArgs(3)
	cmdGoUmount.RunE = c.run
	cmd.AddCommand(cmdGoUmount)

	// Workaround for subcommand usage errors. See: https://github.com/spf13/cobra/issues/706
	cmd.Args = cobra.NoArgs
	cmd.Run = func(cmd *cobra.Command, args []string) { _ = cmd.Usage() }
	return cmd
}

func (c *cmdForkmount) run(_ *cobra.Command, _ []string) error {
	return errors.New("This command should have been intercepted in cgo")
}
