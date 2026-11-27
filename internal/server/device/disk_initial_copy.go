package device

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	internalInstance "github.com/lxc/incus/v7/internal/instance"
	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/locking"
	"github.com/lxc/incus/v7/internal/server/project"
	storageDrivers "github.com/lxc/incus/v7/internal/server/storage/drivers"
	"github.com/lxc/incus/v7/shared/idmap"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/util"
)

// idMapper translates on-disk ownership from the instance rootfs into on-disk ownership for the volume.
type idMapper func(uid int64, gid int64) (int64, int64, error)

// initialCopyDirBatch is how many directory entries get read at a time.
const initialCopyDirBatch = 100

// initialCopy populates an empty custom volume with the instance's existing content at the device path, once.
func (d *disk) initialCopy(volMountPath string) error {
	c, ok := d.inst.(instance.Container)
	if !ok {
		return errors.New(`The "initial.copy" property is only supported on containers`)
	}

	volName, volPath := internalInstance.SplitVolumeSource(d.config["source"])

	storageProjectName, err := project.StorageVolumeProject(d.state.DB.Cluster, d.inst.Project().Name, db.StoragePoolVolumeTypeCustom)
	if err != nil {
		return err
	}

	// Serialize with other instances attaching the same volume.
	unlock, err := locking.Lock(context.TODO(), storageDrivers.OperationLockName("InitialCopy", d.pool.Name(), storageDrivers.VolumeTypeCustom, storageDrivers.ContentTypeFS, project.StorageVolume(storageProjectName, volName)))
	if err != nil {
		return err
	}

	defer unlock()

	var dbVolume *db.StorageVolume
	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		dbVolume, err = tx.GetStoragePoolVolume(ctx, d.pool.ID(), storageProjectName, db.StoragePoolVolumeTypeCustom, volName, true)
		return err
	})
	if err != nil {
		return err
	}

	if util.IsTrue(dbVolume.Config["volatile.initial.copied"]) {
		return nil
	}

	// Device updates restart the device, so only reject a running instance when there's something to copy.
	if c.IsRunning() {
		return errors.New(`The "initial.copy" property can't be applied to a running instance`)
	}

	// Open the target, confined to the volume.
	volRoot, err := os.OpenRoot(volMountPath)
	if err != nil {
		return fmt.Errorf("Failed opening volume path %q: %w", volMountPath, err)
	}

	defer logger.WarnOnError(volRoot.Close, "Failed to close volume path")

	dstRoot := volRoot
	if volPath != "" {
		dstRoot, err = volRoot.OpenRoot(volPath)
		if err != nil {
			return fmt.Errorf("Failed opening volume sub-path %q: %w", volPath, err)
		}

		defer logger.WarnOnError(dstRoot.Close, "Failed to close volume sub-path")
	}

	// Only ever copy into an empty target.
	empty, err := initialCopyTargetEmpty(dstRoot)
	if err != nil {
		return fmt.Errorf("Failed listing volume content: %w", err)
	}

	if empty {
		mapID, err := d.initialCopyIDMapper(c, dbVolume.Config)
		if err != nil {
			return err
		}

		// The content comes from the instance, so hold it to the size of the volume.
		err = withQuotaEnforced(func() error {
			return d.copyRootfsPath(c, dstRoot, mapID)
		})
		if err != nil {
			return err
		}
	} else {
		d.logger.Debug("Skipping initial copy into non-empty volume", logger.Ctx{"volume": volName})
	}

	// Record the copy so it never happens again for this volume.
	err = d.storagePoolVolumeConfigSet(storageProjectName, volName, db.StoragePoolVolumeTypeCustom, map[string]string{"volatile.initial.copied": "true"})
	if err != nil {
		return fmt.Errorf("Failed recording initial copy on volume %q: %w", volName, err)
	}

	return nil
}

// initialCopyTargetEmpty returns whether the target holds nothing but lost+found.
func initialCopyTargetEmpty(dstRoot *os.Root) (bool, error) {
	dstDir, err := dstRoot.Open(".")
	if err != nil {
		return false, err
	}

	defer logger.WarnOnError(dstDir.Close, "Failed to close volume directory")

	// Two entries are enough as only one of them can be lost+found.
	names, err := dstDir.Readdirnames(2)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}

	for _, name := range names {
		if name != "lost+found" {
			return false, nil
		}
	}

	return true, nil
}

