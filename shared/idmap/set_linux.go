//go:build linux && cgo

package idmap

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/util"
)

const (
	// VFS3FSCapsUnknown indicates unknown support for VFS v3 fscaps.
	VFS3FSCapsUnknown = int32(-1)

	// VFS3FSCapsUnsupported indicates the kernel does not support VFS v3 fscaps.
	VFS3FSCapsUnsupported = int32(0)

	// VFS3FSCapsSupported indicates the kernel supports VFS v3 fscaps.
	VFS3FSCapsSupported = int32(1)
)

// VFS3FSCaps can be set to tell the shifter if VFS v3 fscaps are supported.
var VFS3FSCaps = VFS3FSCapsUnknown

// ShiftSkipper is a function used to skip shifting or unshifting specific paths.
type ShiftSkipper func(dir string, absPath string, fi os.FileInfo, newuid int64, newgid int64) error

// ShiftPath shifts a whole filesystem tree.
func (m *Set) ShiftPath(p string, skipper ShiftSkipper) error {
	return m.doShiftIntoContainer(p, "in", skipper)
}

// UnshiftPath unshifts a whole filesystem tree.
func (m *Set) UnshiftPath(p string, skipper ShiftSkipper) error {
	return m.doShiftIntoContainer(p, "out", skipper)
}

// ToUIDMappings converts an idmapset to a slice of syscall.SysProcIDMap.
func (m *Set) ToUIDMappings() []syscall.SysProcIDMap {
	mapping := []syscall.SysProcIDMap{}

	for _, e := range m.Entries {
		if !e.IsUID {
			continue
		}

		mapping = append(mapping, syscall.SysProcIDMap{
			ContainerID: int(e.NSID),
			HostID:      int(e.HostID),
			Size:        int(e.MapRange),
		})
	}

	return mapping
}

// ToGIDMappings converts an idmapset to a slice of syscall.SysProcIDMap.
func (m *Set) ToGIDMappings() []syscall.SysProcIDMap {
	mapping := []syscall.SysProcIDMap{}

	for _, e := range m.Entries {
		if !e.IsGID {
			continue
		}

		mapping = append(mapping, syscall.SysProcIDMap{
			ContainerID: int(e.NSID),
			HostID:      int(e.HostID),
			Size:        int(e.MapRange),
		})
	}

	return mapping
}

