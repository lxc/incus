package device

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	internalInstance "github.com/lxc/incus/v7/internal/instance"
	"github.com/lxc/incus/v7/internal/linux"
	"github.com/lxc/incus/v7/internal/rsync"
	"github.com/lxc/incus/v7/internal/server/cgroup"
	"github.com/lxc/incus/v7/internal/server/db"
	"github.com/lxc/incus/v7/internal/server/db/cluster"
	"github.com/lxc/incus/v7/internal/server/db/warningtype"
	deviceConfig "github.com/lxc/incus/v7/internal/server/device/config"
	"github.com/lxc/incus/v7/internal/server/instance"
	"github.com/lxc/incus/v7/internal/server/instance/instancetype"
	"github.com/lxc/incus/v7/internal/server/project"
	"github.com/lxc/incus/v7/internal/server/response"
	storagePools "github.com/lxc/incus/v7/internal/server/storage"
	storageDrivers "github.com/lxc/incus/v7/internal/server/storage/drivers"
	"github.com/lxc/incus/v7/internal/server/warnings"
	internalUtil "github.com/lxc/incus/v7/internal/util"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/idmap"
	"github.com/lxc/incus/v7/shared/logger"
	"github.com/lxc/incus/v7/shared/osarch"
	"github.com/lxc/incus/v7/shared/osinfo"
	"github.com/lxc/incus/v7/shared/revert"
	"github.com/lxc/incus/v7/shared/subprocess"
	"github.com/lxc/incus/v7/shared/units"
	"github.com/lxc/incus/v7/shared/util"
	"github.com/lxc/incus/v7/shared/validate"
)

var diskISOGenerateMu sync.Mutex

// Special disk "source" value used for generating a VM cloud-init config ISO.
const diskSourceCloudInit = "cloud-init:config"

// Special disk "source" value used for generating a VM agent ISO.
const diskSourceAgent = "agent:config"

// Maximum size of the config data on a VM agent ISO (size of the devices tmpfs it gets copied to).
const diskAgentConfigMaxSize = 250 * 1024 * 1024

// Special disk "source" identifier used for tmpfs mounts.
const diskSourceTmpfs = "tmpfs:"

// Special disk "source" identifier for tmpfs in overlayfs mounts.
const diskSourceTmpfsOverlay = "tmpfs-overlay:"

// DiskVirtiofsdSockMountOpt indicates the mount option prefix used to provide the virtiofsd socket path to
// the QEMU driver.
const DiskVirtiofsdSockMountOpt = "virtiofsdSock"

// DiskFileDescriptorMountPrefix indicates the mount dev path is using a file descriptor rather than a normal path.
// The Mount.DevPath field will be expected to be in the format: "fd:<fdNum>:<devPath>".
// It still includes the original dev path so that the instance driver can perform additional probing of the path
// to ascertain additional information if needed. However it will not be used to actually pass the path into the
// instance.
const DiskFileDescriptorMountPrefix = "fd"

// DiskDirectIO is used to indicate disk should use direct I/O.
const DiskDirectIO = "directio"

// DiskIOUring is used to indicate disk should use io_uring if the system supports it.
const DiskIOUring = "io_uring"

// DiskLoopBacked is used to indicate disk is backed onto a loop device.
const DiskLoopBacked = "loop"

// IsSpecialDisk checks whether the provided source is a special disk.
func IsSpecialDisk(source string) bool {
	return slices.Contains([]string{diskSourceCloudInit, diskSourceAgent, diskSourceTmpfs, diskSourceTmpfsOverlay}, source)
}

type diskBlockLimit struct {
	readBps   int64
	readIops  int64
	writeBps  int64
	writeIops int64

	readBpsBurst     int64
	readIopsBurst    int64
	readBurstLength  int64
	writeBpsBurst    int64
	writeIopsBurst   int64
	writeBurstLength int64
}

// hasReadBurst reports whether a read burst limit is set.
func (l *diskBlockLimit) hasReadBurst() bool {
	return l.readBpsBurst > 0 || l.readIopsBurst > 0
}

// hasWriteBurst reports whether a write burst limit is set.
func (l *diskBlockLimit) hasWriteBurst() bool {
	return l.writeBpsBurst > 0 || l.writeIopsBurst > 0
}

// hasBurst reports whether any burst limit is set.
func (l *diskBlockLimit) hasBurst() bool {
	return l.hasReadBurst() || l.hasWriteBurst()
}

// toDeviceLimits converts the limits to their run config representation.
func (l *diskBlockLimit) toDeviceLimits() *deviceConfig.DiskLimits {
	return &deviceConfig.DiskLimits{
		ReadBytes:  l.readBps,
		ReadIOps:   l.readIops,
		WriteBytes: l.writeBps,
		WriteIOps:  l.writeIops,

		ReadBytesBurst:   l.readBpsBurst,
		ReadIOpsBurst:    l.readIopsBurst,
		ReadBurstLength:  l.readBurstLength,
		WriteBytesBurst:  l.writeBpsBurst,
		WriteIOpsBurst:   l.writeIopsBurst,
		WriteBurstLength: l.writeBurstLength,
	}
}

// diskLimitsConfigKeys is the list of disk device config keys that make up the I/O limits.
var diskLimitsConfigKeys = []string{"limits.read", "limits.write", "limits.max"}

// diskBurstLimitsConfigKeys is the list of disk device config keys that make up the burst I/O limits.
var diskBurstLimitsConfigKeys = []string{"limits.read.burst", "limits.write.burst", "limits.max.burst", "limits.read.burst.length", "limits.write.burst.length", "limits.max.burst.length"}

// diskHasLimitsConfig reports whether any I/O limit is configured on the device.
func diskHasLimitsConfig(dev deviceConfig.Device) bool {
	for _, key := range append(diskLimitsConfigKeys, diskBurstLimitsConfigKeys...) {
		if dev[key] != "" {
			return true
		}
	}

	return false
}

// diskSourceNotFoundError error used to indicate source not found.
type diskSourceNotFoundError struct {
	msg string
	err error
}

func (e diskSourceNotFoundError) Error() string {
	return fmt.Sprintf("%s: %v", e.msg, e.err)
}

func (e diskSourceNotFoundError) Unwrap() error {
	return e.err
}

type disk struct {
	deviceCommon

	restrictedParentSourcePath string
	pool                       storagePools.Pool

	// io.bus can contain imprecise information about the actual bus being used.
	bus string

	// Reverts the dependent volume changes made by Add.
	dependentRevert func() error
}

// CanMigrate returns whether the device can be migrated to any other cluster member.
func (d *disk) CanMigrate() bool {
	// Root disk is always migratable.
	if d.config["path"] == "/" {
		return true
	}

	// Remote disks are migratable.
	if d.pool != nil && d.pool.Driver().Info().Remote {
		return true
	}

	// Virtual disks are migratable.
	if IsSpecialDisk(d.config["source"]) {
		return true
	}

	// Remaining checks only apply to custom volumes on local storage.
	if d.pool == nil || d.inst == nil {
		return false
	}

	storageProjectName, err := project.StorageVolumeProject(d.state.DB.Cluster, d.inst.Project().Name, db.StoragePoolVolumeTypeCustom)
	if err != nil {
		return false
	}

	volName, _ := internalInstance.SplitVolumeSource(d.config["source"])

	var dbVolume *db.StorageVolume
	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		dbVolume, err = d.getCustomVolume(ctx, tx, storageProjectName, volName)
		return err
	})
	if err != nil {
		return false
	}

	// Only dependent volumes and those following the instance are transferred alongside it.
	if util.IsFalseOrEmpty(d.config["dependent"]) && util.IsFalseOrEmpty(dbVolume.Config["migration.follow_instance"]) {
		return false
	}

	// Filesystem volumes can't be live migrated.
	isStateful := d.inst.Type() == instancetype.VM && util.IsTrue(d.inst.ExpandedConfig()["migration.stateful"])
	if isStateful && dbVolume.ContentType == db.StoragePoolVolumeContentTypeNameFS {
		return false
	}

	return true
}

// getCustomVolume returns the custom volume from the member hosting the instance, or else from the local member.
func (d *disk) getCustomVolume(ctx context.Context, tx *db.ClusterTx, storageProjectName string, volName string) (*db.StorageVolume, error) {
	location := ""
	if d.inst != nil {
		location = d.inst.Location()
	}

	// The instance is hosted on another member, look for the volume there first.
	if location != "" && location != d.state.ServerName && !d.pool.Driver().Info().Remote {
		volType := db.StoragePoolVolumeTypeCustom
		volumes, err := tx.GetStoragePoolVolumes(ctx, d.pool.ID(), false, db.StorageVolumeFilter{Type: &volType, Project: &storageProjectName, Name: &volName})
		if err != nil {
			return nil, err
		}

		for _, vol := range volumes {
			if vol.Location == location {
				return vol, nil
			}
		}
	}

	return tx.GetStoragePoolVolume(ctx, d.pool.ID(), storageProjectName, db.StoragePoolVolumeTypeCustom, volName, true)
}

// sourceIsCephFs returns true if the disks source config setting is a CephFS share.
func (d *disk) sourceIsCephFs() bool {
	// The source of a disk with a pool is always a volume name, whatever it looks like.
	return d.config["pool"] == "" && strings.HasPrefix(d.config["source"], "cephfs:")
}

// sourceIsCeph returns true if the disks source config setting is a Ceph RBD.
func (d *disk) sourceIsCeph() bool {
	// The source of a disk with a pool is always a volume name, whatever it looks like.
	return d.config["pool"] == "" && strings.HasPrefix(d.config["source"], "ceph:")
}

// CanHotPlug returns whether the device can be managed whilst the instance is running.
func (d *disk) CanHotPlug() bool {
	if d.config["source"] == diskSourceTmpfs || d.config["source"] == diskSourceTmpfsOverlay {
		return false
	}

	// 9p mounts cannot be hotplugged. However, with io.bus=auto, we can't know at startup time
	// if we are dealing with a 9p mount. Still, it's better to fail early. At stop time, we can
	// extract the info from the volatile key. All other disks can be hotplugged.
	if d.bus == "" || d.bus == "auto" {
		return d.volatileGet()["io.bus"] != "9p"
	}

	return d.bus != "9p"
}

// isRequired indicates whether the supplied device config requires this device to start OK.
func (d *disk) isRequired(devConfig deviceConfig.Device) bool {
	// Defaults to required.
	if util.IsTrueOrEmpty(devConfig["required"]) && util.IsFalseOrEmpty(devConfig["optional"]) {
		return true
	}

	return false
}

// isAvailable checks whether the source is currently available.
func (d *disk) isAvailable() bool {
	if d.config["pool"] == "" {
		// We only check managed volumes.
		return true
	}

	if d.config["path"] == "/" {
		// Root disks are always considered available.
		return true
	}

	// Load the pool if missing.
	var err error
	d.pool, err = storagePools.LoadByName(d.state, d.config["pool"])
	if err != nil {
		// If we can't load the pool, the volume isn't available.
		return false
	}

	// We need instance data for further checks.
	if d.inst == nil {
		return true
	}

	// Check if the volume exists.
	storageProjectName, err := project.StorageVolumeProject(d.state.DB.Cluster, d.inst.Project().Name, db.StoragePoolVolumeTypeCustom)
	if err != nil {
		return false
	}

	// Parse the volume name and path.
	volName, _ := internalInstance.SplitVolumeSource(d.config["source"])

	// GetStoragePoolVolume returns a volume with an empty Location field for remote drivers.
	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		_, err = d.getCustomVolume(ctx, tx, storageProjectName, volName)
		return err
	})
	if err != nil {
		return false
	}

	// We managed to get the entry from the database, consider it available.
	return true
}

// sourceIsLocalPath returns true if the source supplied should be considered a local path on the host.
// It returns false if the disk source is empty, a VM cloud-init config drive, or a remote ceph/cephfs path.
func (d *disk) sourceIsLocalPath(source string) bool {
	if source == "" {
		return false
	}

	if source == diskSourceCloudInit {
		return false
	}

	if source == diskSourceAgent {
		return false
	}

	if source == diskSourceTmpfs || source == diskSourceTmpfsOverlay {
		return false
	}

	if d.sourceIsCeph() || d.sourceIsCephFs() {
		return false
	}

	return true
}