// withQuotaEnforced runs f without CAP_SYS_RESOURCE as its holder isn't subject to filesystem quotas.
func withQuotaEnforced(f func() error) error {
	errCh := make(chan error, 1)

	go func() {
		// Capabilities are per thread, so stay on this one.
		runtime.LockOSThread()

		hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
		caps := [2]unix.CapUserData{}

		err := unix.Capget(&hdr, &caps[0])
		if err != nil {
			errCh <- fmt.Errorf("Failed getting capabilities: %w", err)
			return
		}

		dropped := caps
		dropped[unix.CAP_SYS_RESOURCE/32].Effective &^= 1 << (unix.CAP_SYS_RESOURCE % 32)

		err = unix.Capset(&hdr, &dropped[0])
		if err != nil {
			errCh <- fmt.Errorf("Failed dropping CAP_SYS_RESOURCE: %w", err)
			return
		}

		err = f()

		// A thread that's still locked gets terminated with its goroutine, so only release it once restored.
		errRestore := unix.Capset(&hdr, &caps[0])
		if errRestore == nil {
			runtime.UnlockOSThread()
		}

		errCh <- err
	}()

	return <-errCh
}

// initialCopyIDMapper returns the ownership translation from the rootfs on-disk IDs to the volume on-disk IDs.
func (d *disk) initialCopyIDMapper(c instance.Container, volConfig map[string]string) (idMapper, error) {
	// On-disk idmap of the rootfs (empty when unshifted or using idmapped mounts).
	srcIdmap, err := c.DiskIdmap()
	if err != nil {
		return nil, err
	}

	// On-disk idmap of the volume (empty when unshifted or using idmapped mounts), unmapped volumes hold host IDs.
	var dstIdmap *idmap.Set
	if util.IsFalseOrEmpty(volConfig["security.shifted"]) {
		dstIdmap, err = c.NextIdmap()
		if err != nil {
			return nil, err
		}
	}

	return func(uid int64, gid int64) (int64, int64, error) {
		// Translate to container IDs, host-owned entries show up as nobody in the container.
		if srcIdmap != nil && srcIdmap.Len() > 0 {
			uid, gid = srcIdmap.ShiftFromNS(uid, gid)
			if uid == -1 {
				uid = 65534
			}

			if gid == -1 {
				gid = 65534
			}
		}

		// Translate to the volume's on-disk IDs.
		if dstIdmap != nil && dstIdmap.Len() > 0 {
			uid, gid = dstIdmap.ShiftIntoNS(uid, gid)
			if uid == -1 || gid == -1 {
				return -1, -1, errors.New("Ownership isn't covered by the instance idmap")
			}
		}

		return uid, gid, nil
	}, nil
}

// copyRootfsPath copies the directory at the device path inside the rootfs into the empty target.
func (d *disk) copyRootfsPath(c instance.Container, dstRoot *os.Root, mapID idMapper) error {
	rootfs, err := os.OpenRoot(c.RootfsPath())
	if err != nil {
		return fmt.Errorf("Failed opening instance rootfs: %w", err)
	}

	defer logger.WarnOnError(rootfs.Close, "Failed to close instance rootfs")

	relPath := strings.TrimPrefix(filepath.Clean(d.config["path"]), "/")
	if relPath == "" || relPath == "." {
		return errors.New(`The "initial.copy" property can't be used with the root path`)
	}

	// Symlinks are resolved within the rootfs only.
	info, err := rootfs.Stat(relPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			d.logger.Debug("Nothing to copy, path doesn't exist in the instance", logger.Ctx{"path": d.config["path"]})
			return nil
		}

		return fmt.Errorf("Failed accessing %q in the instance: %w", d.config["path"], err)
	}

	if !info.IsDir() {
		return fmt.Errorf("Path %q in the instance isn't a directory", d.config["path"])
	}

	srcRoot, err := rootfs.OpenRoot(relPath)
	if err != nil {
		return fmt.Errorf("Failed opening %q in the instance: %w", d.config["path"], err)
	}

	defer logger.WarnOnError(srcRoot.Close, "Failed to close instance path")

	d.logger.Debug("Copying instance content into volume", logger.Ctx{"path": d.config["path"]})

	err = d.copyTree(srcRoot, dstRoot, ".", mapID)
	if err != nil {
		return fmt.Errorf("Failed copying %q into the volume: %w", d.config["path"], err)
	}

	return nil
}

