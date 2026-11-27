package drivers

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unsafe"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v4"
	"golang.org/x/sys/unix"

	"github.com/lxc/incus/v7/internal/linux"
	"github.com/lxc/incus/v7/internal/server/backup"
	localUtil "github.com/lxc/incus/v7/internal/server/util"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/ioprogress"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/subprocess"
)

// Errors.
var (
	errBtrfsNoQuota  = errors.New("Quotas disabled on filesystem")
	errBtrfsNoQGroup = errors.New("Unable to find quota group")
)

// btrfsISOVolSuffix suffix used for iso content type volumes.
const btrfsISOVolSuffix = ".iso"

// setReceivedUUID sets the "Received UUID" field on a subvolume with the given path using ioctl.
func setReceivedUUID(path string, UUID string) error {
	type btrfsIoctlReceivedSubvolArgs struct {
		uuid [16]byte
		_    [22]uint64 // padding
	}

	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("Failed opening %s: %w", path, err)
	}

	defer logger.WarnOnError(f.Close, "Failed to close file")

	args := btrfsIoctlReceivedSubvolArgs{}

	strUUID, err := uuid.Parse(UUID)
	if err != nil {
		return fmt.Errorf("Failed parsing UUID: %w", err)
	}

	binUUID, err := strUUID.MarshalBinary()
	if err != nil {
		return fmt.Errorf("Failed converting UUID: %w", err)
	}

	copy(args.uuid[:], binUUID)

	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), linux.IoctlBtrfsSetReceivedSubvol, uintptr(unsafe.Pointer(&args)))
	if errno != 0 {
		return fmt.Errorf("Failed setting received UUID: %w", unix.Errno(errno))
	}

	return nil
}

func (d *btrfs) getMountOptions() string {
	// Allow overriding the default options.
	if d.config["btrfs.mount_options"] != "" {
		return d.config["btrfs.mount_options"]
	}

	return "user_subvol_rm_allowed"
}

func (d *btrfs) isSubvolume(path string) bool {
	// Stat the path.
	stat := unix.Stat_t{}
	err := unix.Lstat(path, &stat)
	if err != nil {
		return false
	}

	// Check if BTRFS_FIRST_FREE_OBJECTID is the inode number.
	if stat.Ino != 256 {
		return false
	}

	return true
}

func (d *btrfs) hasSubvolumes(path string) (bool, error) {
	var stdout strings.Builder

	err := subprocess.RunCommandWithFds(d.state.ShutdownCtx, nil, &stdout, "btrfs", "subvolume", "list", "-o", path)
	if err != nil {
		return false, err
	}

	return stdout.Len() > 0, nil
}

// isSubvolumeBeneath checks that subPath is a subvolume reached from rootPath without following any symlink.
func (d *btrfs) isSubvolumeBeneath(rootPath string, subPath string) bool {
	rootFd, err := unix.Open(rootPath, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}

	defer func() { _ = unix.Close(rootFd) }()

	fd, err := unix.Openat2(rootFd, subPath, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return false
	}

	defer func() { _ = unix.Close(fd) }()

	stat := unix.Stat_t{}
	err = unix.Fstat(fd, &stat)
	if err != nil {
		return false
	}

	// Check if BTRFS_FIRST_FREE_OBJECTID is the inode number.
	return stat.Ino == 256
}