func (m *Set) doShiftIntoContainer(dir string, how string, skipper ShiftSkipper) error {
	if how == "in" && atomic.LoadInt32(&VFS3FSCaps) == VFS3FSCapsUnknown {
		if SupportsVFS3FSCaps(dir) {
			atomic.StoreInt32(&VFS3FSCaps, VFS3FSCapsSupported)
		} else {
			atomic.StoreInt32(&VFS3FSCaps, VFS3FSCapsUnsupported)
		}
	}

	// Expand any symlink before the final path component.
	tmp := filepath.Dir(dir)
	tmp, err := filepath.EvalSymlinks(tmp)
	if err != nil {
		return fmt.Errorf("Failed expanding symlinks of %q: %w", tmp, err)
	}

	dir = filepath.Join(tmp, filepath.Base(dir))
	dir = strings.TrimRight(dir, "/")

	if !util.PathExists(dir) {
		return fmt.Errorf("No such file or directory: %q", dir)
	}

	// Keep the top of the tree open as it may be changing under us.
	root, err := os.OpenFile(dir, unix.O_PATH|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("Failed opening %q: %w", dir, err)
	}

	defer logger.WarnOnError(root.Close, "Failed to close file")

	// Inode numbers are only unique per device.
	type inode struct {
		dev uint64
		ino uint64
	}

	hardLinks := map[inode]struct{}{}
	convert := func(f *os.File, fi os.FileInfo) error {
		p := f.Name()
		fd := int(f.Fd())

		// Path based calls go through the file descriptor to act on the pinned entry.
		fdPath := fmt.Sprintf("/proc/self/fd/%d", fd)

		var stat unix.Stat_t
		err := unix.Fstat(fd, &stat)
		if err != nil {
			return err
		}

		// Directories can't be hard linked, no need to track them.
		if stat.Nlink >= 2 && !fi.IsDir() {
			ino := inode{dev: uint64(stat.Dev), ino: stat.Ino}

			_, ok := hardLinks[ino]
			if ok {
				return nil
			}

			hardLinks[ino] = struct{}{}
		}

		uid := int64(stat.Uid)
		gid := int64(stat.Gid)
		caps := []byte{}

		var newuid, newgid int64
		switch how {
		case "in":
			newuid, newgid = m.ShiftIntoNS(uid, gid)
		case "out":
			newuid, newgid = m.ShiftFromNS(uid, gid)
		}

		// Handle skipping.
		if skipper != nil {
			err := skipper(dir, p, fi, newuid, newgid)
			// Pass through SkipAll and SkipDir.
			if err == filepath.SkipAll || err == filepath.SkipDir {
				return err
			}

			// All other errors result in simple file skipping.
			if err != nil {
				return nil
			}
		}

		// Dump capabilities.
		if fi.Mode()&os.ModeSymlink == 0 {
			caps, err = GetCaps(fdPath)
			if err != nil {
				return fmt.Errorf("Failed to get file capabilities of %q: %w", p, err)
			}
		}

		// Shift owner.
		err = unix.Fchownat(fd, "", int(newuid), int(newgid), unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW)
		if err != nil {
			return fmt.Errorf("Failed to change ownership of %q: %w", p, err)
		}

		if fi.Mode()&os.ModeSymlink == 0 {
			// Restore the mode as changing the owner clears the setuid and setgid bits.
			err = unix.Chmod(fdPath, stat.Mode&0o7777)
			if err != nil {
				return fmt.Errorf("Failed to change mode of %q: %w", p, err)
			}

			// Shift POSIX ACLs.
			err = ShiftACL(fdPath, func(uid int64, gid int64) (int64, int64) { return m.doShiftIntoNS(uid, gid, how) })
			if err != nil {
				return fmt.Errorf("Failed to shift ACLs of %q: %w", p, err)
			}

			// Shift capabilities.
			if len(caps) != 0 {
				rootUID := capsRootUID(caps)
				if how == "in" || rootUID != 0 {
					rootUID, _ = m.doShiftIntoNS(rootUID, -1, how)
				}

				// The owner change above already removed the capabilities.
				if rootUID == -1 {
					logger.Warnf("Dropping file capabilities of an unmapped user on %q", p)
					return nil
				}

				if how != "in" || atomic.LoadInt32(&VFS3FSCaps) == VFS3FSCapsSupported {
					err = SetCaps(fdPath, caps, rootUID)
					if err != nil {
						logger.Warnf("Unable to set file capabilities on %q: %v", p, err)
					}
				}
			}
		}

		return nil
	}

	err = walkPinned(root, ".", convert)
	if err == filepath.SkipDir || err == filepath.SkipAll {
		return nil
	}

	return err
}

// walkPinned is a filepath.Walk that hands out O_PATH files opened below the root without following symlinks.
func walkPinned(root *os.File, relPath string, walkFn func(f *os.File, fi os.FileInfo) error) error {
	names, err := func() ([]string, error) {
		f := root
		if relPath != "." {
			p := filepath.Join(root.Name(), relPath)

			fd, err := unix.Openat2(int(root.Fd()), relPath, &unix.OpenHow{
				Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
				Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
			})
			if err != nil {
				return nil, fmt.Errorf("Failed opening %q: %w", p, err)
			}

			f = os.NewFile(uintptr(fd), p)
			defer logger.WarnOnError(f.Close, "Failed to close file")
		}

		fi, err := f.Stat()
		if err != nil {
			return nil, err
		}

		err = walkFn(f, fi)
		if err != nil {
			// A skipped directory just isn't entered.
			if err == filepath.SkipDir && fi.IsDir() {
				return nil, nil
			}

			return nil, err
		}

		if !fi.IsDir() {
			return nil, nil
		}

		// List the directory through its file descriptor.
		dir, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
		if err != nil {
			return nil, fmt.Errorf("Failed opening %q: %w", f.Name(), err)
		}

		defer logger.WarnOnError(dir.Close, "Failed to close directory")

		names, err := dir.Readdirnames(-1)
		if err != nil {
			return nil, fmt.Errorf("Failed listing %q: %w", f.Name(), err)
		}

		slices.Sort(names)

		return names, nil
	}()
	if err != nil {
		return err
	}

	for _, name := range names {
		err = walkPinned(root, filepath.Join(relPath, name), walkFn)
		if err != nil {
			// A skipped file ends the walk of its directory.
			if err == filepath.SkipDir {
				return nil
			}

			return err
		}
	}

	return nil
}