// validateConfig checks the supplied config for correctness.
func (d *disk) validateConfig(instConf instance.ConfigReader, partialValidation bool) error {
	if !instanceSupported(instConf.Type(), instancetype.Container, instancetype.VM) {
		return ErrUnsupportedDevType
	}

	// Supported propagation types.
	// If an empty value is supplied the default behavior is to assume "private" mode.
	// These come from https://www.kernel.org/doc/Documentation/filesystems/sharedsubtree.txt
	propagationTypes := []string{"", "private", "shared", "slave", "unbindable", "rshared", "rslave", "runbindable", "rprivate"}
	validatePropagation := func(input string) error {
		if !slices.Contains(propagationTypes, d.config["bind"]) {
			return fmt.Errorf("Invalid propagation value. Must be one of: %s", strings.Join(propagationTypes, ", "))
		}

		return nil
	}

	rules := map[string]func(string) error{
		// gendoc:generate(entity=devices, group=disk, key=required)
		//
		// ---
		//  type: bool
		//  default: `true`
		//  required: no
		//  shortdesc: Controls whether to fail if the source doesn't exist
		"required": validate.Optional(validate.IsBool),
		"optional": validate.Optional(validate.IsBool), // "optional" is deprecated, replaced by "required".

		// gendoc:generate(entity=devices, group=disk, key=readonly)
		//
		// ---
		//  type: bool
		//  default: `false`
		//  required: no
		//  shortdesc: Controls whether to make the mount read-only
		"readonly": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=devices, group=disk, key=recursive)
		//
		// ---
		//  type: bool
		//  default: `false`
		//  required: no
		//  shortdesc: Controls whether to recursively mount the source path
		"recursive": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=devices, group=disk, key=shift)
		//
		// ---
		//  type: bool
		//  default: `false`
		//  required: no
		//  shortdesc: Sets up a shifting overlay to translate the source UID/GID to match the instance (only for containers)
		"shift": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=devices, group=disk, key=source)
		//
		// ---
		//  type: string
		//  required: yes
		//  shortdesc: Source of a file system or block device (see {ref}`devices-disk-types` for details)
		"source": validate.IsAny,

		// gendoc:generate(entity=devices, group=disk, key=limits.read)
		//
		// ---
		//  type: string
		//  required: no
		//  shortdesc: I/O limit in byte/s (various suffixes supported, see {ref}`instances-limit-units`) and/or in IOPS (must be suffixed with `iops`), comma separated when specifying both - see also {ref}`storage-configure-IO`
		"limits.read": validate.IsAny,

		// gendoc:generate(entity=devices, group=disk, key=limits.write)
		//
		// ---
		//  type: string
		//  required: no
		//  shortdesc: I/O limit in byte/s (various suffixes supported, see {ref}`instances-limit-units`) and/or in IOPS (must be suffixed with `iops`), comma separated when specifying both - see also {ref}`storage-configure-IO`
		"limits.write": validate.IsAny,

		// gendoc:generate(entity=devices, group=disk, key=limits.max)
		//
		// ---
		//  type: string
		//  required: no
		//  shortdesc: I/O limit in byte/s and/or IOPS for both read and write (same as setting both `limits.read` and `limits.write`)
		"limits.max": validate.IsAny,

		// gendoc:generate(entity=devices, group=disk, key=limits.read.burst)
		//
		// ---
		//  type: string
		//  required: no
		//  shortdesc: I/O limit in byte/s and/or IOPS that reads may burst up to for `limits.read.burst.length` (only for virtual machines) - see also {ref}`storage-configure-IO`
		"limits.read.burst": validate.IsAny,

		// gendoc:generate(entity=devices, group=disk, key=limits.write.burst)
		//
		// ---
		//  type: string
		//  required: no
		//  shortdesc: I/O limit in byte/s and/or IOPS that writes may burst up to for `limits.write.burst.length` (only for virtual machines) - see also {ref}`storage-configure-IO`
		"limits.write.burst": validate.IsAny,

		// gendoc:generate(entity=devices, group=disk, key=limits.max.burst)
		//
		// ---
		//  type: string
		//  required: no
		//  shortdesc: I/O limit in byte/s and/or IOPS that both reads and writes may burst up to (same as setting both `limits.read.burst` and `limits.write.burst`)
		"limits.max.burst": validate.IsAny,

		// gendoc:generate(entity=devices, group=disk, key=limits.read.burst.length)
		//
		// ---
		//  type: string
		//  default: `1s`
		//  required: no
		//  shortdesc: How long `limits.read.burst` may be sustained for before falling back to the sustained limit
		"limits.read.burst.length": validate.Optional(validate.IsMinimumDuration(time.Second)),

		// gendoc:generate(entity=devices, group=disk, key=limits.write.burst.length)
		//
		// ---
		//  type: string
		//  default: `1s`
		//  required: no
		//  shortdesc: How long `limits.write.burst` may be sustained for before falling back to the sustained limit
		"limits.write.burst.length": validate.Optional(validate.IsMinimumDuration(time.Second)),

		// gendoc:generate(entity=devices, group=disk, key=limits.max.burst.length)
		//
		// ---
		//  type: string
		//  default: `1s`
		//  required: no
		//  shortdesc: How long the burst limits may be sustained for (same as setting both `limits.read.burst.length` and `limits.write.burst.length`)
		"limits.max.burst.length": validate.Optional(validate.IsMinimumDuration(time.Second)),

		// gendoc:generate(entity=devices, group=disk, key=size)
		//
		// ---
		//  type: string
		//  required: no
		//  shortdesc: Disk size in bytes (various suffixes supported, see {ref}`instances-limit-units`) - only supported for the `rootfs` (`/`)
		"size": validate.Optional(validate.IsSize),

		// gendoc:generate(entity=devices, group=disk, key=size.state)
		//
		// ---
		//  type: string
		//  required: no
		//  shortdesc: Same as `size`, but applies to the file-system volume used for saving runtime state in VMs
		"size.state": validate.Optional(validate.IsSize),

		// gendoc:generate(entity=devices, group=disk, key=pool)
		//
		// ---
		//  type: string
		//  required: no
		//  shortdesc: The storage pool to which the disk device belongs (only applicable for storage volumes managed by Incus)
		"pool": validate.IsAny,

		// gendoc:generate(entity=devices, group=disk, key=propagation)
		//
		// ---
		//  type: string
		//  required: no
		//  shortdesc: Controls how a bind-mount is shared between the instance and the host (can be one of `private`, the default, or `shared`, `slave`, `unbindable`,  `rshared`, `rslave`, `runbindable`,  `rprivate`; see the Linux Kernel [shared subtree](https://www.kernel.org/doc/Documentation/filesystems/sharedsubtree.txt) documentation for a full explanation)
		"propagation": validatePropagation,

		// gendoc:generate(entity=devices, group=disk, key=raw.mount.options)
		//
		// ---
		//  type: string
		//  required: no
		//  shortdesc: File system specific mount options
		"raw.mount.options": validate.IsAny,

		// gendoc:generate(entity=devices, group=disk, key=ceph.cluster_name)
		//
		// ---
		//  type: string
		//  default: `ceph`
		//  required: no
		//  shortdesc: The cluster name of the Ceph cluster (required for Ceph or CephFS sources)
		"ceph.cluster_name": validate.IsAny,

		// gendoc:generate(entity=devices, group=disk, key=ceph.user_name)
		//
		// ---
		//  type: string
		//  default: `admin`
		//  required: no
		//  shortdesc: The user name of the Ceph cluster (required for Ceph or CephFS sources)
		"ceph.user_name": validate.IsAny,

		// gendoc:generate(entity=devices, group=disk, key=boot.priority)
		//
		// ---
		//  type: string
		//  default: `0`
		//  required: no
		//  shortdesc: Boot priority for VMs (higher value boots first), `skip` to skip
		"boot.priority": validate.Optional(validate.Or(validate.IsUint32, validate.IsOneOf("skip"))),

		// gendoc:generate(entity=devices, group=disk, key=path)
		// This controls which path inside the instance the disk should be mounted on.
		//
		// With containers, this option supports mounting file system disk devices, and paths and single files within them.
		//
		// With VMs, this option supports mounting file system disk devices and paths within them. Mounting single files is not supported.
		//
		// The path is required for file system disks (`/` identifies the root disk). It cannot be set for block or ISO disks attached to VMs.
		// ---
		//  type: string
		//  required: for file system disks
		//  shortdesc: Path inside the instance where the disk will be mounted (only for file system disk devices)
		"path": validateInstancePath,

		// gendoc:generate(entity=devices, group=disk, key=io.cache)
		// This controls the caching mode used for the disk device.
		//
		// For block devices (disks), this is one of:
		// - `none` (default)
		// - `writeback`
		// - `unsafe`
		//
		// For file systems (shared directories or custom volumes), this is one of:
		// - `none` (default)
		// - `metadata`
		// - `unsafe`
		// ---
		//  type: string
		//  default: `none`
		//  required: no
		//  shortdesc: Only for VMs: Override the caching mode for the device
		"io.cache": validate.Optional(validate.IsOneOf("none", "metadata", "writeback", "unsafe")),

		// gendoc:generate(entity=devices, group=disk, key=io.bus)
		// This controls what bus a disk device should be attached to.
		//
		// For block devices (disks), this is one of:
		// - `nvme`
		// - `virtio-blk`
		// - `virtio-scsi` (default)
		// - `usb`
		//
		// For file systems (shared directories or custom volumes), this is one of:
		// - `9p`
		// - `auto` (default) (`virtiofs` if possible, else `9p`)
		// - `virtiofs`
		//
		// `9p` doesn't support hotplugging and `virtiofs` doesn't support live migration. `auto` tries
		// to use `virtiofs` if possible (`migration.stateful` not set to `true` and host support for
		// `virtiofsd`) and falls back to `9p` otherwise.
		// ---
		//  type: string
		//  default: `virtio-scsi` for block, `auto` for file system
		//  required: no
		//  shortdesc: Only for VMs: Override the bus for the device
		"io.bus": validate.Optional(validate.IsOneOf("nvme", "virtio-blk", "virtio-scsi", "auto", "9p", "virtiofs", "usb")),

		// gendoc:generate(entity=devices, group=disk, key=attached)
		//
		// ---
		//  type: bool
		//  default: `true`
		//  required: no
		//  shortdesc: Only for VMs: Whether the disk is attached or ejected (only for custom ISO volumes)
		"attached": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=devices, group=disk, key=dependent)
		// A dependent disk ties a custom storage volume to the instance.
		// The volume is snapshotted, restored, copied, moved, exported and deleted together with the instance.
		//
		// A dependent volume cannot be attached to another instance or snapshotted on its own.
		// It cannot use `security.shared` or any `snapshots.*` option.
		//
		// When a volume is attached as dependent, a snapshot of it is created for each existing snapshot of the instance.
		// Those snapshots hold the volume as it was when attached, which is what restoring them brings back.
		// A volume that already has snapshots can only be made dependent if they match those of the instance.
		//
		// When the instance moves to another cluster member, dependent volumes on shared storage are taken over rather than transferred.
		// Live migration is not supported with dependent file system volumes.
		// ---
		//  type: bool
		//  default: `false`
		//  required: no
		//  shortdesc: Specifies if the disk is instance dependent
		"dependent": validate.Optional(validate.IsBool),

		// gendoc:generate(entity=devices, group=disk, key=wwn)
		//
		// ---
		//  type: string
		//  default: ``
		//  required: no
		//  shortdesc: Only for VMs: Set the disk World Wide Name (only supported on `virtio-scsi` bus)
		"wwn": validate.Optional(validate.IsWWN),
	}

	err := d.config.Validate(rules)
	if err != nil {
		return err
	}

	if instConf.Type() == instancetype.Container && d.config["io.bus"] != "" {
		return errors.New("IO bus configuration cannot be applied to containers")
	}

	if instConf.Type() == instancetype.Container && d.config["io.cache"] != "" {
		return errors.New("IO cache configuration cannot be applied to containers")
	}

	if instConf.Type() == instancetype.Container && d.config["wwn"] != "" {
		return errors.New("WWN cannot be applied to containers")
	}

	if d.config["wwn"] != "" && !slices.Contains([]string{"", "virtio-scsi"}, d.config["io.bus"]) {
		return errors.New("WWN can only be set on virtio-scsi disks")
	}

	if instConf.Type() == instancetype.Container {
		for _, key := range diskBurstLimitsConfigKeys {
			if d.config[key] != "" {
				return errors.New("Burst I/O limits cannot be applied to containers")
			}
		}
	}

	err = diskValidateBurstLimits(d.config)
	if err != nil {
		return err
	}

	if d.config["required"] != "" && d.config["optional"] != "" {
		return errors.New(`Cannot use both "required" and deprecated "optional" properties at the same time`)
	}

	if d.config["source"] == "" && d.config["path"] != "/" {
		return errors.New(`Disk entry is missing the required "source" or "path" property`)
	}

	if d.config["path"] == "/" && d.config["source"] != "" {
		return errors.New(`Root disk entry may not have a "source" property set`)
	}

	if d.config["path"] == "/" && d.config["pool"] == "" {
		return errors.New(`Root disk entry must have a "pool" property set`)
	}

	if d.config["pool"] != "" && IsSpecialDisk(d.config["source"]) {
		return fmt.Errorf(`Disk entry with source %q cannot have a "pool" property set`, d.config["source"])
	}

	if d.config["size"] != "" && d.config["path"] != "/" && d.config["source"] != diskSourceTmpfs && d.config["source"] != diskSourceTmpfsOverlay {
		return errors.New("Only root or tmpfs disks can have a size quota")
	}

	if d.config["size.state"] != "" && d.config["path"] != "/" {
		return errors.New("Only the root disk may have a migration size quota")
	}

	if d.config["recursive"] != "" && (d.config["path"] == "/" || !internalUtil.IsDir(d.config["source"])) {
		return errors.New("The recursive option is only supported for additional bind-mounted paths")
	}

	if util.IsTrue(d.config["recursive"]) && util.IsTrue(d.config["readonly"]) {
		return errors.New("Recursive read-only bind-mounts aren't currently supported by the kernel")
	}

	// Check ceph options are only used when ceph or cephfs type source is specified.
	if !d.sourceIsCeph() && !d.sourceIsCephFs() && (d.config["ceph.cluster_name"] != "" || d.config["ceph.user_name"] != "") {
		return fmt.Errorf("Invalid options ceph.cluster_name/ceph.user_name for source %q", d.config["source"])
	}

	// A VM disk path ends up in a quoted qemu.conf value, which has no escaping.
	if d.inst != nil && d.inst.Type() == instancetype.VM && strings.ContainsAny(d.config["path"], "\"\r\n") {
		return errors.New(`Disk "path" may not contain quotes or line breaks`)
	}

	// An external ceph or cephfs source must name a <pool>/<volume> or <fs>/<path>, so a start can't index past a missing slash.
	if d.sourceIsCeph() || d.sourceIsCephFs() {
		_, cephSource, _ := strings.Cut(d.config["source"], ":")
		if !strings.Contains(cephSource, "/") {
			return fmt.Errorf("Invalid ceph or cephfs source %q, expected <name>/<path>", d.config["source"])
		}
	}

	if (d.config["source"] == diskSourceTmpfs || d.config["source"] == diskSourceTmpfsOverlay) && d.config["path"] == "" {
		return errors.New(`Missing mount "path" setting`)
	}

	// Check no other devices also have the same path as us. Use LocalDevices for this check so
	// that we can check before the config is expanded or when a profile is being checked.
	// Don't take into account the device names, only count active devices that point to the
	// same path, so that if merged profiles share the same the path and then one is removed
	// this can still be cleanly removed.
	pathCount := 0
	for _, devConfig := range instConf.LocalDevices() {
		if devConfig["type"] == "disk" && d.config["path"] != "" && devConfig["path"] == d.config["path"] {
			pathCount++
			if pathCount > 1 {
				return fmt.Errorf("More than one disk device uses the same path %q", d.config["path"])
			}
		}
	}

	srcPathIsLocal := d.config["pool"] == "" && d.sourceIsLocalPath(d.config["source"])
	srcPathIsAbs := filepath.IsAbs(d.config["source"])

	if srcPathIsLocal && !srcPathIsAbs {
		return errors.New("Source path must be absolute for local sources")
	}

	// Check that external disk source path exists. External disk sources have a non-empty "source" property
	// that contains the path of the external source, and do not have a "pool" property. We only check the
	// source path exists when the disk device is required, is not an external ceph/cephfs source and is not a
	// VM cloud-init drive. We only check this when an instance is loaded to avoid validating snapshot configs
	// that may contain older config that no longer exists which can prevent migrations.
	if d.inst != nil && srcPathIsLocal && d.isRequired(d.config) && !util.PathExists(d.config["source"]) {
		return fmt.Errorf("Missing source path %q for disk %q", d.config["source"], d.name)
	}

	if d.config["initial.copy"] != "" && d.config["pool"] == "" {
		return errors.New(`The "initial.copy" property can only be used with custom storage volumes`)
	}

	// Whether the custom volume follows the instance across cluster members.
	followsInstance := false

	if d.config["pool"] != "" {
		if d.config["shift"] != "" {
			return errors.New(`The "shift" property cannot be used with custom storage volumes (set "security.shifted=true" on the volume instead)`)
		}

		if srcPathIsAbs {
			return errors.New("Storage volumes cannot be specified as absolute paths")
		}

		var dbVolume *db.StorageVolume
		var storageProjectName string

		if !partialValidation && d.inst != nil && !d.inst.IsSnapshot() && d.config["source"] != "" && d.config["path"] != "/" && (d.isRequired(d.config) || d.isAvailable()) {
			d.pool, err = storagePools.LoadByName(d.state, d.config["pool"])
			if err != nil {
				return fmt.Errorf("Failed to get storage pool %q: %w", d.config["pool"], err)
			}

			// Derive the effective storage project name from the instance config's project.
			storageProjectName, err = project.StorageVolumeProject(d.state.DB.Cluster, instConf.Project().Name, db.StoragePoolVolumeTypeCustom)
			if err != nil {
				return err
			}

			// Parse the volume name and path.
			volName, _ := internalInstance.SplitVolumeSource(d.config["source"])

			// GetStoragePoolVolume returns a volume with an empty Location field for remote drivers.
			err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				dbVolume, err = d.getCustomVolume(ctx, tx, storageProjectName, volName)
				return err
			})
			if err != nil {
				return fmt.Errorf("Failed loading custom volume: %w", err)
			}

			// Volumes holding the daemon's own data can't be attached.
			if storageProjectName == api.ProjectDefaultName {
				frag, err := storagePools.VolumeUsedByDaemon(d.state, d.pool.Name(), volName)
				if err != nil {
					return err
				}

				if frag != "" {
					return errors.New("Volumes used by Incus itself cannot be attached")
				}
			}

			// Check that block volumes are *only* attached to VM instances.
			contentType, err := storagePools.VolumeContentTypeNameToContentType(dbVolume.ContentType)
			if err != nil {
				return err
			}

			// Check that the dependent disk is attached to exactly one instance, including when claimed here.
			if util.IsTrue(dbVolume.Config["dependent"]) || util.IsTrue(d.config["dependent"]) {
				count, err := d.getAttachedInstanceCount(storageProjectName, dbVolume)
				if err != nil {
					return err
				}

				if count > 0 {
					return errors.New("Cannot add dependent custom storage block volume to more than one instance")
				}
			}

			// Check that a volume following its instance is attached to exactly one virtual machine.
			if util.IsTrue(dbVolume.Config["migration.follow_instance"]) {
				if instConf.Type() != instancetype.VM {
					return errors.New("Custom storage volumes with migration.follow_instance can only be attached to virtual machines")
				}

				count, err := d.getAttachedInstanceCount(storageProjectName, dbVolume)
				if err != nil {
					return err
				}

				if count > 0 {
					return errors.New("Cannot add custom storage volume with migration.follow_instance to more than one instance")
				}

				followsInstance = true
			}

			// Check that only shared custom storage block volume are added to profiles, or multiple instances.
			if util.IsFalseOrEmpty(dbVolume.Config["security.shared"]) && contentType == db.StoragePoolVolumeContentTypeBlock {
				if instConf.Type() == instancetype.Any {
					return errors.New("Cannot add un-shared custom storage block volume to profile")
				}

				count, err := d.getAttachedInstanceCount(storageProjectName, dbVolume)
				if err != nil {
					return err
				}

				if count > 0 {
					return errors.New("Cannot add un-shared custom storage block volume to more than one instance")
				}
			}
		}

		// Only perform expensive instance pool volume checks when not validating a profile and after
		// device expansion has occurred (to avoid doing it twice during instance load).
		if d.inst != nil && !d.inst.IsSnapshot() && len(instConf.ExpandedDevices()) > 0 {
			if d.pool == nil {
				d.pool, err = storagePools.LoadByName(d.state, d.config["pool"])
				if err != nil {
					return fmt.Errorf("Failed to get storage pool %q: %w", d.config["pool"], err)
				}
			}

			if d.pool.Status() == "Pending" {
				return fmt.Errorf("Pool %q is pending", d.config["pool"])
			}

			// Custom volume validation.
			if !partialValidation && d.config["source"] != "" && d.config["path"] != "/" && (d.isRequired(d.config) || d.isAvailable()) {
				if storageProjectName == "" {
					// Derive the effective storage project name from the instance config's project.
					storageProjectName, err = project.StorageVolumeProject(d.state.DB.Cluster, instConf.Project().Name, db.StoragePoolVolumeTypeCustom)
					if err != nil {
						return err
					}
				}

				// Parse the volume name and path.
				volName, volPath := internalInstance.SplitVolumeSource(d.config["source"])

				if dbVolume == nil {
					// GetStoragePoolVolume returns a volume with an empty Location field for remote drivers.
					err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
						dbVolume, err = d.getCustomVolume(ctx, tx, storageProjectName, volName)
						return err
					})
					if err != nil {
						return fmt.Errorf("Failed loading custom volume: %w", err)
					}
				}

				// Check storage volume is available to mount on this cluster member.
				remoteInstance, err := storagePools.VolumeUsedByExclusiveRemoteInstancesWithProfiles(d.state, d.config["pool"], storageProjectName, &dbVolume.StorageVolume)
				if err != nil {
					return fmt.Errorf("Failed checking if custom volume is exclusively attached to another instance: %w", err)
				}

				if dbVolume.ContentType != db.StoragePoolVolumeContentTypeNameISO && remoteInstance != nil && remoteInstance.ID != instConf.ID() {
					return errors.New("Custom volume is already attached to an instance on a different node")
				}

				// Check that block volumes are *only* attached to VM instances.
				contentType, err := storagePools.VolumeContentTypeNameToContentType(dbVolume.ContentType)
				if err != nil {
					return err
				}

				if d.config["attached"] != "" {
					if instConf.Type() == instancetype.Container {
						return errors.New("Attached configuration cannot be applied to containers")
					} else if instConf.Type() == instancetype.Any {
						return errors.New("Attached configuration cannot be applied to profiles")
					} else if contentType != db.StoragePoolVolumeContentTypeISO {
						return errors.New("Attached configuration can only be applied to ISO volumes")
					}
				}

				if contentType == db.StoragePoolVolumeContentTypeBlock {
					if instConf.Type() == instancetype.Container {
						return errors.New("Custom block volumes cannot be used on containers")
					}

					if d.config["path"] != "" {
						return errors.New("Custom block volumes cannot have a path defined")
					}

					if volPath != "" {
						return errors.New("Custom block volume snapshots cannot be used directly")
					}
				} else if contentType == db.StoragePoolVolumeContentTypeISO {
					if instConf.Type() == instancetype.Container {
						return errors.New("Custom ISO volumes cannot be used on containers")
					}

					if d.config["path"] != "" {
						return errors.New("Custom ISO volumes cannot have a path defined")
					}
				} else if d.config["path"] == "" {
					return errors.New("Custom filesystem volumes require a path to be defined")
				}

				if util.IsTrue(d.config["dependent"]) {
					err = storageDrivers.ValidateDependentConfigKey(dbVolume.Config)
					if err != nil {
						return err
					}
				}
			}

			// Extract initial configuration from the profile and validate them against appropriate
			// storage driver. Initial configuration is applicable to root disk devices and to non-root
			// custom volume disks (where initial.uid/gid/mode are used when auto-creating sub-directories).
			initialConfig := make(map[string]string)
			for k, v := range d.config {
				// gendoc:generate(entity=devices, group=disk, key=initial.*)
				//
				// For root disk devices, this is used to override the storage pool's default volume
				// configuration when creating the instance's root volume.
				//
				// For custom volumes, only `initial.uid`, `initial.gid`, `initial.mode` and
				// `initial.copy` are accepted. The first three are used when auto-creating
				// sub-directories inside the custom volume (when the `source` includes a sub-path
				// that doesn't exist). `initial.copy` copies the container's existing content at
				// `path` into the volume the first time it's used, if the volume is empty.
				//
				// `initial.uid`, `initial.gid` and `initial.mode` are also used to set the ownership
				// and mode of the file system when the `source` is `tmpfs:` or `tmpfs-overlay:`.
				// ---
				//  type: string
				//  required: no
				//  shortdesc: Initial volume configuration for instance root disk devices
				prefix, newKey, found := strings.Cut(k, "initial.")
				if found && prefix == "" {
					initialConfig[newKey] = v
				}
			}

			if len(initialConfig) > 0 {
				if !internalInstance.IsRootDiskDevice(d.config) {
					// For non-root disks, only allow initial.uid/gid/mode (used for auto-creating
					// missing sub-directories on custom volumes) and initial.copy.
					for k := range initialConfig {
						if k != "uid" && k != "gid" && k != "mode" && k != "copy" {
							return fmt.Errorf("Non-root disk device only supports initial.uid, initial.gid, initial.mode and initial.copy configuration, not %q", "initial."+k)
						}
					}

					if initialConfig["copy"] != "" {
						err := validate.IsBool(initialConfig["copy"])
						if err != nil {
							return fmt.Errorf(`Invalid "initial.copy" value: %w`, err)
						}

						if instConf.Type() == instancetype.VM {
							return errors.New(`The "initial.copy" property is only supported on containers`)
						}
					}
				} else {
					volumeType, err := storagePools.InstanceTypeToVolumeType(d.inst.Type())
					if err != nil {
						return err
					}

					// Create temporary volume definition.
					vol := storageDrivers.NewVolume(
						d.pool.Driver(),
						d.pool.Name(),
						volumeType,
						storagePools.InstanceContentType(d.inst),
						d.name,
						initialConfig,
						d.pool.Driver().Config(),
					)

					err = d.pool.Driver().ValidateVolume(vol, true)
					if err != nil {
						return fmt.Errorf("Invalid initial device configuration: %v", err)
					}
				}
			}
		}
	}

	// Restrict disks allowed when live-migratable.
	if instConf.Type() == instancetype.VM && util.IsTrue(instConf.ExpandedConfig()["migration.stateful"]) {
		if d.config["pool"] == "" && !slices.Contains([]string{diskSourceCloudInit, diskSourceAgent}, d.config["source"]) {
			return errors.New("Only Incus-managed disks are allowed with migration.stateful=true")
		}

		switch d.config["io.bus"] {
		case "virtiofs":
			return errors.New("Virtiofs mounts aren't supported with migration.stateful=true")
		}

		if d.config["path"] != "/" && d.pool != nil && !d.pool.Driver().Info().Remote && util.IsFalseOrEmpty(d.config["dependent"]) && !followsInstance {
			return errors.New("Only additional disks coming from a shared storage pool are supported with migration.stateful=true")
		}
	}

	d.bus = d.config["io.bus"]
	return nil
}