func (d *btrfs) getSubvolumes(path string) ([]string, error) {
	// Make sure the path has a trailing slash.
	if !strings.HasSuffix(path, "/") {
		path = path + "/"
	}

	poolMountPath := GetPoolMountPath(d.name)
	if !strings.HasPrefix(path, poolMountPath+"/") {
		return nil, fmt.Errorf("%q is outside pool mount path %q", path, poolMountPath)
	}

	var result []string

	if d.state.OS.RunningInUserNS {
		// If using BTRFS in a nested container we cannot use "btrfs subvolume list" due to a permission error.
		// So instead walk the directory tree testing each directory to see if it is subvolume.
		err := filepath.Walk(path, func(fpath string, entry fs.FileInfo, err error) error {
			if err != nil {
				return err
			}

			// Ignore the base path.
			if strings.TrimRight(fpath, "/") == strings.TrimRight(path, "/") {
				return nil
			}

			// Subvolumes can only be directories.
			if !entry.IsDir() {
				return nil
			}

			// Check if directory is a subvolume.
			if d.isSubvolume(fpath) {
				result = append(result, strings.TrimPrefix(fpath, path))
			}

			return nil
		})
		if err != nil {
			return nil, err
		}
	} else {
		// If not running inside a nested container we can use "btrfs subvolume list" to get subvolumes which is more
		// performant than walking the directory tree.
		var stdout bytes.Buffer
		err := subprocess.RunCommandWithFds(d.state.ShutdownCtx, nil, &stdout, "btrfs", "subvolume", "list", poolMountPath)
		if err != nil {
			return nil, err
		}

		prefix := strings.TrimPrefix(path, poolMountPath+"/")
		scanner := bufio.NewScanner(&stdout)
		for scanner.Scan() {
			fields := strings.Fields(scanner.Text())

			if len(fields) != 9 {
				continue
			}

			if !strings.HasPrefix(fields[8], prefix) {
				continue
			}

			subVolPath := strings.TrimPrefix(fields[8], prefix)

			// Paths are printed unescaped, a line break in a directory name can forge an entry.
			if subVolPath == "." || subVolPath != filepath.Clean(subVolPath) || slices.Contains(result, subVolPath) {
				continue
			}

			if !d.isSubvolumeBeneath(path, subVolPath) {
				continue
			}

			result = append(result, subVolPath)
		}
	}

	return result, nil
}

// openVolumeDir opens the directory at subPath inside of the volume at rootPath without following symlinks.
func (d *btrfs) openVolumeDir(rootPath string, subPath string) (*os.File, error) {
	root, err := os.OpenFile(rootPath, unix.O_PATH|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, fmt.Errorf("Failed opening volume path %q: %w", rootPath, err)
	}

	defer logger.WarnOnError(root.Close, "Failed to close volume path")

	// Use openat2 as the content of the volume may be changed by its user at any time.
	fd, err := unix.Openat2(int(root.Fd()), filepath.Join(".", subPath), &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, fmt.Errorf("Failed opening subvolume path %q: %w", filepath.Join(rootPath, subPath), err)
	}

	return os.NewFile(uintptr(fd), filepath.Join(rootPath, subPath)), nil
}

// snapshotNestedSubvolume creates a snapshot of the subvolume at subPath inside of path at the same location in dest.
func (d *btrfs) snapshotNestedSubvolume(path string, dest string, subPath string) error {
	type btrfsIoctlVolArgsV2 struct {
		fd   int64
		_    [6]uint64 // transid, flags and unused
		name [4040]byte
	}

	src, err := d.openVolumeDir(path, subPath)
	if err != nil {
		return err
	}

	defer logger.WarnOnError(src.Close, "Failed to close subvolume")

	destParent, err := d.openVolumeDir(dest, filepath.Dir(subPath))
	if err != nil {
		return err
	}

	defer logger.WarnOnError(destParent.Close, "Failed to close subvolume")

	name := filepath.Base(subPath)

	// Clear the target for the subvol to use.
	_ = unix.Unlinkat(int(destParent.Fd()), name, unix.AT_REMOVEDIR)

	// Use the ioctl as "btrfs subvolume snapshot" would resolve both paths again.
	args := btrfsIoctlVolArgsV2{fd: int64(src.Fd())}
	copy(args.name[:len(args.name)-1], name)

	_, _, errno := unix.Syscall(unix.SYS_IOCTL, destParent.Fd(), linux.IoctlBtrfsSnapCreateV2, uintptr(unsafe.Pointer(&args)))
	if errno != 0 {
		return fmt.Errorf("Failed creating snapshot of %q at %q: %w", src.Name(), filepath.Join(dest, subPath), unix.Errno(errno))
	}

	return nil
}