// copyTree recursively copies the directory, regular file or symlink at path from src into dst with its metadata.
func (d *disk) copyTree(src *os.Root, dst *os.Root, path string, mapID idMapper) error {
	// An os.Root isn't held to the kernel's path length limit, enforce it to bound the recursion.
	if len(path) >= unix.PathMax {
		return fmt.Errorf("Failed copying path: %w", unix.ENAMETOOLONG)
	}

	info, err := src.Lstat(path)
	if err != nil {
		return err
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("Failed getting ownership of %q", path)
	}

	uid, gid, err := mapID(int64(st.Uid), int64(st.Gid))
	if err != nil {
		return fmt.Errorf("Failed mapping ownership of %q: %w", path, err)
	}

	mode := info.Mode()
	switch {
	case mode.IsDir():
		return d.copyDirectory(src, dst, path, info, uid, gid, mapID)

	case mode.IsRegular():
		return copyRegularFile(src, dst, path, info, uid, gid, mapID)

	case mode&fs.ModeSymlink != 0:
		target, err := src.Readlink(path)
		if err != nil {
			return err
		}

		err = dst.Symlink(target, path)
		if err != nil {
			return err
		}

		err = dst.Lchown(path, int(uid), int(gid))
		if err != nil {
			_ = dst.Remove(path)
			return err
		}

		return nil

	default:
		d.logger.Debug("Skipping special file during initial copy", logger.Ctx{"path": path, "mode": mode.String()})
		return nil
	}
}

// copyDirectory copies a single directory along with its content and metadata.
func (d *disk) copyDirectory(src *os.Root, dst *os.Root, path string, info fs.FileInfo, uid int64, gid int64, mapID idMapper) error {
	if path != "." {
		err := dst.Mkdir(path, 0o700)
		if err != nil {
			return err
		}
	}

	// Keep track of the entry being copied to know what to remove on failure.
	current := ""
	copied := false

	err := func() error {
		srcDir, err := src.Open(path)
		if err != nil {
			return err
		}

		defer logger.WarnOnError(srcDir.Close, "Failed to close source directory")

		// Go through the content in batches as there's no limit on the size of a directory.
		for {
			names, err := srcDir.Readdirnames(initialCopyDirBatch)
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}

			for _, name := range names {
				current = name

				err = d.copyTree(src, dst, filepath.Join(path, name), mapID)
				if err != nil {
					return err
				}
			}

			if len(names) == 0 {
				break
			}
		}

		copied = true

		// Directory metadata is applied once its content has been copied so restrictive modes don't get in the way.
		dstDir, err := dst.Open(path)
		if err != nil {
			return err
		}

		defer logger.WarnOnError(dstDir.Close, "Failed to close destination directory")

		err = copyMetadata(srcDir, dstDir, info, uid, gid, mapID)
		if err != nil {
			return fmt.Errorf("Failed setting metadata on %q: %w", path, err)
		}

		return nil
	}()
	if err != nil {
		// Drop what got copied (the failed entry cleans up after itself), leaving what others stored meanwhile.
		if copied {
			initialCopyRemoveEntries(src, dst, path, "")
		} else if current != "" {
			initialCopyRemoveEntries(src, dst, path, current)
		}

		if path != "." {
			_ = dst.Remove(path)
		}

		return err
	}

	return nil
}