// getDevicePath returns the absolute path on the host for this instance and supplied device config.
func (d *disk) getDevicePath(devName string, devConfig deviceConfig.Device) string {
	relativeDestPath := strings.TrimPrefix(devConfig["path"], "/")
	devPath := linux.PathNameEncode(deviceJoinPath("disk", devName, relativeDestPath))
	return filepath.Join(d.inst.DevicesPath(), devPath)
}

// validateEnvironmentSourcePath checks the source path property is valid and allowed by project.
func (d *disk) validateEnvironmentSourcePath() error {
	srcPathIsLocal := d.config["pool"] == "" && d.sourceIsLocalPath(d.config["source"])
	if !srcPathIsLocal {
		return nil
	}

	sourceHostPath := d.config["source"]

	// Check local external disk source path exists, but don't follow symlinks here (as we let openat2 do that
	// safely later).
	_, err := os.Lstat(sourceHostPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return diskSourceNotFoundError{msg: fmt.Sprintf("Missing source path %q", d.config["source"])}
		}

		return fmt.Errorf("Failed accessing source path %q for disk %q: %w", sourceHostPath, d.name, err)
	}

	// If restricted disk paths are in force, check the source is allowed and record its allowed parent for device start.
	instProject := d.inst.Project()
	if util.IsTrue(instProject.Config["restricted"]) && instProject.Config["restricted.devices.disk.paths"] != "" {
		allowed, restrictedParentSourcePath := project.CheckRestrictedDevicesDiskPaths(instProject.Config, d.config["source"])
		if !allowed {
			return fmt.Errorf("Disk source path %q not allowed by project for disk %q", d.config["source"], d.name)
		}

		if util.IsTrue(d.config["shift"]) {
			return errors.New(`The "shift" property cannot be used with a restricted source path`)
		}

		d.restrictedParentSourcePath = restrictedParentSourcePath
	}

	return nil
}

// validateEnvironment checks the runtime environment for correctness.
func (d *disk) validateEnvironment() error {
	if d.inst.Type() != instancetype.VM && slices.Contains([]string{diskSourceCloudInit, diskSourceAgent}, d.config["source"]) {
		return fmt.Errorf("disks with source=%s are only supported by virtual machines", d.config["source"])
	}

	if d.inst.Type() != instancetype.Container && slices.Contains([]string{diskSourceTmpfs, diskSourceTmpfsOverlay}, d.config["source"]) {
		return fmt.Errorf("disks with source=%s are only supported by containers", d.config["source"])
	}

	err := d.validateEnvironmentSourcePath()
	if err != nil {
		return err
	}

	return nil
}

// UpdatableFields returns a list of fields that can be updated without triggering a device remove & add.
func (d *disk) UpdatableFields(oldDevice Type) []string {
	// Check old and new device types match.
	_, match := oldDevice.(*disk)
	if !match {
		return []string{}
	}

	return []string{"limits.max", "limits.read", "limits.write", "limits.max.burst", "limits.read.burst", "limits.write.burst", "limits.read.burst.length", "limits.write.burst.length", "limits.max.burst.length", "size", "size.state", "dependent", "boot.priority"}
}

// Register calls mount for the disk volume (which should already be mounted) to reinitialize the reference counter
// for volumes attached to running instances on daemon restart.
func (d *disk) Register() error {
	d.logger.Debug("Initialising mounted disk ref counter")

	if d.config["path"] == "/" {
		// Load the pool.
		pool, err := storagePools.LoadByInstance(d.state, d.inst)
		if err != nil {
			return err
		}

		// Try to mount the volume that should already be mounted to reinitialize the ref counter.
		_, err = pool.MountInstance(d.inst, nil)
		if err != nil {
			return err
		}
	} else if d.config["path"] != "/" && d.config["source"] != "" && d.config["pool"] != "" {
		storageProjectName, err := project.StorageVolumeProject(d.state.DB.Cluster, d.inst.Project().Name, db.StoragePoolVolumeTypeCustom)
		if err != nil {
			return err
		}

		// Load the pool.
		pool, err := storagePools.LoadByName(d.state, d.config["pool"])
		if err != nil {
			return fmt.Errorf("Failed to get storage pool %q: %w", d.config["pool"], err)
		}

		// Parse the volume name and path.
		volName, _ := internalInstance.SplitVolumeSource(d.config["source"])

		// Try to mount the volume that should already be mounted to reinitialize the ref counter.
		_, err = pool.MountCustomVolume(storageProjectName, volName, nil)
		if err != nil {
			return err
		}
	}

	return nil
}

// Add performs any setup when a device is added to an instance.
// It is called irrespective of whether the instance is running or not.
func (d *disk) Add() error {
	if d.config["pool"] != "" && d.config["source"] != "" {
		// During migration, the storage volume may not be present at this moment,
		// so do not raise an error.
		cleanup, err := d.updateDependentConfig()
		if err != nil && !response.IsNotFoundError(err) {
			return err
		}

		d.dependentRevert = cleanup
	}

	return nil
}

// PreStartCheck checks the storage pool is available (if relevant).
func (d *disk) PreStartCheck() error {
	// volatile.<disk>.io.bus needs to be reset so that we aren't reading the previous one.
	err := d.volatileSet(map[string]string{"io.bus": ""})
	if err != nil {
		return err
	}

	// Non-pool disks are not relevant for checking pool availability.
	if d.pool == nil {
		return nil
	}

	// Custom volume disks that are not required don't need to be checked as if the pool is
	// not available we should still start the instance.
	if d.config["path"] != "/" && !d.isRequired(d.config) {
		return nil
	}

	// If disk is required and storage pool is not available, don't try and start instance.
	if d.pool.LocalStatus() == api.StoragePoolStatusUnvailable {
		return api.StatusErrorf(http.StatusServiceUnavailable, "Storage pool %q unavailable on this server", d.pool.Name())
	}

	return nil
}

// Start is run when the device is added to the instance.
func (d *disk) Start() (*deviceConfig.RunConfig, error) {
	// Ignore detached disks.
	if !util.IsTrueOrEmpty(d.config["attached"]) {
		return nil, nil
	}

	// Ignore missing disks.
	if !d.isRequired(d.config) && !d.isAvailable() {
		return nil, nil
	}

	var runConfig *deviceConfig.RunConfig

	err := d.validateEnvironment()
	if err == nil {
		if d.inst.Type() == instancetype.VM {
			runConfig, err = d.startVM()
		} else {
			runConfig, err = d.startContainer()
		}
	}

	if err != nil {
		var sourceNotFound diskSourceNotFoundError
		if errors.As(err, &sourceNotFound) && !d.isRequired(d.config) {
			d.logger.Warn(sourceNotFound.msg)
			return nil, nil
		}

		return nil, err
	}

	return runConfig, nil
}

