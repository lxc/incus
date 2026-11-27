package drivers

import (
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
	"strconv"
	"strings"
	"unsafe"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/lxc/incus/v7/internal/linux"
	"github.com/lxc/incus/v7/internal/server/migration"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/ioprogress"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/subprocess"
	"github.com/lxc/incus/v7/shared/units"
	"github.com/lxc/incus/v7/shared/util"
)

const (
	// zfsBlockVolSuffix suffix used for block content type volumes.
	zfsBlockVolSuffix = ".block"

	// zfsISOVolSuffix suffix used for iso content type volumes.
	zfsISOVolSuffix = ".iso"

	// zfsMinBlocksize is a minimum value for recordsize and volblocksize properties.
	zfsMinBlocksize = 512

	// zfsMaxBlocksize is a maximum value for recordsize and volblocksize properties.
	zfsMaxBlocksize = 16 * 1024 * 1024

	// zfsMaxVolBlocksize is a maximum value for volblocksize property.
	zfsMaxVolBlocksize = 128 * 1024
)

// zfsDatasetFromDevice returns the dataset behind a zvol device.
func zfsDatasetFromDevice(devPath string) (string, error) {
	// Open the device.
	r, err := os.OpenFile(devPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}

	defer logger.WarnOnError(r.Close, "Failed to close file")

	// Perform the BLKZNAME ioctl.
	buf := [256]byte{}
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(r.Fd()), linux.IoctlBlkZname, uintptr(unsafe.Pointer(&buf)))
	if errno != 0 {
		return "", errno
	}

	return string(bytes.Trim(buf[:], "\x00")), nil
}

// detachLoopDevices detaches the loop devices backed by zvols under the dataset or by removed zvols.
func (d *zfs) detachLoopDevices(dataset string) error {
	backingFiles, err := filepath.Glob("/sys/block/loop*/loop/backing_file")
	if err != nil {
		return err
	}

	for _, backingFile := range backingFiles {
		// The loop device may have been detached in the meantime.
		content, err := os.ReadFile(backingFile)
		if err != nil {
			continue
		}

		devPath := strings.TrimSpace(string(content))
		if !strings.HasPrefix(devPath, "/dev/zd") {
			continue
		}

		zvolDataset, err := zfsDatasetFromDevice(devPath)
		if err != nil {
			// A loop device on a removed zvol can never be used again.
			if !errors.Is(err, unix.ENXIO) && !errors.Is(err, fs.ErrNotExist) {
				continue
			}
		} else if zvolDataset != dataset && !strings.HasPrefix(zvolDataset, dataset+"/") {
			continue
		}

		loopDevPath := "/dev/" + filepath.Base(filepath.Dir(filepath.Dir(backingFile)))
		err = loopDeviceAutoDetach(loopDevPath)
		if err != nil {
			return err
		}

		d.logger.Warn("Detached stale loop device", logger.Ctx{"dev": loopDevPath, "backing": devPath, "dataset": zvolDataset})
	}

	return nil
}

func (d *zfs) dataset(vol Volume, deleted bool) string {
	name, snapName, _ := api.GetParentAndSnapshotName(vol.name)

	if vol.volType == VolumeTypeImage && vol.contentType == ContentTypeFS && d.isBlockBacked(vol) {
		name = fmt.Sprintf("%s_%s", name, vol.ConfigBlockFilesystem())
	}

	if (vol.volType == VolumeTypeVM || vol.volType == VolumeTypeImage) && vol.contentType == ContentTypeBlock {
		name = fmt.Sprintf("%s%s", name, zfsBlockVolSuffix)
	} else if vol.volType == VolumeTypeCustom && vol.contentType == ContentTypeISO {
		name = fmt.Sprintf("%s%s", name, zfsISOVolSuffix)
	}

	if snapName != "" {
		if deleted {
			name = fmt.Sprintf("%s@deleted-%s", name, uuid.New().String())
		} else {
			name = fmt.Sprintf("%s@snapshot-%s", name, snapName)
		}
	} else if deleted {
		if vol.volType != VolumeTypeImage {
			name = uuid.New().String()
		}

		return filepath.Join(d.config["zfs.pool_name"], "deleted", string(vol.volType), name)
	}

	return filepath.Join(d.config["zfs.pool_name"], string(vol.volType), name)
}