// deleteNestedSubvolume deletes the subvolume at subPath inside of the volume at rootPath.
func (d *btrfs) deleteNestedSubvolume(rootPath string, subPath string) error {
	type btrfsIoctlVolArgs struct {
		_    int64 // fd
		name [4088]byte
	}

	subVol, err := d.openVolumeDir(rootPath, subPath)
	if err != nil {
		return err
	}

	defer logger.WarnOnError(subVol.Close, "Failed to close subvolume")

	parent, err := d.openVolumeDir(rootPath, filepath.Dir(subPath))
	if err != nil {
		return err
	}

	defer logger.WarnOnError(parent.Close, "Failed to close subvolume")

	// Attempt (but don't fail on) to delete any qgroup on the subvolume.
	fdPath := fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), subVol.Fd())
	qgroup, _, err := d.getQGroup(fdPath)
	if err == nil {
		_, _ = subprocess.RunCommand("btrfs", "qgroup", "destroy", qgroup, fdPath)
	}

	// Temporarily change ownership & mode to help with nesting.
	_ = subVol.Chmod(0o700)
	_ = subVol.Chown(0, 0)

	// Use the ioctl as "btrfs subvolume delete" would resolve the path again.
	args := btrfsIoctlVolArgs{}
	copy(args.name[:len(args.name)-1], filepath.Base(subPath))

	_, _, errno := unix.Syscall(unix.SYS_IOCTL, parent.Fd(), linux.IoctlBtrfsSnapDestroy, uintptr(unsafe.Pointer(&args)))
	if errno != 0 {
		return unix.Errno(errno)
	}

	return nil
}

// snapshotSubvolume creates a snapshot of the specified path at the dest supplied. If recursion is true and
// sub volumes are found below the path then they are created at the relative location in dest.
func (d *btrfs) snapshotSubvolume(path string, dest string, recursion bool) (revert.Hook, error) {
	reverter := revert.New()
	defer reverter.Fail()

	// Single subvolume creation.
	snapshot := func(path string, dest string) error {
		_, err := subprocess.RunCommand("btrfs", "subvolume", "snapshot", path, dest)
		if err != nil {
			return err
		}

		reverter.Add(func() {
			// Don't delete recursive since there already is a revert hook
			// for each subvolume that got created.
			_ = d.deleteSubvolume(dest, false)
		})

		return nil
	}

	// First snapshot the root.
	err := snapshot(path, dest)
	if err != nil {
		return nil, err
	}

	// Now snapshot all subvolumes of the root.
	if recursion {
		// Get the subvolumes list.
		subSubVols, err := d.getSubvolumes(path)
		if err != nil {
			return nil, err
		}

		sort.Strings(subSubVols)

		for _, subSubVol := range subSubVols {
			err := d.snapshotNestedSubvolume(path, dest, subSubVol)
			if err != nil {
				return nil, err
			}

			reverter.Add(func() { _ = d.deleteNestedSubvolume(dest, subSubVol) })
		}
	}

	cleanup := reverter.Clone().Fail
	reverter.Success()
	return cleanup, nil
}

func (d *btrfs) deleteSubvolume(rootPath string, recursion bool) error {
	// Single subvolume deletion.
	destroy := func(path string) error {
		// Attempt (but don't fail on) to delete any qgroup on the subvolume.
		qgroup, _, err := d.getQGroup(path)
		if err == nil {
			_, _ = subprocess.RunCommand("btrfs", "qgroup", "destroy", qgroup, path)
		}

		// Temporarily change ownership & mode to help with nesting.
		_ = os.Chmod(path, 0o700)
		_ = os.Chown(path, 0, 0)

		// Delete the subvolume itself.
		_, err = subprocess.RunCommand("btrfs", "subvolume", "delete", path)

		return err
	}

	// Try and ensure volume is writable to possibility of destroy failing.
	err := d.setSubvolumeReadonlyProperty(rootPath, false)
	if err != nil {
		d.logger.Warn("Failed setting subvolume writable", logger.Ctx{"path": rootPath, "err": err})
	}

	// Attempt to delete the root subvol itself (short path).
	err = destroy(rootPath)
	if err == nil {
		return nil
	} else if !recursion {
		return fmt.Errorf("Failed deleting subvolume %q: %w", rootPath, err)
	}

	// Delete subsubvols as recursion enabled.

	// Get the subvolumes list.
	subSubVols, err := d.getSubvolumes(rootPath)
	if err != nil {
		return err
	}

	// Perform a first pass and ensure all sub volumes are writable.
	sort.Sort(sort.StringSlice(subSubVols))
	for _, subSubVol := range subSubVols {
		subSubVolPath := filepath.Join(rootPath, subSubVol)
		err = d.setNestedSubvolumeReadonlyProperty(rootPath, subSubVol, false)
		if err != nil {
			d.logger.Warn("Failed setting subvolume writable", logger.Ctx{"path": subSubVolPath, "err": err})
		}
	}

	// Perform a second pass to delete subvolumes.
	sort.Sort(sort.Reverse(sort.StringSlice(subSubVols)))
	for _, subSubVol := range subSubVols {
		subSubVolPath := filepath.Join(rootPath, subSubVol)
		err := d.deleteNestedSubvolume(rootPath, subSubVol)
		if err != nil {
			return fmt.Errorf("Failed deleting subvolume %q: %w", subSubVolPath, err)
		}
	}

	// Delete the root subvol itself.
	err = destroy(rootPath)
	if err != nil {
		return fmt.Errorf("Failed deleting subvolume %q: %w", rootPath, err)
	}

	return nil
}