// startContainer starts the disk device for a container instance.
func (d *disk) startContainer() (*deviceConfig.RunConfig, error) {
	runConf := deviceConfig.RunConfig{}
	isReadOnly := util.IsTrue(d.config["readonly"])

	// Apply cgroups only after all the mounts have been processed.
	// Limits cover all disks, so at startup only the root disk (always first) applies them.
	if internalInstance.IsRootDiskDevice(d.config) || d.inst.IsRunning() {
		runConf.PostHooks = append(runConf.PostHooks, func() error {
			runConf := deviceConfig.RunConfig{}

			err := d.generateLimits(&runConf)
			if err != nil {
				return err
			}

			err = d.inst.DeviceEventHandler(&runConf)
			if err != nil {
				return err
			}

			return nil
		})
	}

	reverter := revert.New()
	defer reverter.Fail()

	// Deal with a rootfs.
	if internalInstance.IsRootDiskDevice(d.config) {
		// Set the rootfs path.
		rootfs := deviceConfig.RootFSEntryItem{
			Path: d.inst.RootfsPath(),
		}

		// Read-only rootfs (unlikely to work very well).
		if isReadOnly {
			rootfs.Opts = append(rootfs.Opts, "ro")
		}

		// Handle previous requests for setting new quotas.
		err := d.applyDeferredQuota()
		if err != nil {
			return nil, err
		}

		runConf.RootFS = rootfs
	} else if d.config["source"] == diskSourceTmpfs || d.config["source"] == diskSourceTmpfsOverlay {
		srcPath := d.config["source"]

		destPath := d.config["path"]
		relativeDestPath := strings.TrimPrefix(destPath, "/")

		options := []string{}
		if d.config["size"] != "" {
			size, err := units.ParseByteSizeString(d.config["size"])
			if err != nil {
				return nil, err
			}

			options = append(options, fmt.Sprintf("size=%d", size))
		}

		if d.config["initial.mode"] != "" {
			options = append(options, fmt.Sprintf("mode=%s", d.config["initial.mode"]))
		}

		if d.config["initial.uid"] != "" {
			options = append(options, fmt.Sprintf("uid=%s", d.config["initial.uid"]))
		}

		if d.config["initial.gid"] != "" {
			options = append(options, fmt.Sprintf("gid=%s", d.config["initial.gid"]))
		}

		if srcPath == diskSourceTmpfsOverlay {
			procUpperPath := "proc/upper"
			procWorkPath := "proc/work"
			overlayPath := relativeDestPath

			rootFsPaths := []string{
				"/opt/incus/lib/lxc/rootfs/",
				"/usr/lib/x86_64-linux-gnu/lxc/rootfs/",
				"/usr/lib/aarch64-linux-gnu/lxc/rootfs/",
				"/usr/lib/loongarch64-linux-gnu/lxc/rootfs/",
			}

			rootFsPath := ""
			for _, path := range rootFsPaths {
				if util.PathExists(path) {
					rootFsPath = path
					break
				}
			}

			if rootFsPath == "" {
				return nil, fmt.Errorf("Cannot find rootfs path for container")
			}

			lowerDirOpt := fmt.Sprintf("lowerdir=%s", filepath.Join(rootFsPath, overlayPath))
			upperDirOpt := fmt.Sprintf("upperdir=%s", filepath.Join(rootFsPath, procUpperPath))
			workDirOpt := fmt.Sprintf("workdir=%s", filepath.Join(rootFsPath, procWorkPath))

			mounts := []deviceConfig.MountEntryItem{
				{
					DevName:    d.name,
					DevPath:    "none",
					TargetPath: "proc",
					FSType:     "tmpfs",
					Opts:       append(options, "defaults"),
				},
				{
					DevName:    d.name,
					DevPath:    "none",
					TargetPath: procUpperPath,
					FSType:     "invalid",
					Opts:       []string{"defaults", "create=dir", "optional"},
				},
				{
					DevName:    d.name,
					DevPath:    "none",
					TargetPath: procWorkPath,
					FSType:     "invalid",
					Opts:       []string{"defaults", "create=dir", "optional"},
				},
				{
					DevName:    d.name,
					DevPath:    "none",
					TargetPath: "sys",
					FSType:     "overlay",
					Opts:       []string{"userxattr", lowerDirOpt, upperDirOpt, workDirOpt},
				},
				{
					DevName:    d.name,
					DevPath:    filepath.Join(rootFsPath, "proc"),
					TargetPath: overlayPath,
					FSType:     "none",
					Opts:       []string{"move"},
				},
				{
					DevName:    d.name,
					DevPath:    filepath.Join(rootFsPath, "sys"),
					TargetPath: overlayPath,
					FSType:     "none",
					Opts:       []string{"move"},
				},
			}

			runConf.Mounts = append(runConf.Mounts, mounts...)
		} else {
			options := append(options, "create=dir")

			runConf.Mounts = append(runConf.Mounts, deviceConfig.MountEntryItem{
				DevName:    d.name,
				DevPath:    "tmpfs",
				TargetPath: relativeDestPath,
				FSType:     "tmpfs",
				Opts:       options,
			})
		}
	} else {
		// Source path.
		srcPath := d.config["source"]

		// Destination path.
		destPath := d.config["path"]
		relativeDestPath := strings.TrimPrefix(destPath, "/")

		// Option checks.
		isRecursive := util.IsTrue(d.config["recursive"])

		ownerShift := deviceConfig.MountOwnerShiftNone
		if util.IsTrue(d.config["shift"]) {
			ownerShift = deviceConfig.MountOwnerShiftDynamic
		}

		// If ownerShift is none and pool is specified then check whether the pool itself
		// has owner shifting enabled, and if so enable shifting on this device too.
		if ownerShift == deviceConfig.MountOwnerShiftNone && d.config["pool"] != "" {
			// Only custom volumes can be attached currently.
			storageProjectName, err := project.StorageVolumeProject(d.state.DB.Cluster, d.inst.Project().Name, db.StoragePoolVolumeTypeCustom)
			if err != nil {
				return nil, err
			}

			// Parse the volume name and path.
			volName, _ := internalInstance.SplitVolumeSource(d.config["source"])

			var dbVolume *db.StorageVolume
			err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				dbVolume, err = tx.GetStoragePoolVolume(ctx, d.pool.ID(), storageProjectName, db.StoragePoolVolumeTypeCustom, volName, true)
				return err
			})
			if err != nil {
				return nil, err
			}

			if util.IsTrue(dbVolume.Config["security.shifted"]) {
				ownerShift = "dynamic"
			}
		}

		options := []string{}
		if isReadOnly {
			options = append(options, "ro")
		}

		if isRecursive {
			options = append(options, "rbind")
		} else {
			options = append(options, "bind")
		}

		if d.config["propagation"] != "" {
			options = append(options, d.config["propagation"])
		}

		// Mount the pool volume and set poolVolSrcPath for createDevice below.
		if d.config["pool"] != "" {
			var err error
			var revertFunc func()
			var mountInfo *storagePools.MountInfo

			revertFunc, srcPath, mountInfo, err = d.mountPoolVolume()
			if err != nil {
				return nil, diskSourceNotFoundError{msg: "Failed mounting volume", err: err}
			}

			reverter.Add(revertFunc)

			// Handle post hooks.
			runConf.PostHooks = append(runConf.PostHooks, func() error {
				for _, hook := range mountInfo.PostHooks {
					err := hook(d.inst)
					if err != nil {
						return err
					}
				}

				return nil
			})
		}

		// Mount the source in the instance devices directory.
		revertFunc, sourceDevPath, isFile, err := d.createDevice(srcPath)
		if err != nil {
			return nil, err
		}

		reverter.Add(revertFunc)

		// Populate an empty custom volume with the instance's existing content.
		if d.config["pool"] != "" && util.IsTrue(d.config["initial.copy"]) {
			err = d.initialCopy(srcPath)
			if err != nil {
				return nil, err
			}
		}

		if isFile {
			options = append(options, "create=file")
		} else {
			options = append(options, "create=dir")
		}

		// Ask for the mount to be performed.
		runConf.Mounts = append(runConf.Mounts, deviceConfig.MountEntryItem{
			DevName:    d.name,
			DevPath:    sourceDevPath,
			TargetPath: relativeDestPath,
			FSType:     "none",
			Opts:       options,
			OwnerShift: ownerShift,
		})

		// Unmount host-side mount once instance is started.
		runConf.PostHooks = append(runConf.PostHooks, d.postStart)
	}

	reverter.Success()

	return &runConf, nil
}

// vmVirtiofsdPaths returns the path for the socket and PID file to use with virtiofsd process.
func (d *disk) vmVirtiofsdPaths() (string, string) {
	sockPath := filepath.Join(d.inst.DevicesPath(), fmt.Sprintf("virtio-fs.%s.sock", linux.PathNameEncode(d.name)))
	pidPath := filepath.Join(d.inst.DevicesPath(), fmt.Sprintf("virtio-fs.%s.pid", linux.PathNameEncode(d.name)))

	return sockPath, pidPath
}

func (d *disk) detectVMPoolMountOpts() []string {
	var opts []string

	driverConf := d.pool.Driver().Config()

	// If the pool's source is a normal file, rather than a block device or directory, then we consider it to
	// be a loop backed stored pool.
	fileInfo, _ := os.Stat(driverConf["source"])
	if fileInfo != nil && !linux.IsBlockdev(fileInfo.Mode()) && !fileInfo.IsDir() {
		opts = append(opts, DiskLoopBacked)
	}

	if d.pool.Driver().Info().DirectIO {
		opts = append(opts, DiskDirectIO)
	}

	if d.pool.Driver().Info().IOUring {
		opts = append(opts, DiskIOUring)
	}

	return opts
}

// setBus adds bus overrides to mount options and sets the io.bus volatile key.
func (d *disk) setBus(entry *deviceConfig.MountEntryItem) error {
	if d.bus == "" {
		return nil
	}

	entry.Opts = append(entry.Opts, "bus="+d.bus)
	return d.volatileSet(map[string]string{"io.bus": d.bus})
}

// startVM starts the disk device for a virtual machine instance.
func (d *disk) startVM() (*deviceConfig.RunConfig, error) {
	runConf := deviceConfig.RunConfig{}

	reverter := revert.New()
	defer reverter.Fail()

	// Handle user overrides.
	opts := []string{}

	// Allow the user to override the caching mode.
	if d.config["io.cache"] != "" {
		opts = append(opts, fmt.Sprintf("cache=%s", d.config["io.cache"]))
	}

	// Apply the WWN if provided.
	if d.config["wwn"] != "" {
		opts = append(opts, fmt.Sprintf("wwn=%s", d.config["wwn"]))
	}

	// Add I/O limits if set.
	var diskLimits *deviceConfig.DiskLimits
	if diskHasLimitsConfig(d.config) {
		// Parse the limits into usable values.
		limits, err := diskParseLimits(d.config)
		if err != nil {
			return nil, err
		}

		diskLimits = limits.toDeviceLimits()
	}

	if internalInstance.IsRootDiskDevice(d.config) {
		// Handle previous requests for setting new quotas.
		err := d.applyDeferredQuota()
		if err != nil {
			return nil, err
		}

		opts = append(opts, d.detectVMPoolMountOpts()...)

		mount := deviceConfig.MountEntryItem{
			TargetPath: d.config["path"], // Indicator used that this is the root device.
			DevName:    d.name,
			Opts:       opts,
			Limits:     diskLimits,
		}

		err = d.setBus(&mount)
		if err != nil {
			return nil, err
		}

		runConf.Mounts = []deviceConfig.MountEntryItem{mount}
		return &runConf, nil
	} else if d.config["source"] == diskSourceAgent {
		// This is a special virtual disk source that can be attached to a VM to provide agent binary and config.
		isoPath, err := d.generateVMAgentDrive()
		if err != nil {
			return nil, err
		}

		// Open file handle to isoPath source.
		f, err := os.OpenFile(isoPath, unix.O_PATH|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, fmt.Errorf("Failed opening source path %q: %w", isoPath, err)
		}

		reverter.Add(func() { _ = f.Close() })
		runConf.PostHooks = append(runConf.PostHooks, f.Close)
		runConf.Revert = func() { _ = f.Close() } // Close file on VM start failure.

		// Encode the file descriptor and original isoPath into the DevPath field.
		mount := deviceConfig.MountEntryItem{
			DevPath: fmt.Sprintf("%s:%d:%s", DiskFileDescriptorMountPrefix, f.Fd(), isoPath),
			DevName: d.name,
			FSType:  "iso9660",
			Opts:    opts,
		}

		err = d.setBus(&mount)
		if err != nil {
			return nil, err
		}

		runConf.Mounts = []deviceConfig.MountEntryItem{mount}
		reverter.Success()

		return &runConf, nil
	} else if d.config["source"] == diskSourceCloudInit {
		// This is a special virtual disk source that can be attached to a VM to provide cloud-init config.
		isoPath, err := d.generateVMConfigDrive()
		if err != nil {
			return nil, err
		}

		// Open file handle to isoPath source.
		f, err := os.OpenFile(isoPath, unix.O_PATH|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, fmt.Errorf("Failed opening source path %q: %w", isoPath, err)
		}

		reverter.Add(func() { _ = f.Close() })
		runConf.PostHooks = append(runConf.PostHooks, f.Close)
		runConf.Revert = func() { _ = f.Close() } // Close file on VM start failure.

		// Encode the file descriptor and original isoPath into the DevPath field.
		mount := deviceConfig.MountEntryItem{
			DevPath: fmt.Sprintf("%s:%d:%s", DiskFileDescriptorMountPrefix, f.Fd(), isoPath),
			DevName: d.name,
			FSType:  "iso9660",
			Opts:    opts,
		}

		err = d.setBus(&mount)
		if err != nil {
			return nil, err
		}

		runConf.Mounts = []deviceConfig.MountEntryItem{mount}
		reverter.Success()

		return &runConf, nil
	} else if d.config["source"] != "" {
		if d.sourceIsCeph() {
			// Get the pool and volume names.
			fields := strings.SplitN(d.config["source"], ":", 2)
			fields = strings.SplitN(fields[1], "/", 2)
			clusterName, userName := d.cephCreds()
			mount := deviceConfig.MountEntryItem{
				DevPath: DiskGetRBDFormat(clusterName, userName, fields[0], fields[1]),
				DevName: d.name,
				Opts:    opts,
				Limits:  diskLimits,
			}

			if strings.HasSuffix(fields[1], ".iso") {
				mount.FSType = "iso9660"
			}

			err := d.setBus(&mount)
			if err != nil {
				return nil, err
			}

			runConf.Mounts = []deviceConfig.MountEntryItem{mount}
		} else {
			// Default to block device or image file passthrough first.
			mount := deviceConfig.MountEntryItem{
				DevPath: d.config["source"],
				DevName: d.name,
				Opts:    opts,
				Limits:  diskLimits,
			}

			err := d.setBus(&mount)
			if err != nil {
				return nil, err
			}

			// Mount the pool volume and update srcPath to mount path so it can be recognised as dir
			// if the volume is a filesystem volume type (if it is a block volume the srcPath will
			// be returned as the path to the block device).
			if d.config["pool"] != "" {
				var revertFunc func()
				var mountInfo *storagePools.MountInfo

				// Derive the effective storage project name from the instance config's project.
				storageProjectName, err := project.StorageVolumeProject(d.state.DB.Cluster, d.inst.Project().Name, db.StoragePoolVolumeTypeCustom)
				if err != nil {
					return nil, err
				}

				// Parse the volume name and path.
				volName, _ := internalInstance.SplitVolumeSource(d.config["source"])

				// GetStoragePoolVolume returns a volume with an empty Location field for remote drivers.
				var dbVolume *db.StorageVolume
				err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
					dbVolume, err = tx.GetStoragePoolVolume(ctx, d.pool.ID(), storageProjectName, db.StoragePoolVolumeTypeCustom, volName, true)
					return err
				})
				if err != nil {
					return nil, fmt.Errorf("Failed loading custom volume: %w", err)
				}

				contentType, err := storagePools.VolumeContentTypeNameToContentType(dbVolume.ContentType)
				if err != nil {
					return nil, err
				}

				if contentType == db.StoragePoolVolumeContentTypeISO {
					mount.FSType = "iso9660"
				}

				// If the pool is ceph backed and a block device, don't mount it, instead pass config to QEMU instance
				// to use the built in RBD support.
				if d.pool.Driver().Info().Name == "ceph" && (contentType == db.StoragePoolVolumeContentTypeBlock || contentType == db.StoragePoolVolumeContentTypeISO) {
					config := d.pool.ToAPI().Config
					poolName := config["ceph.osd.pool_name"]

					userName := config["ceph.user.name"]
					if userName == "" {
						userName = storageDrivers.CephDefaultUser
					}

					clusterName := config["ceph.cluster_name"]
					if clusterName == "" {
						clusterName = storageDrivers.CephDefaultUser
					}

					driverContentType, err := storagePools.VolumeDBContentTypeToContentType(contentType)
					if err != nil {
						return nil, err
					}

					volStorageName := project.StorageVolume(storageProjectName, volName)
					vol := d.pool.GetVolume(storageDrivers.VolumeTypeCustom, driverContentType, volStorageName, dbVolume.Config)
					rbdImageName := storageDrivers.CephGetRBDImageName(vol, "", false)

					mount := deviceConfig.MountEntryItem{
						DevPath: DiskGetRBDFormat(clusterName, userName, poolName, rbdImageName),
						DevName: d.name,
						Opts:    opts,
						Limits:  diskLimits,
					}

					err = d.setBus(&mount)
					if err != nil {
						return nil, err
					}

					if contentType == db.StoragePoolVolumeContentTypeISO {
						mount.FSType = "iso9660"
					}

					runConf.Mounts = []deviceConfig.MountEntryItem{mount}

					return &runConf, nil
				}

				revertFunc, mount.DevPath, mountInfo, err = d.mountPoolVolume()
				if err != nil {
					return nil, diskSourceNotFoundError{msg: "Failed mounting volume", err: err}
				}

				reverter.Add(revertFunc)

				mount.Opts = append(mount.Opts, d.detectVMPoolMountOpts()...)
				mount.BackingPath = append(mount.BackingPath, mountInfo.BackingPath...)
				mount.Qcow2 = mountInfo.Qcow2
			}

			if util.IsTrue(d.config["readonly"]) {
				mount.Opts = append(mount.Opts, "ro")
			}

			// If the source being added is a directory or cephfs share, then we will use the agent
			// directory sharing feature to mount the directory inside the VM, and as such we need to
			// indicate to the VM the target path to mount to.
			if internalUtil.IsDir(mount.DevPath) || d.sourceIsCephFs() {
				// Confirm we're using filesystem options.
				err := validate.Optional(validate.IsOneOf("auto", "9p", "virtiofs"))(d.bus)
				if err != nil {
					return nil, err
				}

				err = validate.Optional(validate.IsOneOf("none", "metadata", "unsafe"))(d.config["io.cache"])
				if err != nil {
					return nil, err
				}

				if d.config["path"] == "" {
					return nil, errors.New(`Missing mount "path" setting`)
				}

				// Mount the source in the instance devices directory.
				// This will ensure that if the exported directory configured as readonly that this
				// takes effect event if using virtio-fs (which doesn't support read only mode) by
				// having the underlying mount setup as readonly.
				var revertFunc func()
				revertFunc, mount.DevPath, _, err = d.createDevice(mount.DevPath)
				if err != nil {
					return nil, err
				}

				reverter.Add(revertFunc)

				mount.TargetPath = d.config["path"]
				mount.FSType = "9p"

				rawIDMaps, err := idmap.NewSetFromIncusIDMap(d.inst.ExpandedConfig()["raw.idmap"])
				if err != nil {
					return nil, fmt.Errorf(`Failed parsing instance "raw.idmap": %w`, err)
				}

				if d.bus == "" || d.bus == "auto" {
					if d.inst.CanLiveMigrate() {
						d.bus = "9p"
					} else {
						d.bus = "auto"
					}
				}

				// Start virtiofsd for virtio-fs share. If for some reason we can't, create a 9p share as
				// a fallback.
				err = func() error {
					// Check if we should start virtiofsd.
					if d.bus != "auto" && d.bus != "virtiofs" {
						return nil
					}

					sockPath, pidPath := d.vmVirtiofsdPaths()
					logPath := filepath.Join(d.inst.LogPath(), fmt.Sprintf("disk.%s.log", d.name))
					_ = os.Remove(logPath) // Remove old log if needed.

					revertFunc, unixListener, err := DiskVMVirtiofsdStart(d.state.OS.ExecPath, d.inst, sockPath, pidPath, logPath, mount.DevPath, rawIDMaps.Entries, d.restrictedParentSourcePath != "", d.config["io.cache"])
					if err != nil {
						var errUnsupported UnsupportedError
						if d.bus != "virtiofs" && errors.As(err, &errUnsupported) {
							d.logger.Warn("Unable to use virtio-fs for device, using 9p as a fallback", logger.Ctx{"err": errUnsupported})
							// Fallback to 9p-only.
							d.bus = "9p"

							if errors.Is(errUnsupported, ErrMissingVirtiofsd) {
								_ = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
									return tx.UpsertWarning(ctx, d.state.ServerName, d.inst.Project().Name, cluster.TypeInstance, d.inst.ID(), warningtype.MissingVirtiofsd, "Using 9p as a fallback")
								})
							} else {
								// Resolve previous warning.
								_ = warnings.ResolveWarningsByNodeAndProjectAndType(d.state.DB.Cluster, d.state.ServerName, d.inst.Project().Name, warningtype.MissingVirtiofsd)
							}

							return nil
						}

						return err
					}

					reverter.Add(revertFunc)
					d.bus = "virtiofs"

					// Request the unix listener is closed after QEMU has connected on startup.
					runConf.PostHooks = append(runConf.PostHooks, unixListener.Close)

					// Resolve previous warning
					_ = warnings.ResolveWarningsByNodeAndProjectAndType(d.state.DB.Cluster, d.state.ServerName, d.inst.Project().Name, warningtype.MissingVirtiofsd)

					// Add the socket path to the mount options to indicate to the qemu driver
					// that this share is available.
					// Note: the sockPath is not passed to the QEMU via mount.DevPath like the
					// 9p share above. This is because we run the 9p share concurrently
					// and can only pass one DevPath at a time. Instead pass the sock path to
					// the QEMU driver via the mount opts field as virtiofsdSock to allow the
					// QEMU driver also setup the virtio-fs share.
					mount.Opts = append(mount.Opts, fmt.Sprintf("%s=%s", DiskVirtiofsdSockMountOpt, sockPath))

					return nil
				}()
				if err != nil {
					return nil, fmt.Errorf("Failed to setup virtiofsd for device %q: %w", d.name, err)
				}

				// Once we're here, we know which bus to use. Because 9p mounts cannot be hotplugged, we
				// need to check if the instance is running.
				if d.bus == "9p" && d.inst.IsRunning() {
					if d.config["io.bus"] == "9p" {
						return nil, errors.New("9p doesn't support hotplugging")
					}

					return nil, errors.New("Virtiofsd cannot be used for this share, and 9p doesn't support hotplugging")
				}

				err = d.setBus(&mount)
				if err != nil {
					return nil, err
				}

				// 9p doesn't support idmap
				if d.bus == "9p" && len(rawIDMaps.Entries) > 0 {
					return nil, errors.New("9p shares do not support identity mapping")
				}
			} else {
				// Forbid mounting files to FS paths.
				if d.config["path"] != "" {
					return nil, errors.New(`The "path" setting is not supported on VMs for non-directory sources`)
				}

				// Confirm we're dealing with block options.
				err := validate.Optional(validate.IsOneOf("nvme", "virtio-blk", "virtio-scsi", "usb"))(d.bus)
				if err != nil {
					return nil, err
				}

				err = validate.Optional(validate.IsOneOf("none", "writeback", "unsafe"))(d.config["io.cache"])
				if err != nil {
					return nil, err
				}

				f, err := d.localSourceOpen(mount.DevPath)
				if err != nil {
					return nil, err
				}

				reverter.Add(func() { _ = f.Close() })
				runConf.PostHooks = append(runConf.PostHooks, f.Close)
				runConf.Revert = func() { _ = f.Close() } // Close file on VM start failure.

				// Detect ISO files to set correct FSType before DevPath is encoded below.
				// This is very important to support Windows ISO images (amongst other).
				if strings.HasSuffix(mount.DevPath, ".iso") {
					mount.FSType = "iso9660"
				}

				// Encode the file descriptor and original srcPath into the DevPath field.
				mount.DevPath = fmt.Sprintf("%s:%d:%s", DiskFileDescriptorMountPrefix, f.Fd(), mount.DevPath)
			}

			// Add successfully setup mount config to runConf.
			runConf.Mounts = []deviceConfig.MountEntryItem{mount}
		}

		reverter.Success()

		return &runConf, nil
	}

	return nil, errors.New("Disk type not supported for VMs")
}