func (d *zfs) createDataset(dataset string, options ...string) error {
	args := []string{"create"}
	for _, option := range options {
		args = append(args, "-o")
		args = append(args, option)
	}

	args = append(args, dataset)

	_, err := subprocess.RunCommand("zfs", args...)
	if err != nil {
		return err
	}

	return nil
}

func (d *zfs) createVolume(dataset string, size int64, options ...string) error {
	args := []string{"create", "-s", "-V", fmt.Sprintf("%d", size)}
	for _, option := range options {
		args = append(args, "-o")
		args = append(args, option)
	}

	args = append(args, dataset)

	_, err := subprocess.RunCommand("zfs", args...)
	if err != nil {
		return err
	}

	return nil
}

func (d *zfs) datasetExists(dataset string) (bool, error) {
	out, err := subprocess.RunCommand("zfs", "get", "-H", "-o", "name", "name", dataset)
	if err != nil {
		return false, nil
	}

	return strings.TrimSpace(out) == dataset, nil
}

func (d *zfs) deleteDatasetRecursive(dataset string) error {
	// Locate the origin snapshot (if any).
	origin, err := d.getDatasetProperty(dataset, "origin")
	if err != nil {
		return err
	}

	// Delete the dataset (and any snapshots left).
	_, err = subprocess.TryRunCommand("zfs", "destroy", "-r", dataset)
	if err != nil {
		return err
	}

	// Check if the origin can now be deleted.
	if origin != "" && origin != "-" {
		if strings.HasPrefix(origin, filepath.Join(d.config["zfs.pool_name"], "deleted")) {
			// Strip the snapshot name when dealing with a deleted volume.
			dataset = strings.SplitN(origin, "@", 2)[0]
		} else if strings.Contains(origin, "@deleted-") || strings.Contains(origin, "@copy-") {
			// Handle deleted snapshots.
			dataset = origin
		} else {
			// Origin is still active.
			dataset = ""
		}

		if dataset != "" {
			// Get all clones.
			clones, err := d.getClones(dataset)
			if err != nil {
				return err
			}

			if len(clones) == 0 {
				// Delete the origin.
				err = d.deleteDatasetRecursive(dataset)
				if err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (d *zfs) getClones(dataset string) ([]string, error) {
	out, err := subprocess.RunCommand("zfs", "get", "-H", "-p", "-r", "-o", "value", "clones", dataset)
	if err != nil {
		return nil, err
	}

	clones := []string{}
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == dataset || line == "" || line == "-" {
			continue
		}

		line = strings.TrimPrefix(line, fmt.Sprintf("%s/", dataset))
		clones = append(clones, line)
	}

	return clones, nil
}

func (d *zfs) getDatasets(dataset string, types string) ([]string, error) {
	out, err := subprocess.RunCommand("zfs", "get", "-H", "-r", "-o", "name", "-t", types, "name", dataset)
	if err != nil {
		return nil, err
	}

	children := []string{}
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == dataset || line == "" {
			continue
		}

		line = strings.TrimPrefix(line, dataset)
		children = append(children, line)
	}

	return children, nil
}

// getSnapshotGUIDs returns a map of snapshot dataset name to guid for all snapshots of the dataset in a single call.
func (d *zfs) getSnapshotGUIDs(dataset string) (map[string]string, error) {
	out, err := subprocess.RunCommand("zfs", "get", "-H", "-p", "-r", "-o", "name,value", "-t", "snapshot", "guid", dataset)
	if err != nil {
		return nil, err
	}

	guids := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}

		guids[fields[0]] = fields[1]
	}

	return guids, nil
}

