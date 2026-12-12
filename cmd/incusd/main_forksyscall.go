package main

/*
#ifndef _GNU_SOURCE
#define _GNU_SOURCE 1
#endif
#include <fcntl.h>
#include <grp.h>
#include <libgen.h>
#include <sched.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/capability.h>
#include <sys/fsuid.h>
#include <sys/prctl.h>
#include <sys/resource.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <sys/vfs.h>
#include <sys/wait.h>
#include <sys/xattr.h>
#include <unistd.h>

#include "../../shared/cgo/macro.h"
#include "../../shared/cgo/memory_utils.h"
#include "../../shared/cgo/mount_utils.h"
#include "../../shared/cgo/process_utils.h"
#include "../../shared/cgo/syscall_numbers.h"
#include "../../shared/cgo/syscall_wrappers.h"

extern char* advance_arg(bool required);
extern void attach_userns_fd(int ns_fd);
extern int in_same_namespace(pid_t pid1, int ns_fd_pid2, const char *ns);
extern int pidfd_nsfd(int pidfd, pid_t pid);
extern int preserve_ns(pid_t pid, int ns_fd, const char *ns);
extern bool change_namespaces(int pidfd, int nsfd, unsigned int flags);
extern int mount_detach_idmap(const char *path, int fd_userns);

static bool chdirchroot_in_mntns(int cwd_fd, int root_fd)
{
	ssize_t len;
	char buf[PATH_MAX];

	if (fchdir(cwd_fd))
		return false;

	len = readlinkat(root_fd, "", buf, sizeof(buf));
	if (len < 0 || len >= sizeof(buf))
		return false;
	buf[len] = '\0';

	if (chroot(buf))
		return false;

	return true;
}

static bool acquire_basic_creds(pid_t pid, int pidfd, int ns_fd,
				int *rootfd, int *cwdfd)
{
	__do_close int cwd_fd = -EBADF, root_fd = -EBADF;
	char buf[256];

	snprintf(buf, sizeof(buf), "/proc/%d/root", pid);
	root_fd = open(buf, O_PATH | O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
	if (root_fd < 0)
		return false;

	snprintf(buf, sizeof(buf), "/proc/%d/cwd", pid);
	cwd_fd = open(buf, O_PATH | O_RDONLY | O_CLOEXEC);
	if (cwd_fd < 0)
		return false;

	if (!change_namespaces(pidfd, ns_fd, CLONE_NEWNS))
		return false;

	if (!chdirchroot_in_mntns(cwd_fd, root_fd))
		return false;

	if (rootfd)
		*rootfd = move_fd(root_fd);

	if (cwdfd)
		*cwdfd = move_fd(cwd_fd);
	return true;
}

static bool reacquire_basic_creds(int pidfd, int ns_fd,
				  int root_fd, int cwd_fd)
{
	if (!change_namespaces(pidfd, ns_fd, CLONE_NEWNS))
		return false;

	if (!chdirchroot_in_mntns(cwd_fd, root_fd))
		return false;

	return true;
}

static bool acquire_final_creds(pid_t pid, uid_t uid, gid_t gid, uid_t fsuid, gid_t fsgid)
{
	int ret;
	cap_t caps;

	caps = cap_get_pid(pid);
	if (!caps) {
		fprintf(stderr, "%d", ENOANO);
		return false;
	}

	ret = prctl(PR_SET_KEEPCAPS, 1);
	if (ret) {
		fprintf(stderr, "%d", ENOANO);
		return false;
	}

	ret = setegid(gid);
	if (ret) {
		fprintf(stderr, "%d", ENOANO);
		return false;
	}

	setfsgid(fsgid);
	if (setfsgid(-1) != fsgid) {
		fprintf(stderr, "%d", ENOANO);
		return false;
	}


	ret = seteuid(uid);
	if (ret) {
		fprintf(stderr, "%d", ENOANO);
		return false;
	}

	setfsuid(fsuid);
	if (setfsuid(-1) != fsuid) {
		fprintf(stderr, "%d", ENOANO);
		return false;
	}

	ret = cap_set_proc(caps);
	if (ret) {
		fprintf(stderr, "%d", ENOANO);
		return false;
	}

	return true;
}

// Returns the caller's user namespace or -EINVAL if it is our own.
// This needs our own /proc so has to come before acquire_basic_creds().
static int caller_userns(int ns_fd)
{
	int userns_fd;

	userns_fd = in_same_namespace(getpid(), ns_fd, "user");
	if (userns_fd < 0 && userns_fd != -EINVAL) {
		fprintf(stderr, "%d", ENOANO);
		_exit(EXIT_FAILURE);
	}

	return userns_fd;
}

// Take on the caller's IDs and its capabilities within its own user namespace.
// There is no way back from this, so it's only for use in a child process.
static bool acquire_caller_creds(cap_t caps, int userns_fd, uid_t uid, gid_t gid, uid_t fsuid, gid_t fsgid)
{
	cap_t caps_self;

	caps_self = cap_get_proc();
	if (!caps || !caps_self)
		return false;

	// Our own supplementary groups mustn't grant the caller anything.
	if (setgroups(0, NULL) || setegid(gid) || seteuid(uid))
		return false;

	// Re-raise what seteuid() dropped so we can attach to the user namespace.
	if (cap_set_proc(caps_self))
		return false;

	setfsgid(fsgid);
	setfsuid(fsuid);
	if (setfsgid(-1) != fsgid || setfsuid(-1) != fsuid)
		return false;

	if (userns_fd >= 0 && setns(userns_fd, CLONE_NEWUSER))
		return false;

	if (cap_set_proc(caps))
		return false;

	return true;
}

// The caller's capabilities only cover what its user namespace owns, whereas
// acquire_final_creds() raises them in ours where they cover everything.
// So first have the kernel check, as the caller, that it has @mode access to @fd.
static bool caller_may_access(pid_t pid, int userns_fd, int fd, int mode,
			      uid_t uid, gid_t gid, uid_t fsuid, gid_t fsgid)
{
	pid_t pid_check;

	pid_check = fork();
	if (pid_check < 0) {
		fprintf(stderr, "%d", ENOANO);
		return false;
	}

	if (pid_check == 0) {
		if (!acquire_caller_creds(cap_get_pid(pid), userns_fd, uid, gid, fsuid, fsgid)) {
			fprintf(stderr, "%d", ENOANO);
			_exit(EXIT_FAILURE);
		}

		if (incus_faccessat2(fd, "", mode, AT_EACCESS | AT_EMPTY_PATH)) {
			fprintf(stderr, "%d", errno);
			_exit(EXIT_FAILURE);
		}

		_exit(EXIT_SUCCESS);
	}

	return wait_for_pid(pid_check) == 0;
}

// Same for mount(), the caller must be privileged over its mount namespace.
static bool caller_may_mount(pid_t pid, int ns_fd, int userns_fd,
			     uid_t uid, gid_t gid, uid_t fsuid, gid_t fsgid)
{
	pid_t pid_check;

	pid_check = fork();
	if (pid_check < 0)
		return false;

	if (pid_check == 0) {
		__do_close int mntns_fd = -EBADF;
		cap_value_t cap = CAP_SYS_CHROOT;
		cap_t caps;

		// The caller's own credentials may not be enough to open this.
		mntns_fd = preserve_ns(-ESRCH, ns_fd, "mnt");
		if (mntns_fd < 0)
			_exit(EXIT_FAILURE);

		// Attaching to a mount namespace has the same requirement as mount(),
		// plus CAP_SYS_CHROOT which the caller doesn't need for mount().
		caps = cap_get_pid(pid);
		if (!caps ||
		    cap_set_flag(caps, CAP_PERMITTED, 1, &cap, CAP_SET) ||
		    cap_set_flag(caps, CAP_EFFECTIVE, 1, &cap, CAP_SET))
			_exit(EXIT_FAILURE);

		if (!acquire_caller_creds(caps, userns_fd, uid, gid, fsuid, fsgid))
			_exit(EXIT_FAILURE);

		if (setns(mntns_fd, CLONE_NEWNS))
			_exit(EXIT_FAILURE);

		_exit(EXIT_SUCCESS);
	}

	return wait_for_pid(pid_check) == 0;
}

// Expects command line to be in the form:
// <PID> <root-uid> <root-gid> <path> <mode> <dev>
static void mknod_emulate(void)
{
	__do_close int target_dir_fd = -EBADF, pidfd = -EBADF, ns_fd = -EBADF, userns_fd = -EBADF;
	char *target = NULL, *target_dir = NULL, *target_base = NULL;
	int ret;
	char path[PATH_MAX];
	char base_path[PATH_MAX];
	mode_t mode;
	dev_t dev;
	pid_t pid;
	uid_t fsuid, uid;
	gid_t fsgid, gid;
	struct statfs sfs;

	pid = atoi(advance_arg(true));
	pidfd = atoi(advance_arg(true));
	ns_fd = pidfd_nsfd(pidfd, pid);
	if (ns_fd < 0)
		_exit(EXIT_FAILURE);
	target = advance_arg(true);
	mode = atoi(advance_arg(true));
	dev = atoi(advance_arg(true));
	uid = atoi(advance_arg(true));
	gid = atoi(advance_arg(true));
	fsuid = atoi(advance_arg(true));
	fsgid = atoi(advance_arg(true));

	userns_fd = caller_userns(ns_fd);

	if (!acquire_basic_creds(pid, pidfd, ns_fd, NULL, NULL)) {
		fprintf(stderr, "%d", ENOANO);
		_exit(EXIT_FAILURE);
	}

	ret = snprintf(path, sizeof(path), "%s", target);
	if (ret < 0 || (size_t)ret >= sizeof(path)) {
		fprintf(stderr, "%d", ENAMETOOLONG);
		_exit(EXIT_FAILURE);
	}

	target_dir = dirname(path);
	target_dir_fd = open(target_dir, O_PATH | O_RDONLY | O_CLOEXEC | O_DIRECTORY);
	if (target_dir_fd < 0) {
		fprintf(stderr, "%d", ENOANO);
		_exit(EXIT_FAILURE);
	}

	// The caller itself must be allowed to create entries in the directory.
	if (!caller_may_access(pid, userns_fd, target_dir_fd, W_OK | X_OK, uid, gid, fsuid, fsgid))
		_exit(EXIT_FAILURE);

	if (!acquire_final_creds(pid, uid, gid, fsuid, fsgid)) {
		fprintf(stderr, "%d", ENOANO);
		_exit(EXIT_FAILURE);
	}

	ret = fstatfs(target_dir_fd, &sfs);
	if (ret) {
		fprintf(stderr, "%d", ENOANO);
		_exit(EXIT_FAILURE);
	}

	if (sfs.f_flags & MS_NODEV) {
		fprintf(stderr, "%d", EPERM);
		_exit(EXIT_FAILURE);
	}

	// The target path may be relative to the process' cwd, so create the
	// node by name relative to the already opened parent directory.
	ret = snprintf(base_path, sizeof(base_path), "%s", target);
	if (ret < 0 || (size_t)ret >= sizeof(base_path)) {
		fprintf(stderr, "%d", ENAMETOOLONG);
		_exit(EXIT_FAILURE);
	}

	target_base = basename(base_path);
	ret = mknodat(target_dir_fd, target_base, mode, dev);
	if (ret) {
		if (errno == EPERM)
			fprintf(stderr, "%d", ENOMEDIUM);
		else
			fprintf(stderr, "%d", errno);

		_exit(EXIT_FAILURE);
	}
}

const static int ns_flags[] = { CLONE_NEWUSER, CLONE_NEWPID, CLONE_NEWUTS, CLONE_NEWIPC, CLONE_NEWNET, CLONE_NEWCGROUP };

static bool change_creds(int pidfd, int ns_fd, cap_t caps, uid_t nsuid, gid_t nsgid, uid_t nsfsuid, gid_t nsfsgid)
{
	if (prctl(PR_SET_KEEPCAPS, 1))
		return false;

	for (int i = 0; ARRAY_SIZE(ns_flags); i++) {
		if (!change_namespaces(pidfd, ns_fd, ns_flags[i]))
			return false;
	}

	if (setegid(nsgid))
		return false;

	setfsgid(nsfsgid);

	if (seteuid(nsuid))
		return false;

	setfsuid(nsfsuid);

	if (cap_set_proc(caps))
		return false;

	return true;
}

static void setxattr_emulate(void)
{
	__do_close int ns_fd = -EBADF, pidfd = -EBADF, target_fd = -EBADF, userns_fd = -EBADF;
	int flags = 0;
	char *name, *target;
	uid_t nsfsuid, nsuid, fsuid, uid;
	gid_t nsfsgid, nsgid, fsgid, gid;
	pid_t pid = 0;
	cap_t caps;
	cap_flag_value_t flag;
	int whiteout;
	void *data;
	size_t size;

	pid = atoi(advance_arg(true));
	pidfd = atoi(advance_arg(true));
	ns_fd = pidfd_nsfd(pidfd, pid);
	if (ns_fd < 0)
		_exit(EXIT_FAILURE);
	uid = atoi(advance_arg(true));
	gid = atoi(advance_arg(true));
	fsuid = atoi(advance_arg(true));
	fsgid = atoi(advance_arg(true));
	nsuid = atoi(advance_arg(true));
	nsgid = atoi(advance_arg(true));
	nsfsuid = atoi(advance_arg(true));
	nsfsgid = atoi(advance_arg(true));
	name = advance_arg(true);
	target = advance_arg(true);
	flags = atoi(advance_arg(true));
	whiteout = atoi(advance_arg(true));
	size = atoi(advance_arg(true));
	data = advance_arg(true);

	userns_fd = caller_userns(ns_fd);

	if (!acquire_basic_creds(pid, pidfd, ns_fd, NULL, NULL)) {
		fprintf(stderr, "%d", ENOANO);
		_exit(EXIT_FAILURE);
	}

	// Never block on a FIFO or terminal.
	target_fd = open(target, O_RDONLY | O_CLOEXEC | O_NONBLOCK | O_NOCTTY);
	if (target_fd < 0) {
		fprintf(stderr, "%d", errno);
		_exit(EXIT_FAILURE);
	}

	caps = cap_get_pid(pid);
	if (!caps) {
		fprintf(stderr, "%d", ENOANO);
		_exit(EXIT_FAILURE);
	}

	if (whiteout == 1) {
		if (cap_get_flag(caps,  CAP_SYS_ADMIN, CAP_EFFECTIVE, &flag) != 0) {
			fprintf(stderr, "%d", EPERM);
			_exit(EXIT_FAILURE);
		}

		if (flag == CAP_CLEAR) {
			fprintf(stderr, "%d", EPERM);
			_exit(EXIT_FAILURE);
		}

		// The xattr gets set as real root, so the caller must have write access.
		if (!caller_may_access(pid, userns_fd, target_fd, W_OK, uid, gid, fsuid, fsgid))
			_exit(EXIT_FAILURE);
	}

	if (whiteout == 1) {
		if (fsetxattr(target_fd, "trusted.overlay.opaque", "y", 1, flags)) {
			fprintf(stderr, "%d", errno);
			_exit(EXIT_FAILURE);
		}
	} else {
		if (!change_creds(pidfd, ns_fd, caps, nsuid, nsgid, nsfsuid, nsfsgid)) {
			fprintf(stderr, "%d", EFAULT);
			_exit(EXIT_FAILURE);
		}

		if (fsetxattr(target_fd, name, data, size, flags)) {
			fprintf(stderr, "%d", errno);
			_exit(EXIT_FAILURE);
		}
	}
}

static bool incus_cap_is_set(cap_t caps, cap_value_t cap, cap_flag_t flag)
{
	int ret;
	cap_flag_value_t flagval;

	ret = cap_get_flag(caps, cap, flag, &flagval);
	if (ret < 0)
		return false;

	return flagval == CAP_SET;
}

// Reads a small /proc file.
static bool read_proc_file(const char *path, char *buf, size_t len)
{
	__do_close int fd = -EBADF;
	ssize_t n;

	fd = open(path, O_RDONLY | O_CLOEXEC);
	if (fd < 0)
		return false;

	n = read(fd, buf, len - 1);
	if (n < 0)
		return false;

	buf[n] = '\0';

	return true;
}

static bool write_proc_file(const char *path, const char *value)
{
	__do_close int fd = -EBADF;
	ssize_t len = strlen(value);

	fd = open(path, O_WRONLY | O_CLOEXEC);
	if (fd < 0)
		return false;

	return write(fd, value, len) == len;
}

// Move into the cgroups of the caller.
static bool join_caller_cgroups(pid_t pid)
{
	char path[PATH_MAX], line[PATH_MAX];
	bool ok = true;
	FILE *f;

	snprintf(path, sizeof(path), "/proc/%d/cgroup", pid);
	f = fopen(path, "re");
	if (!f)
		return false;

	while (ok && fgets(line, sizeof(line), f)) {
		char *controllers, *cgroup, *eol;
		bool unified;
		int ret;

		// Lines are in the form <ID>:<controllers>:<path>.
		eol = strchr(line, '\n');
		controllers = strchr(line, ':');
		cgroup = controllers ? strchr(controllers + 1, ':') : NULL;
		if (!eol || !cgroup) {
			ok = false;
			break;
		}

		*eol = '\0';
		*cgroup++ = '\0';
		controllers++;
		unified = (*controllers == '\0');
		if (strncmp(controllers, "name=", 5) == 0)
			controllers += 5;

		if (unified)
			ret = snprintf(path, sizeof(path), "/sys/fs/cgroup%s/cgroup.procs", cgroup);
		else
			ret = snprintf(path, sizeof(path), "/sys/fs/cgroup/%s%s/cgroup.procs", controllers, cgroup);

		if (ret < 0 || ret >= sizeof(path)) {
			ok = false;
			break;
		}

		if (write_proc_file(path, "0"))
			continue;

		if (errno != ENOENT) {
			ok = false;
			break;
		}

		// Hybrid layout or a hierarchy that isn't mounted.
		if (unified) {
			ret = snprintf(path, sizeof(path), "/sys/fs/cgroup/unified%s/cgroup.procs", cgroup);
			if (ret < 0 || ret >= sizeof(path) || !write_proc_file(path, "0"))
				ok = false;
		}
	}

	fclose(f);

	return ok;
}

// Take on the resource limits, OOM score and capability bounding set of the caller.
static bool copy_caller_limits(pid_t pid)
{
	char path[64], buf[4096], ours[64];
	unsigned long long bounding;
	bool found = false;
	FILE *f;

	// Lowering the score takes privileges we may not have when nested.
	snprintf(path, sizeof(path), "/proc/%d/oom_score_adj", pid);
	if (!read_proc_file(path, buf, sizeof(buf)) || !read_proc_file("/proc/self/oom_score_adj", ours, sizeof(ours)))
		return false;

	if (!write_proc_file("/proc/self/oom_score_adj", buf) && atoi(buf) >= atoi(ours))
		return false;

	for (int i = 0; i < RLIM_NLIMITS; i++) {
		struct rlimit limit, own;

		if (prlimit(pid, i, NULL, &limit))
			return false;

		if (prlimit(0, i, &limit, NULL) == 0)
			continue;

		// Same for going above our own hard limit.
		if (errno != EPERM || prlimit(0, i, NULL, &own))
			return false;

		if (limit.rlim_max > own.rlim_max)
			limit.rlim_max = own.rlim_max;

		if (limit.rlim_cur > limit.rlim_max)
			limit.rlim_cur = limit.rlim_max;

		if (prlimit(0, i, &limit, NULL))
			return false;
	}

	snprintf(path, sizeof(path), "/proc/%d/status", pid);
	f = fopen(path, "re");
	if (!f)
		return false;

	while (!found && fgets(buf, sizeof(buf), f))
		found = sscanf(buf, "CapBnd: %llx", &bounding) == 1;

	fclose(f);
	if (!found)
		return false;

	for (int cap = 0; cap < 64; cap++) {
		if (bounding & (1ULL << cap))
			continue;

		if (prctl(PR_CAPBSET_READ, cap) == 1 && prctl(PR_CAPBSET_DROP, cap))
			return false;
	}

	return true;
}

// Have our next exec run under the LSM label of the caller.
static bool lsm_exec_as_caller(pid_t pid)
{
	char path[64], ours[PATH_MAX], theirs[PATH_MAX], value[PATH_MAX + 8];
	const char *exec_path = "/proc/self/attr/apparmor/exec";
	bool apparmor = true;
	char *mode;

	if (!read_proc_file("/proc/self/attr/apparmor/current", ours, sizeof(ours))) {
		if (access("/sys/fs/selinux/enforce", F_OK))
			return true;

		apparmor = false;
		exec_path = "/proc/self/attr/exec";
		if (!read_proc_file("/proc/self/attr/current", ours, sizeof(ours)))
			return false;
	}

	snprintf(path, sizeof(path), apparmor ? "/proc/%d/attr/apparmor/current" : "/proc/%d/attr/current", pid);
	if (!read_proc_file(path, theirs, sizeof(theirs)))
		return false;

	ours[strcspn(ours, "\n")] = '\0';
	theirs[strcspn(theirs, "\n")] = '\0';
	if (apparmor) {
		// Drop the trailing mode.
		mode = strrchr(ours, ' ');
		if (mode && mode[1] == '(')
			*mode = '\0';

		mode = strrchr(theirs, ' ');
		if (mode && mode[1] == '(')
			*mode = '\0';
	}

	if (strcmp(ours, theirs) == 0)
		return true;

	snprintf(value, sizeof(value), "%s%s", apparmor ? "exec " : "", theirs);

	return write_proc_file(exec_path, value);
}

static void mount_emulate(void)
{
	__do_close int fd_mntns = -EBADF, fd_userns = -EBADF, pidfd = -EBADF,
		       ns_fd = -EBADF, root_fd = -EBADF, cwd_fd = -EBADF,
		       fd_userns_caller = -EBADF;
	char *source = NULL, *shift = NULL, *target = NULL, *fstype = NULL;
	bool use_fuse;
	uid_t nsuid = -1, uid = -1, nsfsuid = -1, fsuid = -1;
	gid_t nsgid = -1, gid = -1, nsfsgid = -1, fsgid = -1;
	int ret;
	pid_t pid = -1;
	unsigned long flags = 0;
	const void *data;
	cap_t caps;

	pid = atoi(advance_arg(true));
	pidfd = atoi(advance_arg(true));
	ns_fd = pidfd_nsfd(pidfd, pid);
	if (ns_fd < 0)
		_exit(EXIT_FAILURE);
	use_fuse = (atoi(advance_arg(true)) == 1);
	if (!use_fuse) {
		source = advance_arg(true);
		target = advance_arg(true);
		fstype = advance_arg(true);
		flags = atoi(advance_arg(true));
		shift = advance_arg(true);
	}

	uid = atoi(advance_arg(true));
	gid = atoi(advance_arg(true));
	fsuid = atoi(advance_arg(true));
	fsgid = atoi(advance_arg(true));
	if (!use_fuse) {
		nsuid = atoi(advance_arg(true));
		nsgid = atoi(advance_arg(true));
		nsfsuid = atoi(advance_arg(true));
		nsfsgid = atoi(advance_arg(true));
		data = advance_arg(false);
	}

	fd_userns = preserve_ns(-ESRCH, ns_fd, "user");
	if (fd_userns < 0)
		_exit(EXIT_FAILURE);

	fd_mntns = preserve_ns(getpid(), ns_fd, "mnt");
	if (fd_mntns < 0)
		_exit(EXIT_FAILURE);

	if (use_fuse) {
		// The kernel never gets to check this mount, so check the caller here.
		caps = cap_get_pid(pid);
		if (!caps)
			_exit(EXIT_FAILURE);

		if (!incus_cap_is_set(caps, CAP_SYS_ADMIN, CAP_EFFECTIVE))
			_exit(EXIT_FAILURE);

		// The helper comes from the instance, so confine it like the caller.
		if (!lsm_exec_as_caller(pid) || !join_caller_cgroups(pid) || !copy_caller_limits(pid))
			_exit(EXIT_FAILURE);

		// Attach to pid namespace so that if we spawn a fuse daemon
		// it'll belong to the correct pid namespace and dies with the
		// container. Must come first, a nested user namespace doesn't own it.
		if (!change_namespaces(pidfd, ns_fd, CLONE_NEWPID))
			_exit(EXIT_FAILURE);

		if (!change_namespaces(pidfd, ns_fd, CLONE_NEWNET | CLONE_NEWIPC | CLONE_NEWUTS | CLONE_NEWCGROUP))
			_exit(EXIT_FAILURE);

		attach_userns_fd(ns_fd);
	} else {
		// The mount is done from our own user namespace, so check the caller.
		fd_userns_caller = caller_userns(ns_fd);
		if (!caller_may_mount(pid, ns_fd, fd_userns_caller, uid, gid, fsuid, fsgid))
			_exit(EXIT_FAILURE);
	}

	if (!acquire_basic_creds(pid, pidfd, ns_fd, &root_fd, &cwd_fd))
		_exit(EXIT_FAILURE);

	if (!acquire_final_creds(pid, uid, gid, fsuid, fsgid))
		_exit(EXIT_FAILURE);

	if (use_fuse) {
		int status;
		pid_t pid_fuse;

		pid_fuse = fork();
		if (pid_fuse < 0)
			_exit(EXIT_FAILURE);

		if (pid_fuse == 0) {
			const char *fuse_source, *fuse_target, *fuse_opts;

			fuse_source = advance_arg(true);
			fuse_target = advance_arg(true);
			fuse_opts = advance_arg(true);

			// Don't leak the daemon's descriptors or environment into the container's mount.fuse.
			if (incus_close_range(STDERR_FILENO + 1, UINT_MAX, CLOSE_RANGE_UNSHARE) < 0)
				_exit(EXIT_FAILURE);

			clearenv();
			if (setenv("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", 1) < 0)
				_exit(EXIT_FAILURE);

			// Drop the real and saved IDs too, execve() restores capabilities for a real UID of 0.
			if (setresgid(gid, gid, gid) || setresuid(uid, uid, uid))
				_exit(EXIT_FAILURE);

			if (strcmp(fuse_opts, "") == 0)
				execlp("mount.fuse", "mount.fuse", fuse_source, fuse_target, (char *) NULL);
			else
				execlp("mount.fuse", "mount.fuse", fuse_source, fuse_target, "-o", fuse_opts, (char *) NULL);
			_exit(EXIT_FAILURE);
		}

		ret = waitpid(pid_fuse, &status, 0);
		if ((ret != pid_fuse) || !WIFEXITED(status) || WEXITSTATUS(status))
			_exit(EXIT_FAILURE);
	} else if (strcmp(shift, "idmapped") == 0) {
		int fd_tree;
		int fs_fd = -EBADF;

		struct lxc_mount_attr attr = {
		    .attr_set		= MOUNT_ATTR_IDMAP,
		};

		fs_fd = incus_fsopen(fstype, FSOPEN_CLOEXEC);
		if (fs_fd < 0)
			die("error: failed to create detached idmapped mount: fsopen");

		ret = incus_fsconfig(fs_fd, FSCONFIG_SET_STRING, "source", source, 0);
		if (ret < 0)
			die("error: failed to create detached idmapped mount: fsconfig");

		if (data && strcmp((const char *)data, "") != 0) {
			char *buf, *cur, *tok;

			buf = strdup((const char *)data);
			if (!buf)
				die("error: failed to allocate memory for mount data");

			for (cur = buf; (tok = strsep(&cur, ",")); ) {
				char *val;

				if (*tok == '\0')
					continue;

				val = strchr(tok, '=');
				if (val) {
					*val = '\0';
					val++;
				}

				if (val && *val != '\0') {
					ret = incus_fsconfig(fs_fd, FSCONFIG_SET_STRING, tok, val, 0);
				} else {
					ret = incus_fsconfig(fs_fd, FSCONFIG_SET_FLAG, tok, NULL, 0);
				}

				if (ret < 0)
					die("error: failed to create detached idmapped mount: fsconfig");
			}

			free(buf);
		}

		ret = incus_fsconfig(fs_fd, FSCONFIG_CMD_CREATE, NULL, NULL, 0);
		if (ret < 0)
			die("error: failed to create detached idmapped mount: fsconfig");

		fd_tree = incus_fsmount(fs_fd, FSMOUNT_CLOEXEC, flags);
		if (fd_tree < 0)
			die("error: failed to create detached idmapped mount: fsmount");

		attr.userns_fd = fd_userns;
		ret = incus_mount_setattr(fd_tree, "", AT_EMPTY_PATH, &attr, sizeof(attr));
		if (ret < 0)
			die("error: failed to create detached idmapped mount");

		ret = setns(fd_mntns, CLONE_NEWNS);
		if (ret)
			die("error: failed to attach to old mount namespace");

		attach_userns_fd(ns_fd);

		if (!change_namespaces(pidfd, ns_fd, CLONE_NEWUSER))
			die("error: failed to change to target user namespace");

		if (!reacquire_basic_creds(pidfd, ns_fd, root_fd, cwd_fd))
			die("error: failed to acquire basic creds");

		if (!acquire_final_creds(pid, nsuid, nsgid, nsfsuid, nsfsgid))
			die("error: failed to acquire final creds");

		ret = incus_move_mount(fd_tree, "", -EBADF, target, MOVE_MOUNT_F_EMPTY_PATH);
		if (ret)
			die("error: failed to attach detached mount");
	} else {
		if (mount(source, target, fstype, flags, data) < 0)
			_exit(EXIT_FAILURE);
	}
}

static void sched_setscheduler_emulate(void)
{
	__do_close int pidfd = -EBADF, ns_fd = -EBADF;
	pid_t pid_caller = -ESRCH, pid_target = -ESRCH;
	int policy = -1, sched_priority = -1;
	int switch_pidns = 0;
	struct sched_param param = {};
	cap_t caps;

	pid_caller = atoi(advance_arg(true));

	pidfd = atoi(advance_arg(true));
	ns_fd = pidfd_nsfd(pidfd, pid_caller);
	if (ns_fd < 0)
		_exit(EXIT_FAILURE);

	switch_pidns = atoi(advance_arg(true));

	pid_target = atoi(advance_arg(true));
	if (pid_target < 0)
		_exit(EXIT_FAILURE);

	policy = atoi(advance_arg(true));
	if (policy < 0)
		_exit(EXIT_FAILURE);

	sched_priority = atoi(advance_arg(true));
	if (sched_priority < 0)
		_exit(EXIT_FAILURE);

	param.sched_priority = sched_priority;

	caps = cap_get_pid(pid_caller);
	if (!caps)
		_exit(EXIT_FAILURE);

	if (!incus_cap_is_set(caps, CAP_SYS_NICE, CAP_EFFECTIVE))
		_exit(EXIT_FAILURE);

	if (switch_pidns) {
		pid_t pid_child;

		if (!change_namespaces(pidfd, ns_fd, CLONE_NEWPID))
			_exit(EXIT_FAILURE);

		// Only a child gets to run in the PID namespace we attached to.
		pid_child = fork();
		if (pid_child < 0)
			_exit(EXIT_FAILURE);

		if (pid_child == 0) {
			if (sched_setscheduler(pid_target, policy, &param))
				_exit(EXIT_FAILURE);

			_exit(EXIT_SUCCESS);
		}

		if (wait_for_pid(pid_child) != 0)
			_exit(EXIT_FAILURE);

		return;
	}

	if (sched_setscheduler(pid_target, policy, &param))
		_exit(EXIT_FAILURE);
}

void forksyscall(void)
{
	char *syscall = NULL;

	// Check that we're root
	if (geteuid() != 0)
		_exit(EXIT_FAILURE);

	// Get the subcommand
	syscall = advance_arg(false);
	if (syscall == NULL ||
	    (strcmp(syscall, "--help") == 0 ||
	     strcmp(syscall, "--version") == 0 || strcmp(syscall, "-h") == 0))
		_exit(EXIT_SUCCESS);

	if (strcmp(syscall, "mknod") == 0)
		mknod_emulate();
	else if (strcmp(syscall, "sched_setscheduler") == 0)
		sched_setscheduler_emulate();
	else if (strcmp(syscall, "setxattr") == 0)
		setxattr_emulate();
	else if (strcmp(syscall, "mount") == 0)
		mount_emulate();
	else
		_exit(EXIT_FAILURE);

	_exit(EXIT_SUCCESS);
}
*/
import "C"

import (
	"errors"

	"github.com/spf13/cobra"

	// Used by cgo.
	_ "github.com/lxc/incus/v7/shared/cgo"
)

type cmdForksyscall struct {
	global *cmdGlobal
}

func (c *cmdForksyscall) command() *cobra.Command {
	// Main subcommand
	cmd := &cobra.Command{}
	cmd.Use = "forksyscall <syscall> <PID> <PidFd> [...]"
	cmd.Short = "Perform syscall operations"
	cmd.Long = `Description:
  Perform syscall operations

  This set of internal commands is used for all seccomp-based container syscall
  operations.
`
	cmd.RunE = c.run
	cmd.Hidden = true

	return cmd
}

func (c *cmdForksyscall) run(_ *cobra.Command, _ []string) error {
	return errors.New("This command should have been intercepted in cgo")
}