// postStart is run after the instance is started.
func (d *disk) postStart() error {
	devPath := d.getDevicePath(d.name, d.config)

	// Unmount the host side.
	err := unix.Unmount(devPath, unix.MNT_DETACH)
	if err != nil {
		return err
	}

	return nil
}

// Update applies configuration changes to a started device.
func (d *disk) Update(oldDevices deviceConfig.Devices, isRunning bool) error {
	expandedDevices := d.inst.ExpandedDevices()

	reverter := revert.New()
	defer reverter.Fail()

	if internalInstance.IsRootDiskDevice(d.config) {
		// Make sure we have a valid root disk device (and only one).
		newRootDiskDeviceKey, _, err := internalInstance.GetRootDiskDevice(expandedDevices.CloneNative())
		if err != nil {
			return fmt.Errorf("Detect root disk device: %w", err)
		}

		// Retrieve the first old root disk device key, even if there are duplicates.
		oldRootDiskDeviceKey := ""
		for k, v := range oldDevices {
			if internalInstance.IsRootDiskDevice(v) {
				oldRootDiskDeviceKey = k
				break
			}
		}

		// Check for pool change.
		oldRootDiskDevicePool := oldDevices[oldRootDiskDeviceKey]["pool"]
		newRootDiskDevicePool := expandedDevices[newRootDiskDeviceKey]["pool"]
		if oldRootDiskDevicePool != newRootDiskDevicePool {
			return errors.New("The storage pool of the root disk can only be changed through move")
		}

		// Deal with quota changes.
		oldRootDiskDeviceSize := oldDevices[oldRootDiskDeviceKey]["size"]
		newRootDiskDeviceSize := expandedDevices[newRootDiskDeviceKey]["size"]
		oldRootDiskDeviceMigrationSize := oldDevices[oldRootDiskDeviceKey]["size.state"]
		newRootDiskDeviceMigrationSize := expandedDevices[newRootDiskDeviceKey]["size.state"]

		// Apply disk quota changes.
		if newRootDiskDeviceSize != oldRootDiskDeviceSize || oldRootDiskDeviceMigrationSize != newRootDiskDeviceMigrationSize {
			// Remove any outstanding volatile apply_quota key if applying a new quota.
			v := d.volatileGet()
			if v["apply_quota"] != "" {
				err = d.volatileSet(map[string]string{"apply_quota": ""})
				if err != nil {
					return err
				}
			}

			err := d.applyQuota(false)
			if errors.Is(err, storageDrivers.ErrInUse) {
				// Save volatile apply_quota key for next boot if cannot apply now.
				err = d.volatileSet(map[string]string{"apply_quota": "true"})
				if err != nil {
					return err
				}

				d.logger.Warn("Could not apply quota because disk is in use, deferring until next start")
			} else if err != nil {
				return err
			} else if d.inst.Type() == instancetype.VM && d.inst.IsRunning() {
				// Get the disk size in bytes.
				size, err := units.ParseByteSizeString(newRootDiskDeviceSize)
				if err != nil {
					return err
				}

				// Notify to reload disk size.
				runConf := deviceConfig.RunConfig{}
				runConf.Mounts = []deviceConfig.MountEntryItem{
					{
						DevName: d.name,
						Size:    size,
					},
				}

				err = d.inst.DeviceEventHandler(&runConf)
				if err != nil {
					return err
				}
			}
		}
	} else if d.config["pool"] != "" && d.config["source"] != "" {
		cleanup, err := d.updateDependentConfig()
		if err != nil {
			return err
		}

		reverter.Add(func() { _ = cleanup() })

		oldDependent := util.IsTrue(oldDevices[d.name]["dependent"])
		if isRunning && oldDependent != util.IsTrue(d.config["dependent"]) {
			revertMode, err := d.updateDependentAccessMode()
			if err != nil {
				return err
			}

			reverter.Add(revertMode)
		}
	}

	// Only apply IO limits and attach/detach logic if instance is running.
	if isRunning {
		runConf := deviceConfig.RunConfig{}

		if d.inst.Type() == instancetype.Container {
			err := d.generateLimits(&runConf)
			if err != nil {
				return err
			}
		}

		if d.inst.Type() == instancetype.VM {
			// Parse the limits into usable values (zero when unset, which clears any existing throttle).
			limits, err := diskParseLimits(d.config)
			if err != nil {
				return err
			}

			// Always apply the limits so unsetting the config keys resets the throttle.
			runConf.Mounts = []deviceConfig.MountEntryItem{{
				DevName: d.name,
				Limits:  limits.toDeviceLimits(),
			}}
		}

		err := d.inst.DeviceEventHandler(&runConf)
		if err != nil {
			return err
		}
	}

	reverter.Success()
	return nil
}

// applyDeferredQuota attempts to apply the deferred quota specified in the volatile "apply_quota" key if set.
// If successfully applies new quota then removes the volatile "apply_quota" key.
func (d *disk) applyDeferredQuota() error {
	v := d.volatileGet()
	if v["apply_quota"] != "" {
		d.logger.Info("Applying deferred quota change")

		// Indicate that we want applyQuota to unmount the volume first, this is so we can perform resizes
		// that cannot be done when the volume is in use.
		err := d.applyQuota(true)
		if err != nil {
			return fmt.Errorf("Failed to apply deferred quota from %q: %w", fmt.Sprintf("volatile.%s.apply_quota", d.name), err)
		}

		// Remove volatile apply_quota key if successful.
		err = d.volatileSet(map[string]string{"apply_quota": ""})
		if err != nil {
			return err
		}
	}

	return nil
}

// applyQuota attempts to resize the instance root disk to the specified size.
// If remount is true, attempts to unmount first before resizing and then mounts again afterwards.
func (d *disk) applyQuota(remount bool) error {
	rootDisk, _, err := internalInstance.GetRootDiskDevice(d.inst.ExpandedDevices().CloneNative())
	if err != nil {
		return fmt.Errorf("Detect root disk device: %w", err)
	}

	newSize := d.inst.ExpandedDevices()[rootDisk]["size"]
	newMigrationSize := d.inst.ExpandedDevices()[rootDisk]["size.state"]

	pool, err := storagePools.LoadByInstance(d.state, d.inst)
	if err != nil {
		return err
	}

	if remount {
		err := pool.UnmountInstance(d.inst, nil)
		if err != nil {
			return err
		}
	}

	quotaErr := pool.SetInstanceQuota(d.inst, newSize, newMigrationSize, nil)

	if remount {
		_, err = pool.MountInstance(d.inst, nil)
	}

	// Return quota set error if failed.
	if quotaErr != nil {
		return quotaErr
	}

	// Return remount error if mount failed.
	if err != nil {
		return err
	}

	return nil
}

// generateLimits adds a set of cgroup rules to apply specified limits to the supplied RunConfig.
func (d *disk) generateLimits(runConf *deviceConfig.RunConfig) error {
	// Disk throttle limits.
	hasDiskLimits := false
	for _, dev := range d.inst.ExpandedDevices() {
		if dev["type"] != "disk" {
			continue
		}

		if dev["limits.read"] != "" || dev["limits.write"] != "" || dev["limits.max"] != "" {
			hasDiskLimits = true
		}
	}

	if hasDiskLimits {
		if !cgroup.Supports(cgroup.IO) {
			return errors.New("Cannot apply disk limits as IO cgroup controller is missing")
		}

		diskLimits, err := d.getDiskLimits()
		if err != nil {
			return err
		}

		cg, err := cgroup.New(&cgroupWriter{runConf})
		if err != nil {
			return err
		}

		for block, limit := range diskLimits {
			if limit.readBps > 0 {
				err = cg.SetBlkioLimit(block, "read", "bps", limit.readBps)
				if err != nil {
					return err
				}
			}

			if limit.readIops > 0 {
				err = cg.SetBlkioLimit(block, "read", "iops", limit.readIops)
				if err != nil {
					return err
				}
			}

			if limit.writeBps > 0 {
				err = cg.SetBlkioLimit(block, "write", "bps", limit.writeBps)
				if err != nil {
					return err
				}
			}

			if limit.writeIops > 0 {
				err = cg.SetBlkioLimit(block, "write", "iops", limit.writeIops)
				if err != nil {
					return err
				}
			}
		}
	}

	return nil
}

type cgroupWriter struct {
	runConf *deviceConfig.RunConfig
}

// Get is unimplemented for this cgroup handler.
func (w *cgroupWriter) Get(controller string, key string) (string, error) {
	return "", errors.New("This cgroup handler does not support reading")
}

// Set queues a cgroup key/value to be applied as part of the run config.
func (w *cgroupWriter) Set(controller string, key string, value string) error {
	w.runConf.CGroups = append(w.runConf.CGroups, deviceConfig.RunConfigItem{
		Key:   key,
		Value: value,
	})

	return nil
}

// mountPoolVolume mounts the pool volume specified in d.config["source"] from pool specified in d.config["pool"]
// and return the mount path and MountInfo struct. If the instance type is container volume will be shifted if needed.
func (d *disk) mountPoolVolume() (func(), string, *storagePools.MountInfo, error) {
	reverter := revert.New()
	defer reverter.Fail()

	var mountInfo *storagePools.MountInfo

	// Deal with mounting storage volumes created via the storage api. Extract the name of the storage volume
	// that we are supposed to attach.
	if filepath.IsAbs(d.config["source"]) {
		return nil, "", nil, errors.New(`When the "pool" property is set "source" must specify the name of a volume, not a path`)
	}

	// Parse the volume name and path.
	volName, _ := internalInstance.SplitVolumeSource(d.config["source"])

	// Only custom volumes can be attached currently.
	storageProjectName, err := project.StorageVolumeProject(d.state.DB.Cluster, d.inst.Project().Name, db.StoragePoolVolumeTypeCustom)
	if err != nil {
		return nil, "", nil, err
	}

	volStorageName := project.StorageVolume(storageProjectName, volName)
	srcPath := storageDrivers.GetVolumeMountPath(d.config["pool"], storageDrivers.VolumeTypeCustom, volStorageName)

	mountInfo, err = d.pool.MountCustomVolume(storageProjectName, volName, nil)
	if err != nil {
		return nil, "", nil, fmt.Errorf("Failed mounting custom storage volume %q on storage pool %q: %w", volName, d.pool.Name(), err)
	}

	reverter.Add(func() { _, _ = d.pool.UnmountCustomVolume(storageProjectName, volName, nil) })

	var dbVolume *db.StorageVolume
	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		dbVolume, err = tx.GetStoragePoolVolume(ctx, d.pool.ID(), storageProjectName, db.StoragePoolVolumeTypeCustom, volName, true)
		return err
	})
	if err != nil {
		return nil, "", nil, fmt.Errorf("Failed to fetch local storage volume record: %w", err)
	}

	if d.inst.Type() == instancetype.Container {
		if dbVolume.ContentType != db.StoragePoolVolumeContentTypeNameFS {
			return nil, "", nil, errors.New("Only filesystem volumes are supported for containers")
		}

		err = d.storagePoolVolumeAttachShift(storageProjectName, d.pool.Name(), volName, db.StoragePoolVolumeTypeCustom, srcPath)
		if err != nil {
			return nil, "", nil, fmt.Errorf("Failed shifting custom storage volume %q on storage pool %q: %w", volName, d.pool.Name(), err)
		}
	}

	if dbVolume.ContentType == db.StoragePoolVolumeContentTypeNameBlock || dbVolume.ContentType == db.StoragePoolVolumeContentTypeNameISO {
		srcPath, err = d.pool.GetCustomVolumeDisk(storageProjectName, volName)
		if err != nil {
			return nil, "", nil, fmt.Errorf("Failed to get disk path: %w", err)
		}
	}

	cleanup := reverter.Clone().Fail // Clone before calling revert.Success() so we can return the Fail func.
	reverter.Success()

	return cleanup, srcPath, mountInfo, err
}