func (d *zfs) setDatasetProperties(dataset string, options ...string) error {
	args := []string{"set"}
	args = append(args, options...)
	args = append(args, dataset)

	_, err := subprocess.RunCommand("zfs", args...)
	if err != nil {
		return err
	}

	return nil
}

func (d *zfs) setBlocksizeFromConfig(vol Volume) error {
	size := vol.ExpandedConfig("zfs.blocksize")
	if size == "" {
		return nil
	}

	// Convert to bytes.
	sizeBytes, err := units.ParseByteSizeString(size)
	if err != nil {
		return err
	}

	return d.setBlocksize(vol, sizeBytes)
}

func (d *zfs) setBlocksize(vol Volume, size int64) error {
	if vol.contentType != ContentTypeFS {
		return nil
	}

	err := d.setDatasetProperties(d.dataset(vol, false), fmt.Sprintf("recordsize=%d", size))
	if err != nil {
		return err
	}

	return nil
}

func (d *zfs) getDatasetProperty(dataset string, key string) (string, error) {
	output, ok := d.getCachedProperty(dataset, key)
	if !ok {
		var err error

		output, err = subprocess.RunCommand("zfs", "get", "-H", "-p", "-o", "value", key, dataset)
		if err != nil {
			return "", err
		}
	}

	return strings.TrimSpace(output), nil
}

func (d *zfs) getDatasetProperties(dataset string, keys ...string) (map[string]string, error) {
	output, err := subprocess.RunCommand("zfs", "get", "-H", "-p", "-o", "property,value", strings.Join(keys, ","), dataset)
	if err != nil {
		return nil, err
	}

	props := make(map[string]string, len(keys))

	for row := range strings.SplitSeq(output, "\n") {
		prop := strings.Split(row, "\t")

		if len(prop) < 2 {
			continue
		}

		key := prop[0]
		val := prop[1]
		props[key] = val
	}

	return props, nil
}

// version returns the ZFS version based on package or kernel module version.
func (d *zfs) version() (string, error) {
	// This function is only really ever relevant on Ubuntu as the only
	// distro that ships out of sync tools and kernel modules
	out, err := subprocess.RunCommand("dpkg-query", "--showformat=${Version}", "--show", "zfsutils-linux")
	if out != "" && err == nil {
		return strings.TrimSpace(string(out)), nil
	}

	// Loaded kernel module version
	if util.PathExists("/sys/module/zfs/version") {
		out, err := os.ReadFile("/sys/module/zfs/version")
		if err == nil {
			return strings.TrimSpace(string(out)), nil
		}
	}

	// Module information version
	out, err = subprocess.RunCommand("modinfo", "-F", "version", "zfs")
	if err == nil {
		return strings.TrimSpace(string(out)), nil
	}

	return "", errors.New("Could not determine ZFS module version")
}

// initialDatasets returns the list of all expected datasets.
func (d *zfs) initialDatasets() []string {
	entries := []string{"deleted"}

	// Iterate over the listed supported volume types.
	for _, volType := range d.Info().VolumeTypes {
		entries = append(entries, BaseDirectories[volType].Paths[0])
		entries = append(entries, filepath.Join("deleted", BaseDirectories[volType].Paths[0]))
	}

	return entries
}

func (d *zfs) needsRecursion(dataset string) bool {
	// Ignore snapshots for the test.
	dataset = strings.Split(dataset, "@")[0]

	entries, err := d.getDatasets(dataset, "filesystem,volume")
	if err != nil {
		return false
	}

	if len(entries) == 0 {
		return false
	}

	return true
}