func (d *btrfs) getQGroup(path string) (string, int64, error) {
	// Try to get the qgroup details.
	output, err := subprocess.RunCommand("btrfs", "qgroup", "show", "-e", "-f", "--raw", path)
	if err != nil {
		return "", -1, errBtrfsNoQuota
	}

	// Parse to extract the qgroup identifier.
	var qgroup string
	usage := int64(-1)
	for line := range strings.SplitSeq(output, "\n") {
		// Use case-insensitive field title match because BTRFS tooling changed casing between versions.
		if line == "" || strings.HasPrefix(strings.ToLower(line), "qgroupid") || strings.HasPrefix(line, "-") {
			continue
		}

		fields := strings.Fields(line)

		// The BTRFS tooling changed the number of columns between versions so we only check for minimum.
		if len(fields) < 3 {
			continue
		}

		qgroup = fields[0]
		val, err := strconv.ParseInt(fields[2], 10, 64)
		if err == nil {
			usage = val
		}

		break
	}

	if qgroup == "" {
		return "", -1, errBtrfsNoQGroup
	}

	return qgroup, usage, nil
}

func (d *btrfs) sendSubvolume(path string, parent string, conn io.ReadWriteCloser, tracker *ioprogress.ProgressTracker) error {
	defer logger.WarnOnError(conn.Close, "Failed to close connection")

	// Assemble btrfs send command.
	args := []string{"send"}
	if parent != "" {
		args = append(args, "-p", parent)
	}

	args = append(args, path)
	cmd := exec.Command("btrfs", args...)

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}

	// Setup progress tracker.
	var stdout io.WriteCloser = conn
	if tracker != nil {
		stdout = &ioprogress.ProgressWriter{
			WriteCloser: conn,
			Tracker:     tracker,
		}
	}

	cmd.Stdout = stdout

	// Run the command.
	err = cmd.Start()
	if err != nil {
		return err
	}

	// Read any error.
	output, err := io.ReadAll(stderr)
	if err != nil {
		logger.Errorf("Problem reading btrfs send stderr: %s", err)
	}

	err = cmd.Wait()
	if err != nil {
		return fmt.Errorf("Btrfs send failed: %w (%s)", err, string(output))
	}

	return nil
}

// setSubvolumeReadonlyProperty sets the readonly property on the subvolume to true or false.
func (d *btrfs) setSubvolumeReadonlyProperty(path string, readonly bool) error {
	// Silently ignore requests to set subvolume readonly property if running in a user namespace as we won't
	// be able to change it if it is readonly already, and making it readonly will mean we cannot undo it.
	if d.state.OS.RunningInUserNS {
		return nil
	}

	args := []string{"property", "set", "-f", "-ts", path, "ro", fmt.Sprintf("%t", readonly)}

	_, err := subprocess.RunCommand("btrfs", args...)
	return err
}

// setNestedSubvolumeReadonlyProperty sets the readonly property on the subvolume at subPath inside of the volume at rootPath.
func (d *btrfs) setNestedSubvolumeReadonlyProperty(rootPath string, subPath string, readonly bool) error {
	// Silently ignore requests when running in a user namespace (see setSubvolumeReadonlyProperty).
	if d.state.OS.RunningInUserNS {
		return nil
	}

	subVol, err := d.openVolumeDir(rootPath, subPath)
	if err != nil {
		return err
	}

	defer logger.WarnOnError(subVol.Close, "Failed to close subvolume")

	// Use the ioctl as "btrfs property set" would resolve the path again.
	var flags uint64
	if readonly {
		flags = linux.BtrfsSubvolRdonly
	}

	_, _, errno := unix.Syscall(unix.SYS_IOCTL, subVol.Fd(), linux.IoctlBtrfsSubvolSetflags, uintptr(unsafe.Pointer(&flags)))
	if errno != 0 {
		return fmt.Errorf("Failed setting readonly property on %q: %w", subVol.Name(), unix.Errno(errno))
	}

	return nil
}