// createDevice creates a disk device mount on host.
// The srcPath argument is the source of the disk device on the host.
// Returns the created device path, and whether the path is a file or not.
func (d *disk) createDevice(srcPath string) (func(), string, bool, error) {
	reverter := revert.New()
	defer reverter.Fail()

	// Paths.
	devPath := d.getDevicePath(d.name, d.config)

	isReadOnly := util.IsTrue(d.config["readonly"])
	isRecursive := util.IsTrue(d.config["recursive"])

	mntOptions := util.SplitNTrimSpace(d.config["raw.mount.options"], ",", -1, true)
	fsName := "none"

	var isFile bool
	if d.config["pool"] == "" {
		if d.sourceIsCephFs() {
			// Get fs name and path from d.config.
			fields := strings.SplitN(d.config["source"], ":", 2)
			fields = strings.SplitN(fields[1], "/", 2)
			mdsName := fields[0]
			mdsPath := fields[1]
			clusterName, userName := d.cephCreds()

			// Get the mount options.
			mntSrcPath, fsOptions, fsErr := diskCephfsOptions(clusterName, userName, mdsName, mdsPath)
			if fsErr != nil {
				return nil, "", false, fsErr
			}

			// Join the options with any provided by the user.
			mntOptions = append(mntOptions, fsOptions...)

			fsName = "ceph"
			srcPath = mntSrcPath
			isFile = false
		} else if d.sourceIsCeph() {
			// Get the pool and volume names.
			fields := strings.SplitN(d.config["source"], ":", 2)
			fields = strings.SplitN(fields[1], "/", 2)
			poolName := fields[0]
			volumeName := fields[1]
			clusterName, userName := d.cephCreds()

			// Map the RBD.
			rbdPath, err := diskCephRbdMap(clusterName, userName, poolName, volumeName)
			if err != nil {
				return nil, "", false, diskSourceNotFoundError{msg: "Failed mapping Ceph RBD volume", err: err}
			}

			fsName, err = BlockFsDetect(rbdPath)
			if err != nil {
				return nil, "", false, fmt.Errorf("Failed detecting source path %q block device filesystem: %w", rbdPath, err)
			}

			// Record the device path.
			err = d.volatileSet(map[string]string{"ceph_rbd": rbdPath})
			if err != nil {
				return nil, "", false, err
			}

			srcPath = rbdPath
			isFile = false
		} else {
			fileInfo, err := os.Stat(srcPath)
			if err != nil {
				return nil, "", false, fmt.Errorf("Failed accessing source path %q: %w", srcPath, err)
			}

			fileMode := fileInfo.Mode()
			if linux.IsBlockdev(fileMode) {
				fsName, err = BlockFsDetect(srcPath)
				if err != nil {
					return nil, "", false, fmt.Errorf("Failed detecting source path %q block device filesystem: %w", srcPath, err)
				}
			} else if !fileMode.IsDir() {
				isFile = true
			}

			f, err := d.localSourceOpen(srcPath)
			if err != nil {
				return nil, "", false, err
			}

			defer logger.WarnOnError(f.Close, "Failed to close file")

			srcPath = fmt.Sprintf("/proc/self/fd/%d", f.Fd())
		}
	} else if d.config["source"] != "" {
		// Handle mounting a sub-path.
		volName, volPath := internalInstance.SplitVolumeSource(d.config["source"])
		if volPath != "" {
			// Get the parent volume.
			storageProjectName, err := project.StorageVolumeProject(d.state.DB.Cluster, d.inst.Project().Name, db.StoragePoolVolumeTypeCustom)
			if err != nil {
				return nil, "", false, err
			}

			var dbVolume *db.StorageVolume
			err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				dbVolume, err = tx.GetStoragePoolVolume(ctx, d.pool.ID(), storageProjectName, db.StoragePoolVolumeTypeCustom, volName, true)
				return err
			})
			if err != nil {
				return nil, "", false, err
			}

			// Open file handle to parent for use with openat2 later.
			// Has to use unix.O_PATH to support directories and sockets.
			srcVolPath, err := os.OpenFile(srcPath, unix.O_PATH, 0)
			if err != nil {
				return nil, "", false, fmt.Errorf("Failed opening volume path %q: %w", srcPath, err)
			}

			defer logger.WarnOnError(srcVolPath.Close, "Failed to close volume path")

			openHow := &unix.OpenHow{
				Flags:   unix.O_PATH | unix.O_CLOEXEC,
				Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS,
			}

			// Use openat2 to prevent resolving to a mount path outside of the volume.
			fd, err := unix.Openat2(int(srcVolPath.Fd()), volPath, openHow)
			if err != nil {
				if errors.Is(err, unix.EXDEV) {
					return nil, "", false, fmt.Errorf("Volume sub-path %q resolves outside of the volume", volPath)
				}

				if !errors.Is(err, unix.ENOENT) {
					return nil, "", false, fmt.Errorf("Failed opening volume sub-path %q: %w", volPath, err)
				}

				// Sub-path doesn't exist, attempt to create the missing directories
				// using the initial.* configuration (if provided).
				err = d.createVolumeSubPath(dbVolume.Config, srcPath, volPath)
				if err != nil {
					return nil, "", false, err
				}

				fd, err = unix.Openat2(int(srcVolPath.Fd()), volPath, openHow)
				if err != nil {
					return nil, "", false, fmt.Errorf("Failed opening volume sub-path %q: %w", volPath, err)
				}
			}

			srcPathFd := os.NewFile(uintptr(fd), volPath)
			defer logger.WarnOnError(srcPathFd.Close, "Failed to close volume sub-path")

			// Check if the sub-path is a file or a directory.
			fullSubPath := filepath.Join(srcPath, volPath)
			volSubPathInfo, err := os.Stat(fullSubPath)
			if err != nil {
				return nil, "", false, fmt.Errorf("Failed accessing volume sub-path %q: %w", fullSubPath, err)
			}

			if !volSubPathInfo.IsDir() {
				isFile = true
			}

			srcPath = fmt.Sprintf("/proc/self/fd/%d", srcPathFd.Fd())
		}
	}

	// Create the devices directory if missing.
	if !util.PathExists(d.inst.DevicesPath()) {
		err := os.Mkdir(d.inst.DevicesPath(), 0o711)
		if err != nil {
			return nil, "", false, err
		}
	}

	// Clean any existing entry.
	if util.PathExists(devPath) {
		err := os.Remove(devPath)
		if err != nil {
			return nil, "", false, err
		}
	}

	// Create the mount point.
	if isFile {
		f, err := os.Create(devPath)
		if err != nil {
			return nil, "", false, err
		}

		_ = f.Close()
	} else {
		err := os.Mkdir(devPath, 0o700)
		if err != nil {
			return nil, "", false, err
		}
	}

	if isReadOnly {
		mntOptions = append(mntOptions, "ro")
	}

	// Mount the fs.
	err := DiskMount(srcPath, devPath, isRecursive, d.config["propagation"], mntOptions, fsName)
	if err != nil {
		return nil, "", false, err
	}

	// Prevent running a setuid file from the staging mount, which sits under a traversable directory.
	err = DiskMountSetNoSuid(devPath, isRecursive)
	if err != nil {
		_ = DiskMountClear(devPath)
		return nil, "", false, err
	}

	reverter.Add(func() { _ = DiskMountClear(devPath) })

	cleanup := reverter.Clone().Fail // Clone before calling revert.Success() so we can return the Fail func.
	reverter.Success()

	return cleanup, devPath, isFile, err
}

// createVolumeSubPath creates any missing directory components of volPath, anchored at volRootPath.
// It uses os.Root to ensure that path resolution stays within the volume root. Newly created
// directories use the initial.uid, initial.gid and initial.mode configuration when provided.
func (d *disk) createVolumeSubPath(volConfig map[string]string, volRootPath string, volPath string) error {
	// Get the instance idmap.
	var nextIdmap *idmap.Set

	if util.IsFalseOrEmpty(volConfig["security.shifted"]) {
		var err error

		c, ok := d.inst.(instance.Container)
		// Get the container's idmap.
		if ok {
			if c.IsRunning() {
				nextIdmap, err = c.CurrentIdmap()
				if err != nil {
					return err
				}
			} else {
				nextIdmap, err = c.NextIdmap()
				if err != nil {
					return err
				}
			}
		}
	}

	mode := os.FileMode(0o711)
	if d.config["initial.mode"] != "" {
		m, err := strconv.ParseInt(d.config["initial.mode"], 8, 0)
		if err != nil {
			return fmt.Errorf(`Invalid "initial.mode" value %q: %w`, d.config["initial.mode"], err)
		}

		mode = os.FileMode(m)
	}

	uid := int64(0)
	if d.config["initial.uid"] != "" {
		v, err := strconv.Atoi(d.config["initial.uid"])
		if err != nil {
			return fmt.Errorf(`Invalid "initial.uid" value %q: %w`, d.config["initial.uid"], err)
		}

		uid = int64(v)
	}

	gid := int64(0)
	if d.config["initial.gid"] != "" {
		v, err := strconv.Atoi(d.config["initial.gid"])
		if err != nil {
			return fmt.Errorf(`Invalid "initial.gid" value %q: %w`, d.config["initial.gid"], err)
		}

		gid = int64(v)
	}

	if nextIdmap != nil {
		uid, gid = nextIdmap.ShiftIntoNS(uid, gid)
	}

	volRoot, err := os.OpenRoot(volRootPath)
	if err != nil {
		return fmt.Errorf("Failed opening volume path %q: %w", volRootPath, err)
	}

	defer logger.WarnOnError(volRoot.Close, "Failed to close volume path")

	var current string
	for component := range strings.SplitSeq(volPath, "/") {
		if component == "" || component == "." {
			continue
		}

		if component == ".." {
			return fmt.Errorf("Volume sub-path %q must not contain %q components", volPath, "..")
		}

		if current == "" {
			current = component
		} else {
			current = current + "/" + component
		}

		_, err := volRoot.Lstat(current)
		if err == nil {
			continue
		}

		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("Failed checking volume sub-path component %q: %w", current, err)
		}

		err = volRoot.Mkdir(current, mode.Perm())
		if err != nil {
			return fmt.Errorf("Failed creating volume sub-path component %q: %w", current, err)
		}

		err = volRoot.Lchown(current, int(uid), int(gid))
		if err != nil {
			return fmt.Errorf("Failed setting ownership on volume sub-path component %q: %w", current, err)
		}

		err = volRoot.Chmod(current, mode.Perm())
		if err != nil {
			return fmt.Errorf("Failed setting permissions on volume sub-path component %q: %w", current, err)
		}
	}

	return nil
}

// localSourceOpen opens a local disk source path and returns a file handle to it.
// If d.restrictedParentSourcePath has been set during validation, then the openat2 syscall is used to ensure that
// the srcPath opened doesn't resolve above the allowed parent source path.
func (d *disk) localSourceOpen(srcPath string) (*os.File, error) {
	var err error
	var f *os.File

	if d.restrictedParentSourcePath != "" {
		// Get relative srcPath in relation to allowed parent source path.
		relSrcPath, err := filepath.Rel(d.restrictedParentSourcePath, srcPath)
		if err != nil {
			return nil, fmt.Errorf("Failed resolving source path %q relative to restricted parent source path %q: %w", srcPath, d.restrictedParentSourcePath, err)
		}

		// Open file handle to parent for use with openat2 later.
		// Has to use unix.O_PATH to support directories and sockets.
		allowedParent, err := os.OpenFile(d.restrictedParentSourcePath, unix.O_PATH, 0)
		if err != nil {
			return nil, fmt.Errorf("Failed opening allowed parent source path %q: %w", d.restrictedParentSourcePath, err)
		}

		defer logger.WarnOnError(allowedParent.Close, "Failed to close allowed parent source path")

		// For restricted source paths we use openat2 to prevent resolving to a mount path above the
		// allowed parent source path. Requires Linux kernel >= 5.6.
		fd, err := unix.Openat2(int(allowedParent.Fd()), relSrcPath, &unix.OpenHow{
			Flags:   unix.O_PATH | unix.O_CLOEXEC,
			Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS,
		})
		if err != nil {
			if errors.Is(err, unix.EXDEV) {
				return nil, fmt.Errorf("Source path %q resolves outside of restricted parent source path %q", srcPath, d.restrictedParentSourcePath)
			}

			return nil, fmt.Errorf("Failed opening restricted source path %q: %w", srcPath, err)
		}

		f = os.NewFile(uintptr(fd), srcPath)
	} else {
		// Open file handle to local source. Has to use unix.O_PATH to support directories and sockets.
		f, err = os.OpenFile(srcPath, unix.O_PATH|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, fmt.Errorf("Failed opening source path %q: %w", srcPath, err)
		}
	}

	return f, nil
}

// storagePoolVolumeConfigSet sets the given config keys on a volume, reloading it so concurrent changes are kept.
func (d *disk) storagePoolVolumeConfigSet(projectName string, volumeName string, volumeType int, changes map[string]string) error {
	return d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		dbVolume, err := tx.GetStoragePoolVolume(ctx, d.pool.ID(), projectName, volumeType, volumeName, true)
		if err != nil {
			return err
		}

		maps.Copy(dbVolume.Config, changes)

		return tx.UpdateStoragePoolVolume(ctx, projectName, volumeName, volumeType, d.pool.ID(), dbVolume.Description, dbVolume.Config)
	})
}

func (d *disk) storagePoolVolumeAttachShift(projectName, poolName, volumeName string, volumeType int, remapPath string) error {
	var err error
	var dbVolume *db.StorageVolume
	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		dbVolume, err = tx.GetStoragePoolVolume(ctx, d.pool.ID(), projectName, volumeType, volumeName, true)
		return err
	})
	if err != nil {
		return err
	}

	poolVolumePut := dbVolume.Writable()

	// Check if unmapped.
	if util.IsTrue(poolVolumePut.Config["security.unmapped"]) {
		// No need to look at containers and maps for unmapped volumes.
		return nil
	}

	// Get the on-disk idmap for the volume.
	var lastIdmap *idmap.Set
	if poolVolumePut.Config["volatile.idmap.last"] != "" {
		lastIdmap, err = idmap.NewSetFromJSON(poolVolumePut.Config["volatile.idmap.last"])
		if err != nil {
			d.logger.Error("Failed to unmarshal last idmapping", logger.Ctx{"idmap": poolVolumePut.Config["volatile.idmap.last"], "err": err})
			return err
		}
	}

	var nextIdmap *idmap.Set
	nextJSONMap := "[]"
	if util.IsFalseOrEmpty(poolVolumePut.Config["security.shifted"]) {
		c, ok := d.inst.(instance.Container)
		if !ok {
			return errors.New("Storage volume idmap shifting is only supported for containers")
		}

		// Get the container's idmap.
		if c.IsRunning() {
			nextIdmap, err = c.CurrentIdmap()
		} else {
			nextIdmap, err = c.NextIdmap()
		}

		if err != nil {
			return err
		}

		if nextIdmap != nil {
			nextJSONMap, err = nextIdmap.ToJSON()
			if err != nil {
				return err
			}
		}
	}

	if !nextIdmap.Equals(lastIdmap) {
		d.logger.Debug("Shifting storage volume")

		if util.IsFalseOrEmpty(poolVolumePut.Config["security.shifted"]) {
			volumeUsedBy := []instance.Instance{}
			err = storagePools.VolumeUsedByInstanceDevices(d.state, poolName, projectName, &dbVolume.StorageVolume, true, func(dbInst db.InstanceArgs, project api.Project, usedByDevices []string) error {
				inst, err := instance.Load(d.state, dbInst, project)
				if err != nil {
					return err
				}

				volumeUsedBy = append(volumeUsedBy, inst)
				return nil
			})
			if err != nil {
				return err
			}

			if len(volumeUsedBy) > 1 {
				for _, inst := range volumeUsedBy {
					if inst.Type() != instancetype.Container {
						continue
					}

					ct, ok := inst.(instance.Container)
					if !ok {
						continue
					}

					// A container still being created has no idmap yet, it gets checked when it starts.
					localConfig := ct.LocalConfig()
					if localConfig["volatile.idmap.next"] == "" && localConfig["volatile.idmap.current"] == "" && localConfig["volatile.last_state.idmap"] == "" {
						continue
					}

					var ctNextIdmap *idmap.Set

					if ct.IsRunning() {
						ctNextIdmap, err = ct.CurrentIdmap()
					} else {
						ctNextIdmap, err = ct.NextIdmap()
					}

					if err != nil {
						return errors.New("Failed to retrieve idmap of container")
					}

					if !nextIdmap.Equals(ctNextIdmap) {
						return fmt.Errorf("Idmaps of container %q and storage volume %q are not identical", ct.Name(), volumeName)
					}
				}
			} else if len(volumeUsedBy) == 1 {
				// If we're the only one who's attached that container
				// we can shift the storage volume.
				// I'm not sure if we want some locking here.
				// Instance names are only unique within a project.
				if volumeUsedBy[0].Project().Name != d.inst.Project().Name || volumeUsedBy[0].Name() != d.inst.Name() {
					return errors.New("Idmaps of container and storage volume are not identical")
				}
			}
		}

		// Stop the file server as it runs with the previous idmap.
		vol := d.pool.GetVolume(storageDrivers.VolumeTypeCustom, storageDrivers.ContentTypeFS, project.StorageVolume(projectName, volumeName), nil)
		forkfileUnlock, err := vol.LockForkfile()
		if err != nil {
			return err
		}

		defer forkfileUnlock()

		// Unshift rootfs.
		if lastIdmap != nil {
			var err error

			if d.pool.Driver().Info().Name == "zfs" {
				err = lastIdmap.UnshiftPath(remapPath, storageDrivers.ShiftZFSSkipper)
			} else {
				err = lastIdmap.UnshiftPath(remapPath, nil)
			}

			if err != nil {
				d.logger.Error("Failed to unshift", logger.Ctx{"path": remapPath, "err": err})
				return err
			}

			d.logger.Debug("Unshifted", logger.Ctx{"path": remapPath})
		}

		// Shift rootfs.
		if nextIdmap != nil {
			var err error

			if d.pool.Driver().Info().Name == "zfs" {
				err = nextIdmap.ShiftPath(remapPath, storageDrivers.ShiftZFSSkipper)
			} else {
				err = nextIdmap.ShiftPath(remapPath, nil)
			}

			if err != nil {
				d.logger.Error("Failed to shift", logger.Ctx{"path": remapPath, "err": err})
				return err
			}

			d.logger.Debug("Shifted", logger.Ctx{"path": remapPath})
		}

		d.logger.Debug("Shifted storage volume")
	}

	jsonIdmap, err := nextIdmap.ToJSON()
	if err != nil {
		d.logger.Error("Failed to marshal idmap", logger.Ctx{"idmap": nextIdmap, "err": err})
		return err
	}

	// Only update the idmap keys, the rest of the config may have changed during the shift.
	err = d.storagePoolVolumeConfigSet(projectName, volumeName, volumeType, map[string]string{
		"volatile.idmap.next": nextJSONMap,
		"volatile.idmap.last": jsonIdmap,
	})
	if err != nil {
		return err
	}

	return nil
}

