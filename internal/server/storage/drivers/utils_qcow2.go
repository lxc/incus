package drivers

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/lxc/incus/v7/internal/linux"
	"github.com/lxc/incus/v7/internal/server/operations"
	internalUtil "github.com/lxc/incus/v7/internal/util"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/subprocess"
)

// Type of the block volume.
const (
	BlockVolumeTypeRaw   = "raw"
	BlockVolumeTypeQcow2 = "qcow2"
)

// Qcow2ConfigVolumeBase represents the base component of a Btrfs subvolume name.
const Qcow2ConfigVolumeBase = "instance"

// Bitmap represents a dirty bitmap.
type Bitmap struct {
	Name        string   `json:"name"`
	Granularity int64    `json:"granularity"`
	Flags       []string `json:"flags"`
}

// FormatData contains format specific data.
type FormatData struct {
	Bitmaps       []Bitmap `json:"bitmaps"`
	LazyRefcounts bool     `json:"lazy-refcounts"`
	ExtendedL2    bool     `json:"extended-l2"`
}

// FormatSpecific contains format dependent metadata.
type FormatSpecific struct {
	Type string     `json:"type"`
	Data FormatData `json:"data"`
}

// ImageInfo contains information about a qcow2 image.
type ImageInfo struct {
	BackingFilename string         `json:"backing-filename"`
	Format          string         `json:"format"`
	VirtualSize     int            `json:"virtual-size"`
	ClusterSize     int            `json:"cluster-size"`
	FormatSpecific  FormatSpecific `json:"format-specific"`
}

// Qcow2Create creates a qcow2-formatted image.
func Qcow2Create(path string, backingPath string, size int64) error {
	args := []string{
		"create",
		"-f",
		"qcow2",
		"-o",
		"lazy_refcounts=on",
	}

	if backingPath != "" {
		args = append(args, "-b", backingPath)
		args = append(args, "-F", "qcow2")
	}

	args = append(args, path)

	if size > 0 {
		args = append(args, fmt.Sprintf("%db", size))
	}

	_, err := subprocess.RunCommand("qemu-img", args...)
	if err != nil {
		return err
	}

	return nil
}

// Qcow2CreateOverlay creates a qcow2 image recording backingPath as its backing file without opening it,
// for use while the backing image is still being written by a running instance.
func Qcow2CreateOverlay(path string, backingPath string, size int64) error {
	_, err := subprocess.RunCommand("qemu-img", "create", "-f", "qcow2", "-o", "lazy_refcounts=on", "-u", "-b", backingPath, "-F", "qcow2", path, fmt.Sprintf("%db", size))
	if err != nil {
		return err
	}

	return nil
}

// Qcow2EnableLazyRefcounts turns on lazy refcounts on an existing qcow2 image, the image must not be in use.
func Qcow2EnableLazyRefcounts(path string) error {
	_, err := subprocess.RunCommand("qemu-img", "amend", "-f", "qcow2", "-o", "lazy_refcounts=on", path)
	if err != nil {
		return err
	}

	return nil
}

// Qcow2MeasureFullyAllocated returns the host size in bytes needed to hold a fully-allocated
// qcow2 image of the given virtual size, including the qcow2 metadata overhead.
func Qcow2MeasureFullyAllocated(virtualSizeBytes int64) (int64, error) {
	out, err := subprocess.RunCommand("qemu-img", "measure", "--output=json", "-O", "qcow2", "--size", fmt.Sprintf("%d", virtualSizeBytes))
	if err != nil {
		return 0, err
	}

	var measure struct {
		FullyAllocated int64 `json:"fully-allocated"`
	}

	err = json.Unmarshal([]byte(out), &measure)
	if err != nil {
		return 0, fmt.Errorf("Failed unmarshalling qcow2 measure output: %w", err)
	}

	return measure.FullyAllocated, nil
}

// Qcow2Resize resizes a qcow2-formatted image.
func Qcow2Resize(path string, newSize int64) error {
	args := []string{
		"resize",
		path,
		fmt.Sprintf("%db", newSize),
	}

	_, err := subprocess.RunCommand("qemu-img", args...)
	if err != nil {
		return err
	}

	return nil
}