// BTRFSSubVolume is the structure used to store information about a subvolume.
// Note: This is used by both migration and backup subsystems so do not modify without considering both!
type BTRFSSubVolume struct {
	Path     string `json:"path" yaml:"path"`         // Path inside the volume where the subvolume belongs (so / is the top of the volume tree).
	Snapshot string `json:"snapshot" yaml:"snapshot"` // Snapshot name the subvolume belongs to.
	Readonly bool   `json:"readonly" yaml:"readonly"` // Is the sub volume read only or not.
	UUID     string `json:"uuid" yaml:"uuid"`         // The subvolume UUID.
}

// getSubvolumesMetaData retrieves subvolume meta data with paths relative to the root volume.
// The first item in the returned list is the root subvolume itself.
func (d *btrfs) getSubvolumesMetaData(vol Volume) ([]BTRFSSubVolume, error) {
	var subVols []BTRFSSubVolume

	snapName := ""
	if vol.IsSnapshot() {
		_, snapName, _ = api.GetParentAndSnapshotName(vol.name)
	}

	// Add main root volume to subvolumes list first.
	subVols = append(subVols, BTRFSSubVolume{
		Snapshot: snapName,
		Path:     string(filepath.Separator),
		Readonly: BTRFSSubVolumeIsRo(vol.MountPath()),
	})

	// Find any subvolumes in volume.
	subVolPaths, err := d.getSubvolumes(vol.MountPath())
	if err != nil {
		return nil, err
	}

	sort.Strings(subVolPaths)

	// Add any subvolumes under the root subvolume with relative path to root.
	for _, subVolPath := range subVolPaths {
		subVols = append(subVols, BTRFSSubVolume{
			Snapshot: snapName,
			Path:     fmt.Sprintf("%s%s", string(filepath.Separator), subVolPath),
			Readonly: BTRFSSubVolumeIsRo(filepath.Join(vol.MountPath(), subVolPath)),
		})
	}

	if !d.state.OS.RunningInUserNS {
		originUUIDs, err := d.getSubVolumeOriginUUIDs(vol.pool)
		if err != nil {
			return nil, err
		}

		for i, subVol := range subVols {
			subVols[i].UUID = originUUIDs[filepath.Join(vol.MountPath(), subVol.Path)]
		}
	}

	return subVols, nil
}

// getSubVolumeOriginUUIDs returns the UUID identifying each subvolume of the pool in a send stream, keyed by path.
// That is the received UUID of a received subvolume and the subvolume's own UUID otherwise.
func (d *btrfs) getSubVolumeOriginUUIDs(poolName string) (map[string]string, error) {
	stdout := strings.Builder{}

	poolMountPath := GetPoolMountPath(poolName)

	// List all subvolumes in the given filesystem with their UUIDs and received UUIDs.
	err := subprocess.RunCommandWithFds(context.TODO(), nil, &stdout, "btrfs", "subvolume", "list", "-u", "-R", poolMountPath)
	if err != nil {
		return nil, err
	}

	originUUIDs := make(map[string]string)

	scanner := bufio.NewScanner(strings.NewReader(stdout.String()))

	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())

		if len(fields) != 13 {
			continue
		}

		originUUID := fields[10]
		if fields[8] != "-" {
			originUUID = fields[8]
		}

		originUUIDs[filepath.Join(poolMountPath, fields[12])] = originUUID
	}

	return originUUIDs, nil
}

func (d *btrfs) getSubVolumeReceivedUUID(vol Volume) (string, error) {
	stdout := strings.Builder{}

	poolMountPath := GetPoolMountPath(vol.pool)

	// List all subvolumes in the given filesystem with their UUIDs.
	err := subprocess.RunCommandWithFds(context.TODO(), nil, &stdout, "btrfs", "subvolume", "list", "-R", poolMountPath)
	if err != nil {
		return "", err
	}

	scanner := bufio.NewScanner(strings.NewReader(stdout.String()))

	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())

		if len(fields) != 11 {
			continue
		}

		if vol.MountPath() == filepath.Join(poolMountPath, fields[10]) && fields[8] != "-" {
			return fields[8], nil
		}
	}

	return "", nil
}