// Stop is run when the device is removed from the instance.
func (d *disk) Stop() (*deviceConfig.RunConfig, error) {
	// Ignore missing disks.
	if !d.isRequired(d.config) && !d.isAvailable() {
		return nil, nil
	}

	if d.inst.Type() == instancetype.VM {
		return d.stopVM()
	}

	runConf := deviceConfig.RunConfig{
		PostHooks: []func() error{d.postStop},
	}

	// Figure out the paths
	relativeDestPath := strings.TrimPrefix(d.config["path"], "/")
	devPath := d.getDevicePath(d.name, d.config)

	// The disk device doesn't exist do nothing.
	if !util.PathExists(devPath) {
		return nil, nil
	}

	// Request an unmount of the device inside the instance.
	runConf.Mounts = append(runConf.Mounts, deviceConfig.MountEntryItem{
		TargetPath: relativeDestPath,
	})

	return &runConf, nil
}

func (d *disk) stopVM() (*deviceConfig.RunConfig, error) {
	// Stop the virtiofsd process and clean up.
	err := DiskVMVirtiofsdStop(d.vmVirtiofsdPaths())
	if err != nil {
		return &deviceConfig.RunConfig{}, fmt.Errorf("Failed cleaning up virtiofsd: %w", err)
	}

	runConf := deviceConfig.RunConfig{
		PostHooks: []func() error{d.postStop},
	}

	return &runConf, nil
}

// postStop is run after the device is removed from the instance.
func (d *disk) postStop() error {
	// Clean any existing device mount entry. Should occur first before custom volume unmounts.
	err := DiskMountClear(d.getDevicePath(d.name, d.config))
	if err != nil {
		return err
	}

	// Check if pool-specific action should be taken to unmount custom volume disks.
	if d.config["pool"] != "" && d.config["path"] != "/" {
		// Only custom volumes can be attached currently.
		storageProjectName, err := project.StorageVolumeProject(d.state.DB.Cluster, d.inst.Project().Name, db.StoragePoolVolumeTypeCustom)
		if err != nil {
			return err
		}

		// Parse the volume name and path.
		volName, _ := internalInstance.SplitVolumeSource(d.config["source"])

		// The pool may not have been loaded if validation failed before start.
		if d.pool == nil {
			d.pool, err = storagePools.LoadByName(d.state, d.config["pool"])
			if err != nil {
				return fmt.Errorf("Failed to get storage pool %q: %w", d.config["pool"], err)
			}
		}

		_, err = d.pool.UnmountCustomVolume(storageProjectName, volName, nil)
		if err != nil && !errors.Is(err, storageDrivers.ErrInUse) {
			return err
		}
	}

	if d.sourceIsCeph() {
		v := d.volatileGet()
		err := diskCephRbdUnmap(v["ceph_rbd"])
		if err != nil {
			d.logger.Error("Failed to unmap RBD volume", logger.Ctx{"rbd": v["ceph_rbd"], "err": err})
		}
	}

	return nil
}

// getDiskLimits calculates Block I/O limits.
func (d *disk) getDiskLimits() (map[string]diskBlockLimit, error) {
	result := map[string]diskBlockLimit{}

	// Build a list of all valid block devices
	validBlocks := []string{}
	parentBlocks := map[string]string{}

	dents, err := os.ReadDir("/sys/class/block/")
	if err != nil {
		return nil, err
	}

	for _, f := range dents {
		fPath := filepath.Join("/sys/class/block/", f.Name())

		// Ignore partitions.
		if util.PathExists(fmt.Sprintf("%s/partition", fPath)) {
			continue
		}

		// Only select real block devices.
		if !util.PathExists(fmt.Sprintf("%s/dev", fPath)) {
			continue
		}

		block, err := os.ReadFile(fmt.Sprintf("%s/dev", fPath))
		if err != nil {
			return nil, err
		}

		// Add the block to the list.
		blockIdentifier := strings.TrimSuffix(string(block), "\n")
		validBlocks = append(validBlocks, blockIdentifier)

		// Look for partitions.
		subDents, err := os.ReadDir(fPath)
		if err != nil {
			return nil, err
		}

		for _, sub := range subDents {
			// Skip files.
			if !sub.IsDir() {
				continue
			}

			// Select partitions.
			if !util.PathExists(filepath.Join(fPath, sub.Name(), "partition")) {
				continue
			}

			// Get the block identifier for the partition.
			partition, err := os.ReadFile(filepath.Join(fPath, sub.Name(), "dev"))
			if err != nil {
				return nil, err
			}

			// Add the partition to the map.
			partitionIdentifier := strings.TrimSuffix(string(partition), "\n")
			parentBlocks[partitionIdentifier] = blockIdentifier
		}
	}

	// Read the mount table once for all disks.
	mounts, err := diskMounts()
	if err != nil {
		return nil, err
	}

	// Process all the limits
	blockLimits := map[string][]diskBlockLimit{}
	for devName, dev := range d.inst.ExpandedDevices() {
		if dev["type"] != "disk" {
			continue
		}

		// Parse the user input
		limits, err := diskParseLimits(dev)
		if err != nil {
			return nil, err
		}

		// Set the source path
		source := d.getDevicePath(devName, dev)
		if dev["source"] == "" {
			source = d.inst.RootfsPath()
		}

		if !util.PathExists(source) {
			// Require that device is mounted before resolving block device if required.
			if d.isRequired(dev) {
				return nil, fmt.Errorf("Block device path doesn't exist %q", source)
			}

			continue // Do not resolve block device if device isn't mounted.
		}

		// Get the backing block devices (major:minor)
		blocks, err := d.getParentBlocks(source, mounts)
		if err != nil {
			if limits.readBps == 0 && limits.readIops == 0 && limits.writeBps == 0 && limits.writeIops == 0 {
				// If the device doesn't exist, there is no limit to clear so ignore the failure
				continue
			} else {
				return nil, err
			}
		}

		device := *limits
		for _, block := range blocks {
			blockStr := ""

			if slices.Contains(validBlocks, block) {
				// Straightforward entry (full block device)
				blockStr = block
			} else if parentBlocks[block] != "" {
				// Known partition.
				blockStr = parentBlocks[block]
			} else {
				// Attempt to deal with a partition (guess its parent)
				fields := strings.SplitN(block, ":", 2)
				fields[1] = "0"
				if slices.Contains(validBlocks, fmt.Sprintf("%s:%s", fields[0], fields[1])) {
					blockStr = fmt.Sprintf("%s:%s", fields[0], fields[1])
				}
			}

			if blockStr == "" {
				return nil, fmt.Errorf("Block device doesn't support quotas %q", block)
			}

			if blockLimits[blockStr] == nil {
				blockLimits[blockStr] = []diskBlockLimit{}
			}

			blockLimits[blockStr] = append(blockLimits[blockStr], device)
		}
	}

	// Average duplicate limits
	for block, limits := range blockLimits {
		var readBpsCount, readBpsTotal, readIopsCount, readIopsTotal, writeBpsCount, writeBpsTotal, writeIopsCount, writeIopsTotal int64

		for _, limit := range limits {
			if limit.readBps > 0 {
				readBpsCount++
				readBpsTotal += limit.readBps
			}

			if limit.readIops > 0 {
				readIopsCount++
				readIopsTotal += limit.readIops
			}

			if limit.writeBps > 0 {
				writeBpsCount++
				writeBpsTotal += limit.writeBps
			}

			if limit.writeIops > 0 {
				writeIopsCount++
				writeIopsTotal += limit.writeIops
			}
		}

		device := diskBlockLimit{}

		if readBpsCount > 0 {
			device.readBps = readBpsTotal / readBpsCount
		}

		if readIopsCount > 0 {
			device.readIops = readIopsTotal / readIopsCount
		}

		if writeBpsCount > 0 {
			device.writeBps = writeBpsTotal / writeBpsCount
		}

		if writeIopsCount > 0 {
			device.writeIops = writeIopsTotal / writeIopsCount
		}

		result[block] = device
	}

	return result, nil
}

// diskValidateBurstLimits checks that the burst I/O limits of a device are consistent with its sustained limits.
func diskValidateBurstLimits(dev deviceConfig.Device) error {
	limits, err := diskParseLimits(dev)
	if err != nil {
		return err
	}

	// A burst length needs a burst limit to apply to.
	if dev["limits.max.burst.length"] != "" {
		if !limits.hasBurst() {
			return errors.New("limits.max.burst.length requires a burst I/O limit to be set")
		}
	} else {
		if dev["limits.read.burst.length"] != "" && !limits.hasReadBurst() {
			return errors.New("limits.read.burst.length requires a read burst I/O limit to be set")
		}

		if dev["limits.write.burst.length"] != "" && !limits.hasWriteBurst() {
			return errors.New("limits.write.burst.length requires a write burst I/O limit to be set")
		}
	}

	if !limits.hasBurst() {
		return nil
	}

	// A burst limit needs something to burst above, and can only ever raise that limit.
	checks := []struct {
		name      string
		sustained int64
		burst     int64
	}{
		{"read byte/s", limits.readBps, limits.readBpsBurst},
		{"read IOPS", limits.readIops, limits.readIopsBurst},
		{"write byte/s", limits.writeBps, limits.writeBpsBurst},
		{"write IOPS", limits.writeIops, limits.writeIopsBurst},
	}

	for _, check := range checks {
		if check.burst == 0 {
			continue
		}

		if check.sustained == 0 {
			return fmt.Errorf("A %s burst limit requires a matching sustained limit", check.name)
		}

		if check.burst < check.sustained {
			return fmt.Errorf("The %s burst limit must be higher than the sustained limit", check.name)
		}
	}

	return nil
}

// diskParseLimits parses a device configuration for its I/O limits and returns the I/O bytes/iops limits.
func diskParseLimits(dev deviceConfig.Device) (*diskBlockLimit, error) {
	limits := &diskBlockLimit{}

	readSpeed := dev["limits.read"]
	writeSpeed := dev["limits.write"]
	readBurstSpeed := dev["limits.read.burst"]
	writeBurstSpeed := dev["limits.write.burst"]

	// Apply max limit.
	if dev["limits.max"] != "" {
		readSpeed = dev["limits.max"]
		writeSpeed = dev["limits.max"]
	}

	if dev["limits.max.burst"] != "" {
		readBurstSpeed = dev["limits.max.burst"]
		writeBurstSpeed = dev["limits.max.burst"]
	}

	readBurstLength := dev["limits.read.burst.length"]
	writeBurstLength := dev["limits.write.burst.length"]

	if dev["limits.max.burst.length"] != "" {
		readBurstLength = dev["limits.max.burst.length"]
		writeBurstLength = dev["limits.max.burst.length"]
	}

	// parseValue parses a comma separated list of B/s and iops limits.
	parseValue := func(value string) (int64, int64, error) {
		var err error

		bps := int64(0)
		iops := int64(0)

		if value == "" {
			return bps, iops, nil
		}

		hasBps := false
		hasIops := false

		for _, field := range util.SplitNTrimSpace(value, ",", -1, true) {
			before, ok := strings.CutSuffix(field, "iops")
			if ok {
				if hasIops {
					return -1, -1, fmt.Errorf("More than one IOPS limit in %q", value)
				}

				hasIops = true

				iops, err = strconv.ParseInt(before, 10, 64)
				if err != nil {
					return -1, -1, err
				}
			} else {
				if hasBps {
					return -1, -1, fmt.Errorf("More than one byte/s limit in %q", value)
				}

				hasBps = true

				bps, err = units.ParseByteSizeString(field)
				if err != nil {
					return -1, -1, err
				}
			}
		}

		return bps, iops, nil
	}

	// Process reads.
	readBps, readIops, err := parseValue(readSpeed)
	if err != nil {
		return nil, err
	}

	// Process writes.
	writeBps, writeIops, err := parseValue(writeSpeed)
	if err != nil {
		return nil, err
	}

	limits.readBps = readBps
	limits.readIops = readIops
	limits.writeBps = writeBps
	limits.writeIops = writeIops

	readBpsBurst, readIopsBurst, err := parseValue(readBurstSpeed)
	if err != nil {
		return nil, err
	}

	writeBpsBurst, writeIopsBurst, err := parseValue(writeBurstSpeed)
	if err != nil {
		return nil, err
	}

	limits.readBpsBurst = readBpsBurst
	limits.readIopsBurst = readIopsBurst
	limits.writeBpsBurst = writeBpsBurst
	limits.writeIopsBurst = writeIopsBurst

	// parseLength parses a burst length, defaulting to a second.
	parseLength := func(value string) (int64, error) {
		if value == "" {
			return 1, nil
		}

		length, err := time.ParseDuration(value)
		if err != nil {
			return -1, fmt.Errorf("Invalid burst length %q: %w", value, err)
		}

		return int64(length.Seconds()), nil
	}

	if limits.hasReadBurst() {
		limits.readBurstLength, err = parseLength(readBurstLength)
		if err != nil {
			return nil, err
		}
	}

	if limits.hasWriteBurst() {
		limits.writeBurstLength, err = parseLength(writeBurstLength)
		if err != nil {
			return nil, err
		}
	}

	return limits, nil
}

// diskMount holds the mountinfo fields used to find backing block devices.
type diskMount struct {
	dev    string
	path   string
	source string
}

// diskMounts returns the entries of the mount table.
func diskMounts() ([]diskMount, error) {
	file, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}

	defer logger.WarnOnError(file.Close, "Failed to close file")

	mounts := []diskMount{}

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		rows := strings.Fields(line)

		// Go backward to avoid problems with optional fields
		mounts = append(mounts, diskMount{dev: rows[2], path: rows[4], source: rows[len(rows)-2]})
	}

	return mounts, nil
}

// getParentBlocks returns the backing block devices (major:minor) of a path.
func (d *disk) getParentBlocks(path string, mounts []diskMount) ([]string, error) {
	var devices []string
	var dev []string

	// Expand the mount path
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}

	expPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		expPath = absPath
	}

	// Find the source mount of the path
	match := ""
	for _, mount := range mounts {
		if len(mount.path) <= len(match) {
			continue
		}

		if expPath != mount.path && !strings.HasPrefix(expPath, mount.path) {
			continue
		}

		match = mount.path
		dev = []string{mount.dev, mount.source}
	}

	if dev == nil {
		return nil, errors.New("Couldn't find a match /proc/self/mountinfo entry")
	}

	// Handle the most simple case
	if !strings.HasPrefix(dev[0], "0:") {
		return []string{dev[0]}, nil
	}

	// Deal with per-filesystem oddities. We don't care about failures here
	// because any non-special filesystem => directory backend.
	fsName, _ := linux.DetectFilesystem(expPath)

	if fsName == "zfs" && util.PathExists("/dev/zfs") {
		// Accessible zfs filesystems
		poolName, _, _ := strings.Cut(dev[1], "/")

		output, err := subprocess.RunCommand("zpool", "status", "-P", "-L", poolName)
		if err != nil {
			return nil, fmt.Errorf("Failed to query zfs filesystem information for %q: %w", dev[1], err)
		}

		header := true
		for line := range strings.SplitSeq(output, "\n") {
			fields := strings.Fields(line)
			if len(fields) < 5 {
				continue
			}

			if !slices.Contains([]string{"ONLINE", "DEGRADED"}, fields[1]) {
				continue
			}

			if header {
				header = false
				continue
			}

			var path string
			if !util.PathExists(fields[0]) {
				continue
			}

			if linux.IsBlockdevPath(fields[0]) {
				path = fields[0]
			} else {
				subDevices, err := d.getParentBlocks(fields[0], mounts)
				if err != nil {
					return nil, err
				}

				devices = append(devices, subDevices...)
			}

			if path != "" {
				_, major, minor, err := unixDeviceAttributes(path)
				if err != nil {
					continue
				}

				devices = append(devices, fmt.Sprintf("%d:%d", major, minor))
			}
		}

		if len(devices) == 0 {
			return nil, fmt.Errorf("Unable to find backing block for zfs pool %q", poolName)
		}
	} else if fsName == "btrfs" && util.PathExists(dev[1]) {
		// Accessible btrfs filesystems
		output, err := subprocess.RunCommand("btrfs", "filesystem", "show", dev[1])
		if err != nil {
			// Fallback to using device path to support BTRFS on block volumes (like LVM).
			_, major, minor, errFallback := unixDeviceAttributes(dev[1])
			if errFallback != nil {
				return nil, fmt.Errorf("Failed to query btrfs filesystem information for %q: %w", dev[1], err)
			}

			devices = append(devices, fmt.Sprintf("%d:%d", major, minor))
		}

		for line := range strings.SplitSeq(output, "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 || fields[0] != "devid" {
				continue
			}

			_, major, minor, err := unixDeviceAttributes(fields[len(fields)-1])
			if err != nil {
				return nil, err
			}

			devices = append(devices, fmt.Sprintf("%d:%d", major, minor))
		}
	} else if util.PathExists(dev[1]) {
		// Anything else with a valid path
		_, major, minor, err := unixDeviceAttributes(dev[1])
		if err != nil {
			return nil, err
		}

		devices = append(devices, fmt.Sprintf("%d:%d", major, minor))
	} else {
		return nil, fmt.Errorf("Invalid block device %q", dev[1])
	}

	return devices, nil
}