func (d *zfs) sendDataset(dataset string, parent string, volSrcArgs *migration.VolumeSourceArgs, conn io.ReadWriteCloser, tracker *ioprogress.ProgressTracker) error {
	defer logger.WarnOnError(conn.Close, "Failed to close connection")

	// Assemble zfs send command.
	args := []string{"send"}

	// Check if nesting is required.
	// We only want to use recursion (and possibly raw) mode if required as it can interfere with ZFS encryption.
	if d.needsRecursion(dataset) {
		args = append(args, "-R", "-w")
	}

	if slices.Contains(volSrcArgs.MigrationType.Features, "compress") {
		args = append(args, "-c")
		args = append(args, "-L")
	}

	if parent != "" {
		args = append(args, "-i", parent)
	}

	args = append(args, dataset)
	cmd := exec.Command("zfs", args...)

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
	output, _ := io.ReadAll(stderr)

	// Handle errors.
	err = cmd.Wait()
	if err != nil {
		return fmt.Errorf("zfs send failed: %w (%s)", err, string(output))
	}

	return nil
}

// checkReceivedDataset returns an error if the dataset's type doesn't match the content type the
// volume was declared with. The type of a received dataset comes from the stream, which the
// sender controls, as do any properties it carries. Removing the dataset is left to the
// caller's revert, so that an existing volume is never destroyed here.
func (d *zfs) checkReceivedDataset(vol Volume) error {
	// A snapshot receive lands in the holding dataset, which is what carries the type.
	dataset, _, _ := strings.Cut(d.dataset(vol, false), "@")

	expected := "filesystem"
	if IsContentBlock(vol.ContentType()) || d.isBlockBacked(vol) {
		expected = "volume"
	}

	// Read the property directly, as the cache predates the receive.
	output, err := subprocess.RunCommand("zfs", "get", "-H", "-p", "-o", "value", "type", dataset)
	if err != nil {
		return err
	}

	current := strings.TrimSpace(output)
	if current != expected {
		return fmt.Errorf("Received dataset %q is a %s, not a %s", dataset, current, expected)
	}

	return nil
}

// checkReceivedVolumeSize makes sure that a received zvol isn't larger than the volume's configured size.
func (d *zfs) checkReceivedVolumeSize(vol Volume) error {
	sizeBytes, err := units.ParseByteSizeString(vol.ConfigSize())
	if err != nil {
		return err
	}

	// Read the properties directly, as the cache predates the receive.
	dataset := d.dataset(vol, false)
	output, err := subprocess.RunCommand("zfs", "get", "-H", "-p", "-o", "value", "volsize,volblocksize", dataset)
	if err != nil {
		return err
	}

	fields := strings.Fields(output)
	if len(fields) != 2 {
		return fmt.Errorf("Failed to get the size of received dataset %q", dataset)
	}

	volSize, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return err
	}

	blockSize, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return err
	}

	if blockSize <= 0 {
		return fmt.Errorf("Invalid block size for received dataset %q", dataset)
	}

	// The source rounded the size up to its own block size.
	if volSize > RoundAbove(blockSize, sizeBytes) {
		return fmt.Errorf("Received dataset %q is larger than the volume size", dataset)
	}

	return nil
}

func (d *zfs) receiveDataset(vol Volume, r io.Reader, tracker *ioprogress.ProgressTracker) error {
	// Assemble zfs receive command.
	args := []string{"receive", "-x", "mountpoint", "-F", "-u", d.dataset(vol, false)}
	if vol.ContentType() == ContentTypeBlock || d.isBlockBacked(vol) {
		args = []string{"receive", "-F", "-u", d.dataset(vol, false)}
	}

	// Setup progress tracker.
	stdin := r
	if tracker != nil {
		stdin = &ioprogress.ProgressReader{
			Reader:  r,
			Tracker: tracker,
		}
	}

	err := subprocess.RunCommandWithFds(context.TODO(), stdin, nil, "zfs", args...)
	if err != nil {
		return err
	}

	return d.checkReceivedDataset(vol)
}