// Qcow2Rebase changes the backing file of a qcow2 image.
func Qcow2Rebase(path string, backingPath string) error {
	_, err := subprocess.RunCommand("qemu-img", "rebase", "-u", "-b", backingPath, "-F", "qcow2", path)
	if err != nil {
		return err
	}

	return nil
}

// Qcow2CopyBitmaps copies the dirty bitmaps of a qcow2 image into another one, neither may be in use.
func Qcow2CopyBitmaps(srcPath string, dstPath string) error {
	info, err := Qcow2Info(srcPath)
	if err != nil {
		return err
	}

	for _, bitmap := range info.FormatSpecific.Data.Bitmaps {
		// A bitmap left in use can't be trusted.
		if slices.Contains(bitmap.Flags, "in-use") {
			continue
		}

		args := []string{"bitmap", "-f", "qcow2", "--add", "-g", strconv.FormatInt(bitmap.Granularity, 10)}
		if !slices.Contains(bitmap.Flags, "auto") {
			args = append(args, "--disable")
		}

		args = append(args, "--merge", bitmap.Name, "-b", srcPath, "-F", "qcow2", dstPath, bitmap.Name)

		_, err := subprocess.RunCommand("qemu-img", args...)
		if err != nil {
			return err
		}
	}

	return nil
}

// Qcow2Flatten merges the backing chain into a qcow2 image and drops the backing file reference.
func Qcow2Flatten(path string) error {
	_, err := subprocess.RunCommand("qemu-img", "rebase", "-U", "-f", "qcow2", "-b", "", path)
	if err != nil {
		return err
	}

	return nil
}

// Qcow2Commit commits changes from a qcow2 image to its immediate backing file.
func Qcow2Commit(path string) error {
	_, err := subprocess.RunCommand("qemu-img", "commit", "-f", "qcow2", path)
	if err != nil {
		return err
	}

	return nil
}

// Qcow2IsStandalone reports whether a qcow2 file refers to no external file. It parses the header
// itself rather than trusting qemu-img, which would already open an external data file.
func Qcow2IsStandalone(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}

	defer func() { _ = f.Close() }()

	// Read the fixed part of the qcow2 v3 header.
	hdr := make([]byte, 80)
	_, err = io.ReadFull(f, hdr)
	if err != nil {
		return false, err
	}

	if string(hdr[0:4]) != "QFI\xfb" {
		return false, fmt.Errorf("Not a qcow2 image: %q", path)
	}

	// A non-zero backing file offset means the image has a backing file.
	if binary.BigEndian.Uint64(hdr[8:16]) != 0 {
		return false, nil
	}

	// From version 3, incompatible feature bit 2 marks an external data file.
	version := binary.BigEndian.Uint32(hdr[4:8])
	if version >= 3 {
		incompatibleFeatures := binary.BigEndian.Uint64(hdr[72:80])
		if incompatibleFeatures&(1<<2) != 0 {
			return false, nil
		}
	}

	return true, nil
}

// RawInfo returns information about a volume read as raw. The format is forced, so that a
// tenant-crafted header in the volume's own content can't make qemu-img follow a host path.
func RawInfo(path string) (*ImageInfo, error) {
	imgJSON, err := subprocess.RunCommand("qemu-img", "info", "-U", "--output=json", "-f", "raw", path)
	if err != nil {
		return nil, err
	}

	imgInfo := ImageInfo{}

	err = json.Unmarshal([]byte(imgJSON), &imgInfo)
	if err != nil {
		return nil, fmt.Errorf("Failed unmarshalling image info %q: %w (%q)", path, err, imgJSON)
	}

	return &imgInfo, nil
}

// qcow2Format returns the format to pass to qemu-img, qcow2 only when the header carries its magic.
// Trusting qemu-img's detection would let it follow a path named by a header written into the volume.
func qcow2Format(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}

	defer func() { _ = f.Close() }()

	magic := make([]byte, 4)
	_, err = io.ReadFull(f, magic)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", err
	}

	if string(magic) == "QFI\xfb" {
		return BlockVolumeTypeQcow2, nil
	}

	return BlockVolumeTypeRaw, nil
}