// liveMigrationISO returns whether to keep an existing ISO as the instance is the target of a live migration.
// The running guest relies on its content and the source may still have it open.
func (d *disk) liveMigrationISO(isoPath string) bool {
	receiver, ok := d.inst.(liveMigrationReceiver)

	return ok && receiver.IsLiveMigration() && util.PathExists(isoPath)
}

// diskCheckAgentConfigSize checks that the config data at the provided path fits on a VM agent ISO.
func diskCheckAgentConfigSize(configPath string) error {
	var size int64

	return filepath.WalkDir(internalUtil.AddSlash(configPath), func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		// Count one ISO block per entry.
		size += 2048

		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if err != nil {
				return err
			}

			// Use the apparent size as holes get read too (capped to avoid an overflow).
			size += min(info.Size(), diskAgentConfigMaxSize)
		}

		if size > diskAgentConfigMaxSize {
			return fmt.Errorf("Instance config data is too large for the agent drive (maximum is %s)", units.GetByteSizeStringIEC(diskAgentConfigMaxSize, 0))
		}

		return nil
	})
}

// generateVMAgent generates an ISO containing the VM agent binary and config.
// Returns the path to the ISO.
func (d *disk) generateVMAgentDrive() (string, error) {
	// Check the config data ahead of taking the lock as its size isn't bound by the volume size.
	configPath := filepath.Join(d.inst.Path(), "config")
	err := diskCheckAgentConfigSize(configPath)
	if err != nil {
		return "", err
	}

	// Take a lock to avoid concurrent start/migrate filling up the disk.
	diskISOGenerateMu.Lock()
	defer diskISOGenerateMu.Unlock()

	isoPath := filepath.Join(d.inst.Path(), "agent.iso")
	if d.liveMigrationISO(isoPath) {
		return isoPath, nil
	}

	// Check we have the mkisofs or genisoimage tool available.
	var mkisofsPath string
	mkisofsPath, err = exec.LookPath("mkisofs")
	if err != nil {
		mkisofsPath, err = exec.LookPath("genisoimage")
		if err != nil {
			return "", errors.New("Neither mkisofs nor genisoimage could be found in $PATH")
		}
	}

	// Create agent drive dir (always a new one so it can't be another device's path).
	scratchDir, err := os.MkdirTemp(d.inst.DevicesPath(), "iso.")
	if err != nil {
		return "", err
	}

	defer logger.WarnOnError(func() error { return os.RemoveAll(scratchDir) }, "Failed to remove scratch directory")

	// Copy the instance config data over.
	_, err = rsync.LocalCopy(configPath, scratchDir, "", false)
	if err != nil {
		return "", err
	}

	// Include the most likely agent.
	if util.PathExists(os.Getenv("INCUS_AGENT_PATH")) {
		dstFilename := "incus-agent"
		guestOS := d.inst.GuestOS()

		switch guestOS {
		case osinfo.UnknownOS:
			guestOS = osinfo.Linux
		case osinfo.Windows:
			dstFilename = "incus-agent.exe"
		}

		archName, err := osarch.ArchitectureName(d.inst.Architecture())
		if err != nil {
			return "", err
		}

		srcFilename := fmt.Sprintf("incus-agent.%s.%s", guestOS, archName)

		agentInstallPath := filepath.Join(scratchDir, dstFilename)
		os.Remove(agentInstallPath)

		err = internalUtil.FileCopy(filepath.Join(os.Getenv("INCUS_AGENT_PATH"), srcFilename), agentInstallPath)
		if err != nil {
			return "", err
		}

		err = os.Chmod(agentInstallPath, 0o500)
		if err != nil {
			return "", err
		}

		err = os.Chown(agentInstallPath, 0, 0)
		if err != nil {
			return "", err
		}
	}

	// Finally convert the agent drive dir into an ISO file. The incus-agent label is important
	// as this is what incus-agent-loader uses to detect the drive.
	_, err = subprocess.RunCommand(mkisofsPath, "-joliet", "-rock", "-input-charset", "utf8", "-output-charset", "utf8", "-volid", "incus-agent", "-o", isoPath, scratchDir)
	if err != nil {
		return "", err
	}

	return isoPath, nil
}

// generateVMConfigDrive generates an ISO containing the cloud init config for a VM.
// Returns the path to the ISO.
func (d *disk) generateVMConfigDrive() (string, error) {
	// Take a lock to avoid concurrent start/migrate filling up the disk.
	diskISOGenerateMu.Lock()
	defer diskISOGenerateMu.Unlock()

	isoPath := filepath.Join(d.inst.Path(), "config.iso")
	if d.liveMigrationISO(isoPath) {
		return isoPath, nil
	}

	// Check we have the mkisofs tool available.
	mkisofsPath, err := exec.LookPath("mkisofs")
	if err != nil {
		return "", err
	}

	// Create config drive dir (always a new one so it can't be another device's path).
	scratchDir, err := os.MkdirTemp(d.inst.DevicesPath(), "iso.")
	if err != nil {
		return "", err
	}

	defer logger.WarnOnError(func() error { return os.RemoveAll(scratchDir) }, "Failed to remove scratch directory")

	instanceConfig := d.inst.ExpandedConfig()

	// Use an empty vendor-data file if no custom vendor-data supplied.
	vendorData, ok := instanceConfig["cloud-init.vendor-data"]
	if !ok {
		vendorData = instanceConfig["user.vendor-data"]
		if vendorData == "" {
			vendorData = "#cloud-config\n{}"
		}
	}

	err = os.WriteFile(filepath.Join(scratchDir, "vendor-data"), []byte(vendorData), 0o400)
	if err != nil {
		return "", err
	}

	// Use an empty user-data file if no custom user-data supplied.
	userData, ok := instanceConfig["cloud-init.user-data"]
	if !ok {
		userData = instanceConfig["user.user-data"]
		if userData == "" {
			userData = "#cloud-config\n{}"
		}
	}

	err = os.WriteFile(filepath.Join(scratchDir, "user-data"), []byte(userData), 0o400)
	if err != nil {
		return "", err
	}

	// Include a network-config file if the user configured it.
	networkConfig, ok := instanceConfig["cloud-init.network-config"]
	if !ok {
		networkConfig = instanceConfig["user.network-config"]
	}

	if networkConfig != "" {
		err = os.WriteFile(filepath.Join(scratchDir, "network-config"), []byte(networkConfig), 0o400)
		if err != nil {
			return "", err
		}
	}

	// Append any custom meta-data to our predefined meta-data config.
	metaData := fmt.Sprintf(`instance-id: %s
local-hostname: %s
%s
`, d.inst.Name(), d.inst.Name(), instanceConfig["user.meta-data"])

	err = os.WriteFile(filepath.Join(scratchDir, "meta-data"), []byte(metaData), 0o400)
	if err != nil {
		return "", err
	}

	// Finally convert the config drive dir into an ISO file. The cidata label is important
	// as this is what cloud-init uses to detect, mount the drive and run the cloud-init
	// templates on first boot. The vendor-data template then modifies the system so that the
	// config drive is mounted and the agent is started on subsequent boots.
	_, err = subprocess.RunCommand(mkisofsPath, "-joliet", "-rock", "-input-charset", "utf8", "-output-charset", "utf8", "-volid", "cidata", "-o", isoPath, scratchDir)
	if err != nil {
		return "", err
	}

	return isoPath, nil
}

// cephCreds returns cluster name and user name to use for ceph disks.
func (d *disk) cephCreds() (string, string) {
	// Apply the ceph configuration.
	userName := d.config["ceph.user_name"]
	if userName == "" {
		userName = storageDrivers.CephDefaultUser
	}

	clusterName := d.config["ceph.cluster_name"]
	if clusterName == "" {
		clusterName = storageDrivers.CephDefaultCluster
	}

	return clusterName, userName
}

// Remove cleans up the device when it is removed from an instance.
func (d *disk) Remove(cleanupDependencies bool) error {
	// Remove the config.iso file for cloud-init config drives.
	if d.config["source"] == diskSourceCloudInit {
		pool, err := storagePools.LoadByInstance(d.state, d.inst)
		if err != nil {
			return err
		}

		_, err = pool.MountInstance(d.inst, nil)
		if err != nil {
			return err
		}

		defer logger.WarnOnError(func() error { return pool.UnmountInstance(d.inst, nil) }, "Failed to unmount instance")

		isoPath := filepath.Join(d.inst.Path(), "config.iso")
		err = os.Remove(isoPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("Failed removing %s file: %w", diskSourceCloudInit, err)
		}
	}

	// Undo our own Add, this also removes the volume snapshots it created.
	if d.dependentRevert != nil && cleanupDependencies {
		return d.dependentRevert()
	}

	if d.config["pool"] != "" && d.config["source"] != "" && util.IsTrue(d.config["dependent"]) && cleanupDependencies {
		d.config["dependent"] = ""
		// If the volume doesn't exist, ignore this as we remove the device anyway.
		_, err := d.updateDependentConfig()
		if err != nil && !response.IsNotFoundError(err) {
			return err
		}
	}

	return nil
}

// getAttachedInstanceCount returns the number of instances
// to which this disk is currently attached.
func (d *disk) getAttachedInstanceCount(projectName string, volume *db.StorageVolume) (int, error) {
	count := 0

	err := storagePools.VolumeUsedByInstanceDevices(d.state, d.pool.Name(), projectName, &volume.StorageVolume, true, func(inst db.InstanceArgs, project api.Project, usedByDevices []string) error {
		// Don't count the current instance.
		if d.inst != nil && d.inst.Project().Name == inst.Project && d.inst.Name() == inst.Name {
			return nil
		}

		count += 1

		return nil
	})
	if err != nil {
		return -1, err
	}

	return count, nil
}

// updateDependentAccessMode switches the lock of the volume to match its dependent setting.
func (d *disk) updateDependentAccessMode() (func(), error) {
	volName, _ := internalInstance.SplitVolumeSource(d.config["source"])

	storageProjectName, err := project.StorageVolumeProject(d.state.DB.Cluster, d.inst.Project().Name, db.StoragePoolVolumeTypeCustom)
	if err != nil {
		return nil, err
	}

	dbVolume, err := storagePools.VolumeDBGet(d.pool, storageProjectName, volName, storageDrivers.VolumeTypeCustom)
	if err != nil {
		return nil, err
	}

	vol := d.pool.GetVolume(storageDrivers.VolumeTypeCustom, storageDrivers.ContentType(dbVolume.ContentType), project.StorageVolume(storageProjectName, volName), dbVolume.Config)

	mode := storageDrivers.VolumeAccessModeShared
	revertMode := storageDrivers.VolumeAccessModeExclusive
	if util.IsTrue(d.config["dependent"]) {
		mode, revertMode = revertMode, mode
	}

	err = d.pool.Driver().SetVolumeAccessMode(vol, mode)
	if err != nil {
		return nil, err
	}

	// Exclusive locks are only taken on dependent volumes, so revert with the previous setting.
	revertConfig := maps.Clone(dbVolume.Config)
	if revertMode == storageDrivers.VolumeAccessModeExclusive {
		revertConfig["dependent"] = "true"
	} else {
		delete(revertConfig, "dependent")
	}

	revertVol := d.pool.GetVolume(storageDrivers.VolumeTypeCustom, storageDrivers.ContentType(dbVolume.ContentType), project.StorageVolume(storageProjectName, volName), revertConfig)

	return func() { _ = d.pool.Driver().SetVolumeAccessMode(revertVol, revertMode) }, nil
}

// updateDependentConfig applies changes to dependent configuration settings.
func (d *disk) updateDependentConfig() (func() error, error) {
	// Parse the volume name and path.
	volName, _ := internalInstance.SplitVolumeSource(d.config["source"])

	storageProjectName, err := project.StorageVolumeProject(d.state.DB.Cluster, d.inst.Project().Name, db.StoragePoolVolumeTypeCustom)
	if err != nil {
		return nil, err
	}

	// The pool may not have been loaded if validation failed.
	if d.pool == nil {
		d.pool, err = storagePools.LoadByName(d.state, d.config["pool"])
		if err != nil {
			return nil, fmt.Errorf("Failed to get storage pool %q: %w", d.config["pool"], err)
		}
	}

	var dbVolume *db.StorageVolume
	err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
		dbVolume, err = tx.GetStoragePoolVolume(ctx, d.pool.ID(), storageProjectName, db.StoragePoolVolumeTypeCustom, volName, true)
		return err
	})
	if err != nil {
		return nil, err
	}

	if util.IsTrue(d.config["dependent"]) == util.IsTrue(dbVolume.Config["dependent"]) {
		return func() error { return nil }, nil
	}

	oldDependent := dbVolume.Config["dependent"]

	reverter := revert.New()
	defer reverter.Fail()

	if dbVolume.Type == db.StoragePoolVolumeTypeNameCustom {
		// A volume already flagged dependent was restored with its instance, its snapshots are in sync.
		if util.IsTrue(d.config["dependent"]) && !util.IsTrue(dbVolume.Config["dependent"]) {
			var volSnapshots []db.StorageVolumeArgs
			err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				volSnapshots, err = tx.GetLocalStoragePoolVolumeSnapshotsWithType(ctx, storageProjectName, volName, db.StoragePoolVolumeTypeCustom, d.pool.ID())
				return err
			})
			if err != nil {
				return nil, fmt.Errorf("Failed loading custom volume: %w", err)
			}

			var snapshots []cluster.Instance
			err = d.state.DB.Cluster.Transaction(context.TODO(), func(ctx context.Context, tx *db.ClusterTx) error {
				snapshots, err = tx.GetInstanceSnapshotsWithName(ctx, d.inst.Project().Name, d.inst.Name())
				return err
			})
			if err != nil {
				return nil, err
			}

			// A volume which was detached from the instance still has the matching snapshots.
			if len(volSnapshots) > 0 {
				volSnapNames := make([]string, 0, len(volSnapshots))
				for _, volSnap := range volSnapshots {
					_, snapName, _ := api.GetParentAndSnapshotName(volSnap.Name)
					volSnapNames = append(volSnapNames, snapName)
				}

				instSnapNames := make([]string, 0, len(snapshots))
				for _, snap := range snapshots {
					_, snapName, _ := api.GetParentAndSnapshotName(snap.Name)
					instSnapNames = append(instSnapNames, snapName)
				}

				slices.Sort(volSnapNames)
				slices.Sort(instSnapNames)

				if !slices.Equal(volSnapNames, instSnapNames) {
					return nil, errors.New("Cannot attach volume as dependent, its snapshots don't match those of the instance")
				}

				snapshots = nil
			}

			for _, snap := range snapshots {
				_, snapName, _ := api.GetParentAndSnapshotName(snap.Name)
				err = d.pool.CreateCustomVolumeSnapshot(storageProjectName, volName, snapName, time.Time{}, false, nil)
				if err != nil {
					return nil, err
				}

				reverter.Add(func() {
					_ = d.pool.DeleteCustomVolumeSnapshot(storageProjectName, fmt.Sprintf("%s/%s", volName, snapName), nil)
				})
			}
		}

		err = d.storagePoolVolumeConfigSet(storageProjectName, volName, db.StoragePoolVolumeTypeCustom, map[string]string{"dependent": d.config["dependent"]})
		if err != nil {
			return nil, err
		}

		reverter.Add(func() {
			_ = d.storagePoolVolumeConfigSet(storageProjectName, volName, db.StoragePoolVolumeTypeCustom, map[string]string{"dependent": oldDependent})
		})
	}

	cleanup := reverter.Clone().Fail
	reverter.Success()

	return func() error {
		cleanup()
		return nil
	}, nil
}