// initialCopyRemoveEntries removes the copies of a source directory's entries, stopping at the named one (if any).
func initialCopyRemoveEntries(src *os.Root, dst *os.Root, path string, stop string) {
	srcDir, err := src.Open(path)
	if err != nil {
		return
	}

	defer logger.WarnOnError(srcDir.Close, "Failed to close source directory")

	for {
		names, _ := srcDir.Readdirnames(initialCopyDirBatch)
		if len(names) == 0 {
			return
		}

		for _, name := range names {
			if stop != "" && name == stop {
				return
			}

			initialCopyRemove(src, dst, filepath.Join(path, name))
		}
	}
}

// initialCopyRemove removes the copy of a source entry, directories only once empty.
func initialCopyRemove(src *os.Root, dst *os.Root, path string) {
	if len(path) >= unix.PathMax {
		return
	}

	info, err := src.Lstat(path)
	if err != nil {
		return
	}

	mode := info.Mode()
	switch {
	case mode.IsDir():
		initialCopyRemoveEntries(src, dst, path, "")
	case mode.IsRegular(), mode&fs.ModeSymlink != 0:
	default:
		// Special files don't get copied.
		return
	}

	_ = dst.Remove(path)
}

// copyRegularFile copies a single regular file along with its metadata.
func copyRegularFile(src *os.Root, dst *os.Root, path string, info fs.FileInfo, uid int64, gid int64, mapID idMapper) error {
	srcFile, err := src.Open(path)
	if err != nil {
		return err
	}

	defer logger.WarnOnError(srcFile.Close, "Failed to close source file")

	dstFile, err := dst.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}

	defer logger.WarnOnError(dstFile.Close, "Failed to close destination file")

	err = copyFileData(srcFile, dstFile)
	if err != nil {
		_ = dst.Remove(path)
		return err
	}

	err = copyMetadata(srcFile, dstFile, info, uid, gid, mapID)
	if err != nil {
		_ = dst.Remove(path)
		return fmt.Errorf("Failed setting metadata on %q: %w", path, err)
	}

	return nil
}

// copyFileData copies the content of src into the empty dst, leaving holes where src has them.
func copyFileData(src *os.File, dst *os.File) error {
	size, err := src.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}

	var offset int64
	for offset < size {
		// Find the next data region (the rest of the file when holes aren't reported).
		data, err := src.Seek(offset, unix.SEEK_DATA)
		if err != nil {
			// Nothing but a hole is left.
			if errors.Is(err, unix.ENXIO) {
				break
			}

			return err
		}

		hole, err := src.Seek(data, unix.SEEK_HOLE)
		if err != nil {
			return err
		}

		_, err = src.Seek(data, io.SeekStart)
		if err != nil {
			return err
		}

		_, err = dst.Seek(data, io.SeekStart)
		if err != nil {
			return err
		}

		_, err = io.CopyN(dst, src, hole-data)
		if err != nil {
			return err
		}

		offset = hole
	}

	// Cover a trailing hole.
	return dst.Truncate(size)
}

// copyMetadata applies ownership, mode, xattrs and times from src onto the open dst file.
func copyMetadata(src *os.File, dst *os.File, info fs.FileInfo, uid int64, gid int64, mapID idMapper) error {
	err := dst.Chown(int(uid), int(gid))
	if err != nil {
		return err
	}

	// Set the mode after the ownership as chown clears the setuid and setgid bits.
	err = dst.Chmod(info.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky))
	if err != nil {
		return err
	}

	err = copyXattrs(int(src.Fd()), int(dst.Fd()), mapID)
	if err != nil {
		return err
	}

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}

	atime := time.Unix(st.Atim.Unix())
	mtime := time.Unix(st.Mtim.Unix())

	return unix.Futimes(int(dst.Fd()), []unix.Timeval{unix.NsecToTimeval(atime.UnixNano()), unix.NsecToTimeval(mtime.UnixNano())})
}

// POSIX ACL xattr encoding (include/uapi/linux/posix_acl_xattr.h).
const (
	posixACLVersion = 2

	aclUser  = 0x02
	aclGroup = 0x08
)

// File capabilities xattr encoding (include/uapi/linux/capability.h).
const (
	vfsCapRevisionMask = 0xff000000
	vfsCapRevision3    = 0x03000000

	vfsCapSize   = 20
	vfsNSCapSize = 24
)