// Qcow2Info returns information about a qcow2 image, or a raw one if the path isn't a qcow2 file.
func Qcow2Info(path string) (*ImageInfo, error) {
	format, err := qcow2Format(path)
	if err != nil {
		return nil, err
	}

	imgJSON, err := subprocess.RunCommand("qemu-img", "info", "-U", "--output=json", "-f", format, path)
	if err != nil {
		return nil, err
	}

	imgInfo := ImageInfo{}

	err = json.Unmarshal([]byte(imgJSON), &imgInfo)
	if err != nil {
		return nil, fmt.Errorf("Failed unmarshalling image info %q: %w (%q)", path, err, imgJSON)
	}

	return &imgInfo, nil
}

// Qcow2BackingChain returns information about the backing chain of a qcow2 image.
func Qcow2BackingChain(path string) ([]string, error) {
	result := []string{}
	format, err := qcow2Format(path)
	if err != nil {
		return nil, err
	}

	imgJSON, err := subprocess.RunCommand("qemu-img", "info", "-U", "--backing-chain", "--output=json", "-f", format, path)
	if err != nil {
		return nil, err
	}

	imgInfo := []struct {
		BackingFilename string `json:"backing-filename"`
	}{}

	err = json.Unmarshal([]byte(imgJSON), &imgInfo)
	if err != nil {
		return nil, fmt.Errorf("Failed unmarshalling image info %q: %w (%q)", path, err, imgJSON)
	}

	for _, info := range imgInfo {
		if info.BackingFilename == "" {
			break
		}

		result = append(result, info.BackingFilename)
	}

	return result, nil
}

// Qcow2MountConfigTask mounts the config filesystem volume with its snapshots and performs the task specified by the parameter.
func Qcow2MountConfigTask(vol Volume, op *operations.Operation, task func(mountPath string) error) error {
	mountPath := fmt.Sprintf("%s%s", vol.MountPath(), tmpVolSuffix)
	mountVol := NewVolume(vol.driver, vol.driver.Name(), vol.volType, vol.contentType, vol.name, vol.config, vol.poolConfig)
	mountVol.mountFullFilesystem = true
	mountVol.mountCustomPath = mountPath
	wasMounted := linux.IsMountPoint(mountPath)

	err := mountVol.MountTask(func(mountPath string, op *operations.Operation) error {
		taskErr := task(mountVol.MountPath())

		// Return task error if failed.
		if taskErr != nil {
			return taskErr
		}

		return nil
	}, op)
	if err != nil {
		return err
	}

	// MountTask delegates unmounting to UnmountVolume(), which calculates the
	// refCount based on the volume name and type. Since a volume can be mounted
	// at multiple paths, it is only unmounted when the refCount drops to zero.
	// In this case, we unmount from customPath if the mount is no longer needed.
	if !wasMounted && linux.IsMountPoint(mountPath) {
		err = TryUnmount(mountPath, 0)
		if err != nil {
			return fmt.Errorf("Failed to unmount logical volume: %w", err)
		}
	}

	// Remove temporary mount path.
	isEmpty, err := internalUtil.PathIsEmpty(mountPath)
	if err != nil {
		return err
	}

	if isEmpty {
		err := os.Remove(mountPath)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("Failed to remove '%s': %w", mountPath, err)
		}
	}

	return nil
}