// BTRFSMetaDataHeader is the meta data header about the volumes being sent/stored.
// Note: This is used by both migration and backup subsystems so do not modify without considering both!
type BTRFSMetaDataHeader struct {
	Subvolumes []BTRFSSubVolume `json:"subvolumes" yaml:"subvolumes"` // Sub volumes inside the volume (including the top level ones).
	Held       []string         `json:"held" yaml:"held,omitempty"`   // Snapshots a refresh target already holds, reported back to the source.
}

// validate ensures every snapshot name is a single path segment and every subvolume path stays within the volume.
// It must be called on any header decoded from untrusted input (backup tarballs, migration wire).
func (h *BTRFSMetaDataHeader) validate() error {
	for _, subVol := range h.Subvolumes {
		// An empty snapshot name refers to the main volume.
		if subVol.Snapshot != "" {
			err := validateSnapshotName(subVol.Snapshot)
			if err != nil {
				return err
			}
		}

		rel := strings.TrimPrefix(subVol.Path, string(filepath.Separator))
		if rel != "" && !filepath.IsLocal(rel) {
			return fmt.Errorf("Invalid subvolume path %q", subVol.Path)
		}
	}

	return nil
}

// subvolumePath returns the location of a subvolume within a volume, refusing symlinks leading outside of it.
func (d *btrfs) subvolumePath(volPath string, subVolPath string) (string, error) {
	rel := strings.TrimPrefix(filepath.Clean(subVolPath), string(filepath.Separator))
	if rel == "" || rel == "." {
		return volPath, nil
	}

	root, err := os.OpenRoot(volPath)
	if err != nil {
		return "", err
	}

	defer func() { _ = root.Close() }()

	parent, err := root.Open(filepath.Dir(rel))
	if err != nil {
		return "", fmt.Errorf("Invalid subvolume path %q: %w", subVolPath, err)
	}

	defer func() { _ = parent.Close() }()

	// Get the symlink-free path of the parent directory.
	parentPath, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", parent.Fd()))
	if err != nil {
		return "", err
	}

	return filepath.Join(parentPath, filepath.Base(rel)), nil
}

// validateAgainstOffer rejects a migration response naming a subvolume that the source didn't offer.
func (h *BTRFSMetaDataHeader) validateAgainstOffer(offer *BTRFSMetaDataHeader) error {
	offered := make(map[BTRFSSubVolume]struct{}, len(offer.Subvolumes))
	for _, subVol := range offer.Subvolumes {
		offered[BTRFSSubVolume{Path: subVol.Path, Snapshot: subVol.Snapshot}] = struct{}{}
	}

	for _, subVol := range h.Subvolumes {
		_, ok := offered[BTRFSSubVolume{Path: subVol.Path, Snapshot: subVol.Snapshot}]
		if !ok {
			return fmt.Errorf("Subvolume %q of snapshot %q was not offered", subVol.Path, subVol.Snapshot)
		}
	}

	return nil
}

// restorationHeader scans the volume and any specified snapshots, returning a header containing subvolume metadata
// for use in restoring a volume and its snapshots onto another system. The metadata returned represents how the
// subvolumes should be restored, not necessarily how they are on disk now. Most of the time this is the same,
// however in circumstances where the volume being scanned is itself a snapshot, the returned metadata will
// not report the volume as readonly or as being a snapshot, as the expectation is that this volume will be
// restored on the target system as a normal volume and not a snapshot.
func (d *btrfs) restorationHeader(vol Volume, snapshots []string) (*BTRFSMetaDataHeader, error) {
	var migrationHeader BTRFSMetaDataHeader

	// Add snapshots to volumes list.
	for _, snapName := range snapshots {
		snapVol, _ := vol.NewSnapshot(snapName)

		// Add snapshot root volume to volumes list.
		subVols, err := d.getSubvolumesMetaData(snapVol)
		if err != nil {
			return nil, err
		}

		migrationHeader.Subvolumes = append(migrationHeader.Subvolumes, subVols...)
	}

	// Add main root volume to volumes list.
	subVols, err := d.getSubvolumesMetaData(vol)
	if err != nil {
		return nil, err
	}

	// If vol is a snapshot itself, we force the volume as writable (even if it isn't on disk) and remove the
	// snapshot name indicator as the expectation is that this volume is going to be restored on the target
	// system as a normal (non-snapshot) writable volume.
	if vol.IsSnapshot() {
		subVols[0].Readonly = false
		for i := range subVols {
			subVols[i].Snapshot = ""
		}
	}

	migrationHeader.Subvolumes = append(migrationHeader.Subvolumes, subVols...)
	return &migrationHeader, nil
}