// ValidateZfsBlocksize validates blocksize property value on the pool.
func ValidateZfsBlocksize(value string) error {
	// Convert to bytes.
	sizeBytes, err := units.ParseByteSizeString(value)
	if err != nil {
		return err
	}

	if sizeBytes < zfsMinBlocksize || sizeBytes > zfsMaxBlocksize || (sizeBytes&(sizeBytes-1)) != 0 {
		return errors.New("Value should be between 512B and 16MiB, and be power of 2")
	}

	return nil
}

// ZFSDataset is the structure used to store information about a dataset.
type ZFSDataset struct {
	Name string `json:"name" yaml:"name"`
	GUID string `json:"guid" yaml:"guid"`
}

// ZFSMetaDataHeader is the meta data header about the datasets being sent/stored.
type ZFSMetaDataHeader struct {
	SnapshotDatasets []ZFSDataset `json:"snapshot_datasets" yaml:"snapshot_datasets"`
}

// validate ensures every snapshot name can only refer to a snapshot of the volume.
// It must be called on any header decoded from untrusted input (migration wire).
func (h *ZFSMetaDataHeader) validate() error {
	for _, dataset := range h.SnapshotDatasets {
		err := validateSnapshotName(dataset.Name)
		if err != nil {
			return err
		}
	}

	return nil
}

func (d *zfs) datasetHeader(vol Volume, snapshots []string) (*ZFSMetaDataHeader, error) {
	guids, err := d.getSnapshotGUIDs(d.dataset(vol, false))
	if err != nil {
		return nil, err
	}

	migrationHeader := ZFSMetaDataHeader{
		SnapshotDatasets: make([]ZFSDataset, len(snapshots)),
	}

	for i, snapName := range snapshots {
		snapVol, _ := vol.NewSnapshot(snapName)

		migrationHeader.SnapshotDatasets[i].Name = snapName
		migrationHeader.SnapshotDatasets[i].GUID = guids[d.dataset(snapVol, false)]
	}

	return &migrationHeader, nil
}

func (d *zfs) randomVolumeName(vol Volume) string {
	return fmt.Sprintf("%s_%s", vol.name, uuid.New().String())
}

func (d *zfs) delegateDataset(vol Volume, pid int) error {
	_, err := subprocess.RunCommand("zfs", "zone", fmt.Sprintf("/proc/%d/ns/user", pid), d.dataset(vol, false))
	if err != nil {
		// Detect cases where the same dataset is attached multiple times.
		if strings.Contains(err.Error(), "dataset already exists") {
			return nil
		}

		return err
	}

	return nil
}

// resetDelegatedDataset restores the host-facing properties of a delegated dataset.
func (d *zfs) resetDelegatedDataset(dataset string) error {
	// Find the datasets overriding the systemd ignore flag, skipping snapshots as the recursive inherit is very slow on them.
	out, err := subprocess.RunCommand("zfs", "get", "-H", "-r", "-t", "filesystem,volume", "-s", "local", "-o", "name", "org.openzfs.systemd:ignore", dataset)
	if err != nil {
		return err
	}

	for name := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if name == "" {
			continue
		}

		_, err = subprocess.RunCommand("zfs", "inherit", "org.openzfs.systemd:ignore", name)
		if err != nil {
			return err
		}
	}

	// Hide the dataset from the host's mount tooling before clearing zoned.
	err = d.setDatasetProperties(dataset, "canmount=noauto", "org.openzfs.systemd:ignore=on")
	if err != nil {
		return err
	}

	// The zoned flag must be cleared before the mountpoint can be changed.
	err = d.setDatasetProperties(dataset, "zoned=off")
	if err != nil {
		return err
	}

	return d.setDatasetProperties(dataset, "mountpoint=legacy")
}

// ZFSSupportsDelegation returns true if the ZFS version on the system supports user namespace delegation.
func ZFSSupportsDelegation() bool {
	return zfsDelegate
}