// Qcow2CreateConfig creates the btrfs config filesystem associated with the QCOW2 block volume.
func Qcow2CreateConfig(vol Volume, op *operations.Operation) error {
	err := Qcow2MountConfigTask(vol, op, func(mountPath string) error {
		volPath := filepath.Join(mountPath, Qcow2ConfigVolumeBase)
		// Create the volume itself.
		_, err := subprocess.RunCommand("btrfs", "subvolume", "create", volPath)
		if err != nil {
			return err
		}

		err = syncBtrfs(mountPath)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// Qcow2CreateConfigSnapshot creates the btrfs snapshot of the config filesystem associated with the QCOW2 block volume.
func Qcow2CreateConfigSnapshot(vol Volume, snapVol Volume, op *operations.Operation) error {
	err := Qcow2MountConfigTask(vol, op, func(mountPath string) error {
		_, snapName, _ := api.GetParentAndSnapshotName(snapVol.Name())
		dstPath := filepath.Join(mountPath, fmt.Sprintf("%s-%s", Qcow2ConfigVolumeBase, snapName))
		srcPath := filepath.Join(mountPath, Qcow2ConfigVolumeBase)

		_, err := subprocess.RunCommand("btrfs", "subvolume", "snapshot", srcPath, dstPath)
		if err != nil {
			return err
		}

		err = syncBtrfs(mountPath)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// Qcow2RestoreConfigSnapshot restores the btrfs snapshot of the config filesystem associated with the QCOW2 block volume.
func Qcow2RestoreConfigSnapshot(vol Volume, snapVol Volume, op *operations.Operation) error {
	err := Qcow2MountConfigTask(vol, op, func(mountPath string) error {
		_, snapName, _ := api.GetParentAndSnapshotName(snapVol.Name())
		snapPath := fmt.Sprintf("%s-%s", Qcow2ConfigVolumeBase, snapName)

		// Delete the subvolume itself.
		_, err := subprocess.RunCommand("btrfs", "subvolume", "delete", filepath.Join(mountPath, Qcow2ConfigVolumeBase))
		if err != nil {
			return err
		}

		_, err = subprocess.RunCommand("btrfs", "subvolume", "snapshot", filepath.Join(mountPath, snapPath), filepath.Join(mountPath, Qcow2ConfigVolumeBase))
		if err != nil {
			return err
		}

		err = syncBtrfs(mountPath)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// Qcow2RenameConfigSnapshot renames the btrfs snapshot of the config filesystem associated with the QCOW2 block volume.
func Qcow2RenameConfigSnapshot(vol Volume, snapVol Volume, newName string, op *operations.Operation) error {
	err := Qcow2MountConfigTask(vol, op, func(mountPath string) error {
		_, snapName, _ := api.GetParentAndSnapshotName(snapVol.Name())
		oldPath := filepath.Join(mountPath, fmt.Sprintf("%s-%s", Qcow2ConfigVolumeBase, snapName))
		newPath := filepath.Join(mountPath, fmt.Sprintf("%s-%s", Qcow2ConfigVolumeBase, newName))

		err := os.Rename(oldPath, newPath)
		if err != nil {
			return fmt.Errorf("Failed to rename %q to %q: %w", oldPath, newPath, err)
		}

		err = syncBtrfs(mountPath)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return err
	}

	return nil
}

// Qcow2DeleteConfigSnapshot deletes the btrfs snapshot of the config filesystem associated with the QCOW2 block volume.
func Qcow2DeleteConfigSnapshot(vol Volume, snapVol Volume, op *operations.Operation) error {
	err := Qcow2MountConfigTask(vol, op, func(mountPath string) error {
		_, snapName, _ := api.GetParentAndSnapshotName(snapVol.Name())
		path := filepath.Join(mountPath, fmt.Sprintf("%s-%s", Qcow2ConfigVolumeBase, snapName))

		// Delete the subvolume itself.
		_, err := subprocess.RunCommand("btrfs", "subvolume", "delete", path)
		if err != nil {
			return err
		}

		err = syncBtrfs(mountPath)
		if err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Remove the snapshot mount path from the storage device.
	snapPath := snapVol.MountPath()
	err = os.RemoveAll(snapPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("Error removing snapshot mount path %q: %w", snapPath, err)
	}

	// Remove the parent snapshot directory if this is the last snapshot being removed.
	parentName, _, _ := api.GetParentAndSnapshotName(snapVol.name)
	err = deleteParentSnapshotDirIfEmpty(snapVol.pool, snapVol.volType, parentName)
	if err != nil {
		return err
	}

	return nil
}

func syncBtrfs(mountPath string) error {
	_, err := subprocess.RunCommand("btrfs", "filesystem", "sync", mountPath)
	if err != nil {
		return err
	}

	return nil
}

// IsQcow2Block checks whether a volume is a QCOW2 block device.
func IsQcow2Block(vol Volume) bool {
	return vol.Config()["block.type"] == BlockVolumeTypeQcow2 && vol.ContentType() == ContentTypeBlock
}

// VolumeBlockSizeBytes returns the size of a block volume, using the virtual size for QCOW2 volumes.
func VolumeBlockSizeBytes(vol Volume, diskPath string) (int64, error) {
	if IsQcow2Block(vol) {
		imgInfo, err := Qcow2Info(diskPath)
		if err != nil {
			return -1, err
		}

		return int64(imgInfo.VirtualSize), nil
	}

	return BlockDiskSizeBytes(diskPath)
}