// loadOptimizedBackupHeader extracts optimized backup header from a given ReadSeeker.
func (d *btrfs) loadOptimizedBackupHeader(r io.ReadSeeker, mountPath string, basePrefix string) (*BTRFSMetaDataHeader, error) {
	header := BTRFSMetaDataHeader{}

	// Extract.
	tr, cancelFunc, err := backup.TarReader(r, d.state.OS, mountPath, -1)
	if err != nil {
		return nil, err
	}

	defer cancelFunc()

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break // End of archive.
		}

		if err != nil {
			return nil, fmt.Errorf("Error reading backup file for optimized backup header file: %w", err)
		}

		if hdr.Name == filepath.Join(basePrefix, "optimized_header.yaml") {
			loader, err := yaml.NewLoader(localUtil.MaxBytesReader(tr, 1024*1024))
			if err != nil {
				return nil, fmt.Errorf("Error parsing optimized backup header file: %w", err)
			}

			err = loader.Load(&header)
			if err != nil {
				return nil, fmt.Errorf("Error parsing optimized backup header file: %w", err)
			}

			err = header.validate()
			if err != nil {
				return nil, err
			}

			cancelFunc()
			return &header, nil
		}
	}

	return nil, errors.New("Optimized backup header file not found")
}

// receiveSubVolume receives a subvolume from an io.Reader into the receivePath and returns the path to the received subvolume.
func (d *btrfs) receiveSubVolume(r io.Reader, receivePath string, tracker *ioprogress.ProgressTracker) (string, error) {
	files, err := os.ReadDir(receivePath)
	if err != nil {
		return "", fmt.Errorf("Failed listing contents of %q: %w", receivePath, err)
	}

	// Setup progress tracker.
	stdin := r
	if tracker != nil {
		stdin = &ioprogress.ProgressReader{
			Reader:  r,
			Tracker: tracker,
		}
	}

	// Confine the receiver to the target so the stream can't redirect writes outside of it.
	err = subprocess.RunCommandWithFds(context.TODO(), stdin, nil, "btrfs", "receive", "--chroot", "-e", receivePath)
	if err != nil {
		return "", err
	}

	// Check contents of target path is expected after receive.
	newFiles, err := os.ReadDir(receivePath)
	if err != nil {
		return "", fmt.Errorf("Failed listing contents of %q: %w", receivePath, err)
	}

	filename := ""

	// Identify the latest received path.
	for _, a := range newFiles {
		found := false

		for _, b := range files {
			if a.Name() == b.Name() {
				found = true
				break
			}
		}

		if !found {
			filename = a.Name()
			break
		}
	}

	if filename == "" {
		return "", errors.New("Failed to determine received subvolume")
	}

	subVolPath := filepath.Join(receivePath, filename)

	// The stream is only confined to receivePath, what it left there may not be a subvolume.
	err = d.checkReceivedSubvolume(subVolPath)
	if err != nil {
		return "", err
	}

	return subVolPath, nil
}

// protectReceivedRoot resets the owner and mode of a received instance subvolume to those of a new instance.
func (d *btrfs) protectReceivedRoot(path string) error {
	f, err := os.OpenFile(path, unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("Failed opening received subvolume %q: %w", path, err)
	}

	defer logger.WarnOnError(f.Close, "Failed to close received subvolume")

	err = f.Chown(0, 0)
	if err != nil {
		return fmt.Errorf("Failed to chown received subvolume %q: %w", path, err)
	}

	err = f.Chmod(0o100)
	if err != nil {
		return fmt.Errorf("Failed to chmod received subvolume %q: %w", path, err)
	}

	return nil
}

// checkReceivedSubvolume ensures that path is a subvolume of the pool reached without following any symlink.
func (d *btrfs) checkReceivedSubvolume(path string) error {
	poolMountPath := GetPoolMountPath(d.name)

	rel, err := filepath.Rel(poolMountPath, path)
	if err != nil {
		return err
	}

	if !d.isSubvolumeBeneath(poolMountPath, rel) {
		return fmt.Errorf("Invalid received subvolume %q", path)
	}

	return nil
}