// mapXattr translates the on-disk IDs held in POSIX ACLs and file capabilities like the ownership of their file.
func mapXattr(name string, value []byte, owner *unix.Stat_t, mapID idMapper) ([]byte, error) {
	switch name {
	case "system.posix_acl_access", "system.posix_acl_default":
		if len(value) < 4 || (len(value)-4)%8 != 0 || binary.LittleEndian.Uint32(value) != posixACLVersion {
			return nil, errors.New("Invalid POSIX ACL")
		}

		// Translate the named user and group entries, paired with the owner as that's known to be mapped.
		for off := 4; off < len(value); off += 8 {
			id := int64(binary.LittleEndian.Uint32(value[off+4:]))

			var err error
			switch binary.LittleEndian.Uint16(value[off:]) {
			case aclUser:
				id, _, err = mapID(id, int64(owner.Gid))
			case aclGroup:
				_, id, err = mapID(int64(owner.Uid), id)
			default:
				continue
			}

			if err != nil {
				return nil, err
			}

			binary.LittleEndian.PutUint32(value[off+4:], uint32(id))
		}

	case "security.capability":
		if len(value) < 4 {
			return nil, errors.New("Invalid file capabilities")
		}

		// Only revision 3 records a root user, older revisions are valid for on-disk root.
		magic := binary.LittleEndian.Uint32(value)
		rootUID := int64(0)
		if magic&vfsCapRevisionMask == vfsCapRevision3 {
			if len(value) != vfsNSCapSize {
				return nil, errors.New("Invalid file capabilities")
			}

			rootUID = int64(binary.LittleEndian.Uint32(value[vfsCapSize:]))
		} else if len(value) > vfsCapSize {
			return nil, errors.New("Invalid file capabilities")
		}

		newRootUID, _, err := mapID(rootUID, int64(owner.Gid))
		if err != nil {
			return nil, err
		}

		if newRootUID == rootUID {
			return value, nil
		}

		// Revision 3 is a superset of the older ones with the root user added at the end.
		nsValue := make([]byte, vfsNSCapSize)
		copy(nsValue, value)
		binary.LittleEndian.PutUint32(nsValue, magic&^vfsCapRevisionMask|vfsCapRevision3)
		binary.LittleEndian.PutUint32(nsValue[vfsCapSize:], uint32(newRootUID))

		return nsValue, nil
	}

	return value, nil
}

// copyXattrs copies all extended attributes between two open files, translating the IDs that they hold.
func copyXattrs(srcFd int, dstFd int, mapID idMapper) error {
	size, err := unix.Flistxattr(srcFd, nil)
	if err != nil {
		if errors.Is(err, unix.ENOTSUP) {
			return nil
		}

		return err
	}

	if size == 0 {
		return nil
	}

	buf := make([]byte, size)
	size, err = unix.Flistxattr(srcFd, buf)
	if err != nil {
		return err
	}

	var st unix.Stat_t
	err = unix.Fstat(srcFd, &st)
	if err != nil {
		return err
	}

	for _, name := range strings.Split(strings.TrimRight(string(buf[:size]), "\x00"), "\x00") {
		if name == "" {
			continue
		}

		valueSize, err := unix.Fgetxattr(srcFd, name, nil)
		if err != nil {
			return err
		}

		value := make([]byte, valueSize)
		valueSize, err = unix.Fgetxattr(srcFd, name, value)
		if err != nil {
			return err
		}

		// An empty buffer gets the new size rather than ERANGE.
		if valueSize > len(value) {
			return fmt.Errorf("Failed getting xattr %q: %w", name, unix.ERANGE)
		}

		value, err = mapXattr(name, value[:valueSize], &st, mapID)
		if err != nil {
			return fmt.Errorf("Failed mapping xattr %q: %w", name, err)
		}

		err = unix.Fsetxattr(dstFd, name, value, 0)
		if err != nil {
			if errors.Is(err, unix.ENOTSUP) {
				continue
			}

			return fmt.Errorf("Failed setting xattr %q: %w", name, err)
		}
	}

	return nil
}
